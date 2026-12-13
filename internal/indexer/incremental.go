package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Taki7980/ai-workflow-v3/internal/storage"
	"github.com/Taki7980/ai-workflow-v3/internal/workspace"
)

type BuildMode string

const (
	BuildAuto        BuildMode = "auto"
	BuildIncremental BuildMode = "incremental"
	BuildFull        BuildMode = "full"
)

type BuildStats struct {
	RequestedMode string `json:"requested_mode"`
	EffectiveMode string `json:"effective_mode"`
	FullReason    string `json:"full_reason,omitempty"`
	Files         int    `json:"files"`
	Symbols       int    `json:"symbols"`
	Hashed        int    `json:"hashed"`
	Reparsed      int    `json:"reparsed"`
	Reused        int    `json:"reused"`
	Added         int    `json:"added"`
	Changed       int    `json:"changed"`
	Removed       int    `json:"removed"`
}

type sourceEntry struct {
	abs string
	rel string
}

type fileBuildResult struct {
	rel      string
	state    FileState
	symbols  []Symbol
	reused   bool
	reparsed bool
	added    bool
	changed  bool
	err      error
}

// BuildWithMode builds a complete current index while optionally reusing
// symbol rows whose file content and extraction semantics are unchanged.
func BuildWithMode(ctx context.Context, controlRoot string, repo workspace.Repository, mode BuildMode) (Index, BuildStats, error) {
	stats := BuildStats{RequestedMode: string(mode)}
	if mode != BuildAuto && mode != BuildIncremental && mode != BuildFull {
		return Index{}, stats, fmt.Errorf("unsupported index build mode %q", mode)
	}
	if err := ctx.Err(); err != nil {
		return Index{}, stats, err
	}

	repoRoot := controlRoot
	if repo.RelativePath != "." {
		repoRoot = filepath.Join(controlRoot, filepath.FromSlash(repo.RelativePath))
	}
	paths, err := sourcePaths(repoRoot)
	if err != nil {
		return Index{}, stats, err
	}
	stats.Files = len(paths)

	var old Index
	reuseOld := false
	if mode == BuildFull {
		stats.EffectiveMode = string(BuildFull)
	} else {
		old, stats.FullReason = reusablePriorIndex(controlRoot, repo)
		if stats.FullReason == "" {
			reuseOld = true
			stats.EffectiveMode = string(BuildIncremental)
		} else {
			stats.EffectiveMode = string(BuildFull)
		}
	}

	oldSymbols := map[string][]Symbol{}
	if reuseOld && len(old.Symbols) > 0 {
		oldSymbols = make(map[string][]Symbol, len(old.Files))
		contiguous := true
		start := 0
		curPath := old.Symbols[0].Path
		for i := 1; i < len(old.Symbols); i++ {
			if old.Symbols[i].Path != curPath {
				if _, seen := oldSymbols[curPath]; seen {
					contiguous = false
					break
				}
				oldSymbols[curPath] = old.Symbols[start:i:i]
				curPath = old.Symbols[i].Path
				start = i
			}
		}
		if contiguous {
			if _, seen := oldSymbols[curPath]; seen {
				contiguous = false
			} else {
				oldSymbols[curPath] = old.Symbols[start:len(old.Symbols):len(old.Symbols)]
			}
		}
		if !contiguous {
			oldSymbols = make(map[string][]Symbol, len(old.Files))
			for _, symbol := range old.Symbols {
				oldSymbols[symbol.Path] = append(oldSymbols[symbol.Path], symbol)
			}
		}
	}

	entries := make([]sourceEntry, len(paths))
	currentPaths := make(map[string]struct{}, len(paths))
	hasAdded := !reuseOld
	for i, path := range paths {
		rel, relErr := filepath.Rel(repoRoot, path)
		if relErr != nil {
			return Index{}, stats, relErr
		}
		rel = filepath.ToSlash(rel)
		entries[i] = sourceEntry{abs: path, rel: rel}
		currentPaths[rel] = struct{}{}
		if reuseOld {
			if _, ok := old.Files[rel]; !ok {
				hasAdded = true
			}
		}
	}
	if reuseOld {
		for rel := range old.Files {
			if _, ok := currentPaths[rel]; !ok {
				stats.Removed++
			}
		}
	}

	head, hasHead := workspace.ResolveGitHead(ctx, repoRoot)
	var (
		historyReused  bool
		historyFetched bool
		cancelHist     context.CancelFunc = func() {}
		histCh         chan struct {
			raw []byte
			ok  bool
		}
	)
	if !hasHead && os.Getenv("GIT_DIR") == "" && os.Getenv("GIT_WORK_TREE") == "" {
		historyReused = reuseOld && len(old.History) == 0 && old.HistoryHead == ""
	} else if reuseOld && hasHead && head != "" && old.HistoryHead == head && !hasAdded {
		historyReused = true
	} else {
		var histCtx context.Context
		histCtx, cancelHist = context.WithCancel(ctx)
		histCh = make(chan struct {
			raw []byte
			ok  bool
		}, 1)
		historyFetched = true
		go func() {
			raw, ok := fetchGitHistoryRaw(histCtx, repoRoot)
			histCh <- struct {
				raw []byte
				ok  bool
			}{raw, ok}
		}()
	}
	defer cancelHist()

	jobs := make(chan sourceEntry, min(len(entries), 64))
	results := make(chan fileBuildResult, len(entries))
	workers := runtime.GOMAXPROCS(0)
	if workers > 8 {
		workers = 8
	}
	if workers < 1 {
		workers = 1
	}
	if len(entries) < workers {
		workers = max(1, len(entries))
	}
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for entry := range jobs {
				results <- buildSourceFile(ctx, entry, old, oldSymbols, reuseOld)
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, entry := range entries {
			select {
			case <-ctx.Done():
				return
			case jobs <- entry:
			}
		}
	}()
	go func() {
		wg.Wait()
		close(results)
	}()

	idx := Index{
		Version:           IndexVersion,
		Repository:        repo.RelativePath,
		RepositoryID:      repo.RepositoryID,
		ExtractorRevision: currentExtractorRevision(),
		BuiltAt:           time.Now().UTC().Format(time.RFC3339),
		Files:             make(map[string]FileState, len(entries)),
		Symbols:           make([]Symbol, 0, max(len(old.Symbols), len(entries)*2)),
	}
	var firstErr error
	for result := range results {
		if result.err != nil {
			if firstErr == nil {
				firstErr = result.err
			}
			continue
		}
		stats.Hashed++
		if result.reused {
			stats.Reused++
		}
		if result.reparsed {
			stats.Reparsed++
		}
		if result.added {
			stats.Added++
		}
		if result.changed {
			stats.Changed++
		}
		idx.Files[result.rel] = result.state
		idx.Symbols = append(idx.Symbols, result.symbols...)
	}
	if firstErr == nil {
		firstErr = ctx.Err()
	}
	if firstErr != nil {
		return Index{}, stats, firstErr
	}

	var newHistory map[string]float64
	if historyFetched {
		hr := <-histCh
		if hr.ok {
			newHistory = parseFileHistory(hr.raw, idx.Files)
		}
	} else if historyReused {
		if stats.Removed == 0 {
			newHistory = old.History
		} else if len(old.History) > 0 {
			filtered := make(map[string]float64, len(old.History))
			for f, v := range old.History {
				if _, ok := idx.Files[f]; ok {
					filtered[f] = v
				}
			}
			if len(filtered) > 0 {
				newHistory = filtered
			}
		}
	}

	if reuseOld && stats.Reparsed == 0 && stats.Added == 0 && stats.Changed == 0 && stats.Removed == 0 &&
		maps.Equal(old.Files, idx.Files) && old.HistoryHead == head && maps.Equal(old.History, newHistory) {
		stats.Symbols = len(old.Symbols)
		return old, stats, nil
	}

	sortSymbols(idx.Symbols)
	stats.Symbols = len(idx.Symbols)
	idx.History = newHistory
	idx.HistoryHead = head
	if err := storage.WriteJSON(Path(controlRoot, repo), idx); err != nil {
		return Index{}, stats, err
	}
	return idx, stats, nil
}

func sourcePaths(repoRoot string) ([]string, error) {
	paths := []string{}
	if err := filepath.WalkDir(repoRoot, sourcePathWalker(repoRoot, &paths)); err != nil {
		return nil, err
	}
	sort.Strings(paths)
	return paths, nil
}

func sourcePathWalker(repoRoot string, paths *[]string) func(string, os.DirEntry, error) error {
	return func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if path != repoRoot && excludes[d.Name()] {
				return filepath.SkipDir
			}
			if path != repoRoot && isNestedGitRoot(path) {
				return filepath.SkipDir
			}
			return nil
		}
		if sourceExts[strings.ToLower(filepath.Ext(path))] {
			*paths = append(*paths, path)
		}
		return nil
	}
}

func reusablePriorIndex(controlRoot string, repo workspace.Repository) (Index, string) {
	idx, err := loadRaw(controlRoot, repo)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Index{}, "missing-index"
		}
		return Index{}, "invalid-index"
	}
	switch {
	case idx.Version != IndexVersion:
		return Index{}, "index-version"
	case idx.Repository != repo.RelativePath:
		return Index{}, "repository-path"
	case idx.RepositoryID != repo.RepositoryID:
		return Index{}, "repository-id"
	case idx.ExtractorRevision != currentExtractorRevision():
		return Index{}, "extractor-revision"
	default:
		return idx, ""
	}
}

func buildSourceFile(ctx context.Context, entry sourceEntry, old Index, oldSymbols map[string][]Symbol, reuseOld bool) fileBuildResult {
	if err := ctx.Err(); err != nil {
		return fileBuildResult{err: err}
	}
	f, err := os.Open(entry.abs)
	if err != nil {
		return fileBuildResult{rel: entry.rel, err: err}
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return fileBuildResult{rel: entry.rel, err: err}
	}
	var data []byte
	if size := st.Size(); size > 0 {
		buf := make([]byte, size+1)
		n, readErr := io.ReadFull(f, buf)
		switch {
		case readErr == io.EOF || readErr == io.ErrUnexpectedEOF:
			data = buf[:n]
		case readErr == nil:
			extra, extraErr := io.ReadAll(f)
			if extraErr != nil {
				f.Close()
				return fileBuildResult{rel: entry.rel, err: extraErr}
			}
			data = append(buf, extra...)
		default:
			f.Close()
			return fileBuildResult{rel: entry.rel, err: readErr}
		}
	} else {
		data, err = io.ReadAll(f)
		if err != nil {
			f.Close()
			return fileBuildResult{rel: entry.rel, err: err}
		}
	}
	f.Close()
	if err := ctx.Err(); err != nil {
		return fileBuildResult{rel: entry.rel, err: err}
	}
	h := sha256.Sum256(data)
	digest := hex.EncodeToString(h[:])
	state := FileState{SHA256: digest, Size: st.Size(), MTimeNS: st.ModTime().UnixNano()}

	if reuseOld {
		oldState, existed := old.Files[entry.rel]
		if existed && oldState.SHA256 == digest && reusableSymbols(oldSymbols[entry.rel], digest) {
			return fileBuildResult{rel: entry.rel, state: state, symbols: oldSymbols[entry.rel], reused: true}
		}
		symbols, _ := parseSymbols(data, entry.rel, digest)
		result := fileBuildResult{rel: entry.rel, state: state, symbols: symbols, reparsed: true}
		if !existed {
			result.added = true
		} else if oldState.SHA256 != digest {
			result.changed = true
		}
		return result
	}

	symbols, _ := parseSymbols(data, entry.rel, digest)
	return fileBuildResult{rel: entry.rel, state: state, symbols: symbols, reparsed: true, added: true}
}

func reusableSymbols(symbols []Symbol, digest string) bool {
	for _, symbol := range symbols {
		if symbol.SHA256 != digest {
			return false
		}
	}
	return true
}

func sortSymbols(symbols []Symbol) {
	sort.SliceStable(symbols, func(i, j int) bool {
		if symbols[i].Path != symbols[j].Path {
			return symbols[i].Path < symbols[j].Path
		}
		if symbols[i].Line != symbols[j].Line {
			return symbols[i].Line < symbols[j].Line
		}
		if symbols[i].EndLine != symbols[j].EndLine {
			return symbols[i].EndLine < symbols[j].EndLine
		}
		if symbols[i].Name != symbols[j].Name {
			return symbols[i].Name < symbols[j].Name
		}
		return symbols[i].Kind < symbols[j].Kind
	})
}

package brief

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Taki7980/ai-workflow-v3/internal/config"
	"github.com/Taki7980/ai-workflow-v3/internal/indexer"
	"github.com/Taki7980/ai-workflow-v3/internal/memory"
	"github.com/Taki7980/ai-workflow-v3/internal/model"
	"github.com/Taki7980/ai-workflow-v3/internal/procx"
	"github.com/Taki7980/ai-workflow-v3/internal/workspace"
)

var rgPath = func() (string, error) { return exec.LookPath("rg") }

const maxScanBytes = 500_000

// gathered collects candidate context items plus degradation notes.
type gathered struct {
	items     []model.ContextItem
	attempted []string
	fallbacks []string
	stale     int
	fileLines map[string][]string
}

func (g *gathered) note(format string, args ...any) {
	g.fallbacks = append(g.fallbacks, fmt.Sprintf(format, args...))
}

func (g *gathered) cachedFreshLines(root, repo, rel, want string) ([]string, bool) {
	if g.fileLines == nil {
		g.fileLines = make(map[string][]string)
	}
	key := repo + "\x00" + rel
	if lines, seen := g.fileLines[key]; seen {
		return lines, true
	}
	lines := freshLines(root, repo, rel, want)
	g.fileLines[key] = lines
	return lines, false
}

// compactJSON encodes v without HTML escaping or trailing newline.
func compactJSON(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSuffix(buf.String(), "\n")
}

type indexHeader struct {
	Symbol     string `json:"symbol"`
	Kind       string `json:"kind"`
	File       string `json:"file"`
	Line       int    `json:"line"`
	Repository string `json:"repository"`
}

// minHitScoreRatio drops index hits scoring under this share of the best hit
// (adaptive-k cutoff): weak partial-name matches crowd out better evidence.
// V2 sample tasks are flat on recall over 0.4-0.7; 0.8 breaks abstention.
const minHitScoreRatio = 0.6

// Descriptive test names (test_carry_run_identity_in_traces) out-match the
// code a task edits, so test hits are demoted unless the task is about tests.
// 0.8 lifts held-out V2-commit file recall .51->.55; 0.7 breaks abstention.
const testHitPenalty = 0.8

// maxHitsPerFile keeps only a file's best index hit: the header names the file,
// and further ±snippet windows of it mostly repeat what opening it shows.
// Held-out V2 commits: tokens 841->743, file recall flat (.553->.556).
const maxHitsPerFile = 1

var (
	testWordRE = regexp.MustCompile(`(?i)\b(tests?|testing|spec|specs|coverage)\b`)
	testPathRE = regexp.MustCompile(`(^|/)(tests?|__tests__|spec)/|(^|/)test_[^/]*$|_test\.[a-z]+$|\.(test|spec)\.[a-z]+$`)
)

// demoteTests scales test-file hit scores by testHitPenalty and re-sorts,
// unless the query is about tests.
func demoteTests(query string, hits []indexer.Hit) {
	if testWordRE.MatchString(query) {
		return
	}
	for i := range hits {
		if testPathRE.MatchString(hits[i].Path) {
			hits[i].Score *= testHitPenalty
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
}

// gatherIndex adds lightweight_index items with fresh source windows. A file
// whose content hash no longer matches the index is never served.
func gatherIndex(g *gathered, root, query string, repos []workspace.Repository, indexes map[string]indexer.Index, cfg config.Config) {
	g.attempted = append(g.attempted, "lightweight_index")
	ids := make(map[string]string, len(repos))
	routedIndexes := make(map[string]indexer.Index, len(repos))
	for _, r := range repos {
		ids[r.RelativePath] = r.RepositoryID
		if idx, ok := indexes[r.RelativePath]; ok {
			routedIndexes[r.RelativePath] = idx
		}
	}
	stale := map[string]int{}
	defer func() {
		for _, repo := range slices.Sorted(maps.Keys(stale)) {
			g.note("index stale: %s (%d files)", repo, stale[repo])
		}
	}()
	if len(routedIndexes) == 0 {
		return
	}
	hits := indexer.Search(query, routedIndexes, cfg.Context.Selector.MaxSelectorCandidates)
	demoteTests(query, hits)
	perFile := map[string]int{}
	for _, hit := range hits {
		if hit.Score < minHitScoreRatio*hits[0].Score {
			break // hits are score-sorted; the rest are weaker still
		}
		key := hit.Repository + "\x00" + hit.Path
		if perFile[key]++; perFile[key] > maxHitsPerFile {
			continue
		}
		lines, seen := g.cachedFreshLines(root, hit.Repository, hit.Path, routedIndexes[hit.Repository].Files[hit.Path].SHA256)
		if !seen && lines == nil {
			stale[hit.Repository]++
			g.stale++
		}
		if lines == nil {
			continue
		}
		lo, hi := max(1, hit.Line-cfg.Context.Snippet()), min(len(lines), hit.Line+cfg.Context.Snippet())
		window := ""
		if lo <= hi {
			window = strings.Join(lines[lo-1:hi], "\n")
		}
		header := compactJSON(indexHeader{hit.Symbol, hit.Kind, hit.Path, hit.Line, hit.Repository})
		g.items = append(g.items, model.ContextItem{
			Source: "lightweight_index", Text: header + "\n" + window, Score: hit.Score,
			Metadata: map[string]any{"repository": hit.Repository, "repository_id": ids[hit.Repository], "path": hit.Path, "line": hit.Line, "kind": hit.Kind},
		})
	}
}

var namedFileRE = regexp.MustCompile(`[\w./-]*\w\.[A-Za-z0-9]+`)

// gatherNamed adds the head of each file the task explicitly names ("typo in
// README.md" or a zero-symbol code file missing from lightweight_index).
// Indexed files must match their stored SHA-256; non-indexed files are read live.
func gatherNamed(g *gathered, root, query string, repos []workspace.Repository, indexes map[string]indexer.Index, snippet int) {
	top := 1.0
	alreadyGathered := map[string]bool{}
	for _, it := range g.items {
		top = max(top, it.Score)
		if it.Source == "lightweight_index" {
			repo, _ := it.Metadata["repository"].(string)
			p, _ := it.Metadata["path"].(string)
			alreadyGathered[repo+"\x00"+p] = true
		}
	}
	for _, rel := range namedFileRE.FindAllString(query, 3) {
		if !filepath.IsLocal(filepath.FromSlash(rel)) {
			continue
		}
		for _, r := range repos {
			if alreadyGathered[r.RelativePath+"\x00"+rel] {
				break
			}
			if fs, indexed := indexes[r.RelativePath].Files[rel]; indexed {
				lines, _ := g.cachedFreshLines(root, r.RelativePath, rel, fs.SHA256)
				if lines == nil {
					break
				}
				window := strings.Join(lines[:min(len(lines), 2*snippet+1)], "\n")
				g.items = append(g.items, model.ContextItem{
					Source: "lightweight_index", Text: compactJSON(indexHeader{rel, "file", rel, 1, r.RelativePath}) + "\n" + window, Score: top,
					Metadata: map[string]any{"repository": r.RelativePath, "repository_id": r.RepositoryID, "path": rel, "line": 1, "kind": "file"},
				})
				break
			}
			p := filepath.Join(root, filepath.FromSlash(r.RelativePath), filepath.FromSlash(rel))
			info, err := os.Stat(p)
			if err != nil || !info.Mode().IsRegular() || info.Size() > maxScanBytes {
				continue
			}
			b, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			s := string(b)
			if strings.IndexByte(s, '\r') >= 0 {
				s = strings.ReplaceAll(s, "\r\n", "\n")
			}
			lines := strings.Split(s, "\n")
			window := strings.Join(lines[:min(len(lines), 2*snippet+1)], "\n")
			g.items = append(g.items, model.ContextItem{
				Source: "lightweight_index", Text: compactJSON(indexHeader{rel, "file", rel, 1, r.RelativePath}) + "\n" + window, Score: top,
				Metadata: map[string]any{"repository": r.RelativePath, "repository_id": r.RepositoryID, "path": rel, "line": 1, "kind": "file"},
			})
			break
		}
	}
}

// freshLines returns the file's lines when its SHA-256 matches want, else nil.
func freshLines(root, repo, rel, want string) []string {
	if want == "" {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(repo), filepath.FromSlash(rel)))
	if err != nil {
		return nil
	}
	sum := sha256.Sum256(b)
	if hex.EncodeToString(sum[:]) != want {
		return nil
	}
	s := string(b)
	if strings.IndexByte(s, '\r') >= 0 {
		s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	}
	return strings.Split(s, "\n")
}

var identRE = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

// codeShaped matches words that look like code identifiers rather than prose:
// a digit, an underscore, or an upper-case letter after the first character.
var codeShaped = regexp.MustCompile(`^.+[A-Z0-9_]|_`)

// searchTerm picks the longest code-shaped identifier in query, else the
// longest word (first wins on ties). "fix BM25 ranking" greps BM25, not ranking.
func searchTerm(query string) string {
	best, bestCode := "", false
	for _, w := range identRE.FindAllString(query, -1) {
		code := codeShaped.MatchString(w)
		if code && !bestCode || code == bestCode && len(w) > len(best) {
			best, bestCode = w, code
		}
	}
	if len(best) < 3 {
		return ""
	}
	return best
}

func fetchTargetedRaw(ctx context.Context, root, query string, repos []workspace.Repository, indexes map[string]indexer.Index, limit int) (lines []string, fallback string, attempted bool) {
	term := searchTerm(query)
	if term == "" || limit <= 0 {
		return nil, "", false
	}
	rels := make([]string, 0, len(repos))
	for _, r := range repos {
		rels = append(rels, r.RelativePath)
	}
	if rg, err := rgPath(); err == nil {
		// Over-fetch so code matches can outrank the path-sorted docs and
		// READMEs that otherwise fill every slot.
		if lines, err := ripgrep(ctx, rg, root, term, rels, limit*targetedOverfetch); err == nil {
			return lines, "", true
		}
		fallback = "ripgrep failed; file scan used"
	} else {
		fallback = "ripgrep unavailable; file scan used"
	}
	return scan(root, term, rels, indexes, limit*targetedOverfetch), fallback, true
}

func applyTargetedRaw(g *gathered, task string, lines []string, fallback string, attempted bool, indexes map[string]indexer.Index, limit, snippet int) {
	if !attempted {
		return
	}
	g.attempted = append(g.attempted, "targeted_source")
	if fallback != "" {
		g.note("%s", fallback)
	}
	allowed := indexer.LayerFilter(task)
	lines = slices.DeleteFunc(lines, func(line string) bool {
		path, _, _ := strings.Cut(line, ":")
		return !allowed(path)
	})
	addTargeted(g, codeFirst(uncovered(withoutEchoes(lines, task), g.items, snippet), indexes, limit))
}

// gatherTargeted adds targeted_source line matches via ripgrep, or a bounded
// scan of indexed files when ripgrep is unavailable or fails. Matches inside
// an already gathered index window of snippet lines are dropped.
func gatherTargeted(ctx context.Context, g *gathered, root, task, query string, repos []workspace.Repository, indexes map[string]indexer.Index, limit, snippet int) {
	lines, fallback, attempted := fetchTargetedRaw(ctx, root, query, repos, indexes, limit)
	applyTargetedRaw(g, task, lines, fallback, attempted, indexes, limit, snippet)
}

// withoutEchoes drops "path:line: text" matches that quote the whole task,
// such as a TODO, issue copy or fixture listing it. They hold no code, yet
// sufficiency would score them as an exact match and stop exploration.
func withoutEchoes(lines []string, task string) []string {
	echo := squash(task)
	if len(echo) < 12 { // short tasks ("fix it") match too much to be echoes
		return lines
	}
	return slices.DeleteFunc(lines, func(l string) bool { return strings.Contains(squash(l), echo) })
}

// uncovered drops "path:line: text" matches that sit inside a lightweight_index
// source window, which already shows that code (object-level dedupe, after
// VITAL-RAG, arXiv 2607.26937).
func uncovered(lines []string, items []model.ContextItem, snippet int) []string {
	windows := map[string][][2]int{}
	for _, it := range items {
		if it.Source != "lightweight_index" {
			continue
		}
		repo, _ := it.Metadata["repository"].(string)
		path, _ := it.Metadata["path"].(string)
		line, _ := it.Metadata["line"].(int)
		key := prefix(repo, path)
		windows[key] = append(windows[key], [2]int{line - snippet, line + snippet})
	}
	out := lines[:0:0]
	for _, l := range lines {
		parts := strings.SplitN(l, ":", 3)
		n, err := strconv.Atoi(parts[min(1, len(parts)-1)])
		covered := false
		if err == nil {
			for _, w := range windows[parts[0]] {
				covered = covered || w[0] <= n && n <= w[1]
			}
		}
		if !covered {
			out = append(out, l)
		}
	}
	return out
}

// targetedOverfetch is how many ripgrep matches per slot codeFirst ranks.
const targetedOverfetch = 4

// codeFirst stably moves matches in indexed source files ahead of other files
// (docs, config) and keeps the first limit.
func codeFirst(lines []string, indexes map[string]indexer.Index, limit int) []string {
	code := map[string]bool{}
	for repo, idx := range indexes {
		for rel := range idx.Files {
			code[prefix(repo, rel)] = true
		}
	}
	slices.SortStableFunc(lines, func(a, b string) int {
		ca, cb := code[strings.SplitN(a, ":", 2)[0]], code[strings.SplitN(b, ":", 2)[0]]
		switch {
		case ca == cb:
			return 0
		case ca:
			return -1
		}
		return 1
	})
	return lines[:min(limit, len(lines))]
}

func addTargeted(g *gathered, lines []string) {
	for _, l := range lines {
		g.items = append(g.items, model.ContextItem{Source: "targeted_source", Text: l, Score: 1})
	}
}

// prefix joins a repository-relative path onto its repository path.
func prefix(repo, rel string) string {
	if repo == "." || repo == "" {
		return rel
	}
	return repo + "/" + rel
}

// nestedUnder lists included repositories nested inside repo, relative to it.
func nestedUnder(repo string, all []string) []string {
	out := []string{}
	for _, other := range all {
		switch {
		case other == repo:
		case repo == "." || repo == "":
			out = append(out, other)
		case strings.HasPrefix(other, repo+"/"):
			out = append(out, strings.TrimPrefix(other, repo+"/"))
		}
	}
	return out
}

func ripgrepRepo(ctx context.Context, rg, root, term, repo string, allRepos []string, limit int) ([]string, error) {
	// --sort path: rg's parallel walk otherwise reorders matches run to run.
	args := []string{"-n", "--no-heading", "--color", "never", "--sort", "path", "-m", "2", "-F", "-i",
		"--glob", "!ai-workspace/**", "--glob", "!**/.git/**", "--glob", "!**/node_modules/**",
		"--glob", "!**/.venv/**", "--glob", "!**/venv/**", "--glob", "!**/__pycache__/**",
		"--glob", "!**/dist/**", "--glob", "!**/build/**"}
	for _, n := range nestedUnder(repo, allRepos) {
		args = append(args, "--glob", "!"+n+"/**")
	}
	args = append(args, "--", term)
	// SafeEnv drops RIPGREP_CONFIG_PATH, which could inject arbitrary rg flags.
	res, err := procx.Run(ctx, procx.Cmd{Argv: append([]string{rg}, args...), Dir: filepath.Join(root, filepath.FromSlash(repo)),
		Env: procx.SafeEnv(), Timeout: 6 * time.Second, MaxStdout: 4 << 20})
	if err != nil {
		return nil, err
	}
	if res.TimedOut || (res.ExitCode != 0 && res.ExitCode != 1) { // 1 = no match
		return nil, fmt.Errorf("ripgrep failed (exit %d)", res.ExitCode)
	}
	out := []string{}
	sc := bufio.NewScanner(bytes.NewReader(res.Stdout))
	for sc.Scan() && len(out) < limit {
		parts := strings.SplitN(sc.Text(), ":", 3)
		if len(parts) != 3 {
			continue
		}
		out = append(out, fmt.Sprintf("%s:%s: %s", prefix(repo, filepath.ToSlash(parts[0])), parts[1], strings.TrimSpace(parts[2])))
	}
	return out, nil
}

func ripgrep(ctx context.Context, rg, root, term string, repos []string, limit int) ([]string, error) {
	if len(repos) == 0 || limit <= 0 {
		return nil, nil
	}
	if len(repos) == 1 {
		return ripgrepRepo(ctx, rg, root, term, repos[0], repos, limit)
	}
	repoLines := make([][]string, len(repos))
	errs := make([]error, len(repos))
	jobs := make(chan int, len(repos))
	for i := range repos {
		jobs <- i
	}
	close(jobs)
	var wg sync.WaitGroup
	for range min(len(repos), 4) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				repoLines[i], errs[i] = ripgrepRepo(ctx, rg, root, term, repos[i], repos, limit)
			}
		}()
	}
	wg.Wait()
	out := make([]string, 0, limit)
	for i := range repos {
		if errs[i] != nil {
			return nil, errs[i]
		}
		out = append(out, repoLines[i]...)
		if len(out) >= limit {
			return out[:limit], nil
		}
	}
	return out, nil
}

func foldASCII(b byte) byte {
	if 'A' <= b && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func indexFoldASCII(haystack, needleLower []byte) int {
	n := len(needleLower)
	if n == 0 {
		return 0
	}
	if len(haystack) < n {
		return -1
	}
	c0 := needleLower[0]
	var c0Alt byte
	hasAlt := false
	if 'a' <= c0 && c0 <= 'z' {
		c0Alt = c0 - ('a' - 'A')
		hasAlt = true
	}
	limit := len(haystack) - n
	for i := 0; i <= limit; {
		if !hasAlt {
			off := bytes.IndexByte(haystack[i:limit+1], c0)
			if off < 0 {
				return -1
			}
			i += off
		} else {
			for i <= limit && haystack[i] != c0 && haystack[i] != c0Alt {
				i++
			}
			if i > limit {
				return -1
			}
		}
		match := true
		for j := 1; j < n; j++ {
			if foldASCII(haystack[i+j]) != needleLower[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
		i++
	}
	return -1
}

func scanFileBytes(b []byte, prefixPath string, needleLower []byte) []string {
	var hits []string
	countedTo := 0
	lineNo := 1
	pos := 0
	for pos < len(b) && len(hits) < 2 {
		idx := indexFoldASCII(b[pos:], needleLower)
		if idx < 0 {
			break
		}
		matchAt := pos + idx
		ls := 0
		if nl := bytes.LastIndexByte(b[:matchAt], '\n'); nl >= 0 {
			ls = nl + 1
		}
		le := len(b)
		if nl := bytes.IndexByte(b[matchAt:], '\n'); nl >= 0 {
			le = matchAt + nl
		}
		lineNo += bytes.Count(b[countedTo:ls], []byte{'\n'})
		countedTo = ls
		rawLine := b[ls:le]
		if len(rawLine) > 0 && rawLine[len(rawLine)-1] == '\r' {
			rawLine = rawLine[:len(rawLine)-1]
		}
		hits = append(hits, prefixPath+":"+strconv.Itoa(lineNo)+": "+strings.TrimSpace(string(rawLine)))
		pos = le + 1
	}
	return hits
}

// scan matches term case-insensitively in indexed files (≤500 KB each).
// ponytail: indexed files only (V2 walked every file); docs/config are missed without ripgrep — walk the tree if that matters.
func scan(root, term string, repos []string, indexes map[string]indexer.Index, limit int) []string {
	if limit <= 0 {
		return nil
	}
	needle := []byte(strings.ToLower(term))
	out := []string{}
	for _, repo := range repos {
		idx, ok := indexes[repo]
		if !ok {
			continue
		}
		paths := make([]string, 0, len(idx.Files))
		for p, st := range idx.Files {
			if st.Size <= maxScanBytes {
				paths = append(paths, p)
			}
		}
		sort.Strings(paths)
		repoDir := filepath.Join(root, filepath.FromSlash(repo))
		if len(paths) <= 16 {
			for _, rel := range paths {
				b, err := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(rel)))
				if err != nil {
					continue
				}
				for _, hit := range scanFileBytes(b, prefix(repo, rel), needle) {
					out = append(out, hit)
					if len(out) >= limit {
						return out
					}
				}
			}
			continue
		}
		const batchSize = 16
		var batchHits [batchSize][]string
		for start := 0; start < len(paths); start += batchSize {
			end := min(len(paths), start+batchSize)
			n := end - start
			var wg sync.WaitGroup
			jobs := make(chan int, n)
			for i := 0; i < n; i++ {
				batchHits[i] = nil
				jobs <- i
			}
			close(jobs)
			for range min(n, 8) {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := range jobs {
						rel := paths[start+i]
						b, err := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(rel)))
						if err != nil {
							continue
						}
						batchHits[i] = scanFileBytes(b, prefix(repo, rel), needle)
					}
				}()
			}
			wg.Wait()
			for i := 0; i < n; i++ {
				for _, hit := range batchHits[i] {
					out = append(out, hit)
					if len(out) >= limit {
						return out
					}
				}
			}
		}
	}
	return out
}

type memoryText struct {
	ID         string   `json:"id"`
	Type       string   `json:"type"`
	Summary    string   `json:"summary"`
	Evidence   string   `json:"evidence"`
	Files      []string `json:"files"`
	Confidence float64  `json:"confidence"`
}

// gatherMemory adds fresh durable_memory records above the confidence floor.
func gatherMemory(g *gathered, root, query string, cfg config.Config) {
	g.attempted = append(g.attempted, "durable_memory")
	hits, skipped, err := memory.SearchLenient(root, query, cfg.Memory.MaxResults, cfg.Memory.MinimumConfidence, true)
	if err != nil {
		g.note("memory unavailable: %v", err)
		return
	}
	if skipped > 0 {
		g.note("memory: skipped %d corrupt line(s)", skipped)
	}
	for _, h := range hits {
		g.items = append(g.items, model.ContextItem{
			Source: "durable_memory",
			Text:   compactJSON(memoryText{h.ID, h.Type, h.Summary, h.Evidence, h.Files, h.Confidence}),
			Score:  h.Score,
		})
	}
}

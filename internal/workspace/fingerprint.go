package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Taki7980/ai-workflow-v3/internal/procx"
)

// ChangedFile is one changed-file identity inside a workspace fingerprint.
type ChangedFile struct {
	Path   string  `json:"path"`
	State  string  `json:"state"`
	SHA256 *string `json:"sha256"`
}

// State is the V2-shaped workspace fingerprint contract (schema 2).
type State struct {
	Root             string        `json:"root"`
	Schema           int           `json:"schema"`
	GitHead          *string       `json:"git_head"`
	IndexStateSHA256 *string       `json:"index_state_sha256"`
	ChangedFiles     []ChangedFile `json:"changed_files"`
	Fingerprint      string        `json:"fingerprint"`
}

// CanonicalJSON encodes v like Python json.dumps(sort_keys=True,
// separators=(",", ":"), ensure_ascii=False).
func CanonicalJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(generic); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func digest(v any) string {
	b, err := CanonicalJSON(v)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Fingerprint binds a retrieval packet to the workspace state: Git HEAD,
// index-state digest (indexFiles nil means no index), and changed-file hashes.
func Fingerprint(ctx context.Context, root string, indexFiles map[string]any, changed []string) State {
	var indexDigest *string
	if indexFiles != nil {
		d := digest(indexFiles)
		indexDigest = &d
	}
	return FingerprintWithIndexDigest(ctx, root, indexDigest, changed)
}

// FingerprintWithIndexDigest binds a retrieval packet to the workspace state
// using a precomputed index-state SHA-256 digest.
func FingerprintWithIndexDigest(ctx context.Context, root string, indexStateSHA256 *string, changed []string) State {
	abs, err := filepath.Abs(root)
	if err != nil {
		abs = root
	}
	st := State{Root: abs, Schema: 2, ChangedFiles: ChangedStateWithContext(ctx, abs, changed), IndexStateSHA256: indexStateSHA256}
	if head, ok := ResolveGitHead(ctx, abs); ok && head != "" {
		st.GitHead = &head
	}
	st.Fingerprint = digest(map[string]any{
		"schema":             st.Schema,
		"git_head":           st.GitHead,
		"index_state_sha256": st.IndexStateSHA256,
		"changed_files":      st.ChangedFiles,
	})
	return st
}

// ChangedState hashes each changed path under root (present/missing/rejected/unreadable).
func ChangedState(root string, changed []string) []ChangedFile {
	return ChangedStateWithContext(context.Background(), root, changed)
}

// ChangedStateWithContext hashes each changed path under root, reusing
// per-request SHA-256 hashes when ctx carries a gitCache.
func ChangedStateWithContext(ctx context.Context, root string, changed []string) []ChangedFile {
	if len(changed) == 0 {
		return []ChangedFile{}
	}
	uniq := make(map[string]struct{}, len(changed))
	for _, c := range changed {
		uniq[c] = struct{}{}
	}
	paths := make([]string, 0, len(uniq))
	for p := range uniq {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	rootAbs, rootErr := resolveRoot(root)
	cache := gitCacheFrom(ctx)
	out := make([]ChangedFile, 0, len(paths))
	for _, rel := range paths {
		if filepath.IsAbs(rel) || rootErr != nil {
			out = append(out, ChangedFile{Path: rel, State: "rejected"})
			continue
		}
		_, p, err := withinResolved(rootAbs, rel)
		if err != nil {
			out = append(out, ChangedFile{Path: rel, State: "rejected"})
			continue
		}
		info, err := os.Stat(p)
		if err != nil || !info.Mode().IsRegular() {
			out = append(out, ChangedFile{Path: rel, State: "missing"})
			continue
		}
		var h string
		if cache != nil {
			h, err = cache.getFileSHA(p, func() (string, error) { return streamSHA256(p) })
		} else {
			h, err = streamSHA256(p)
		}
		if err != nil {
			out = append(out, ChangedFile{Path: rel, State: "unreadable"})
			continue
		}
		out = append(out, ChangedFile{Path: rel, State: "present", SHA256: &h})
	}
	return out
}

// ChangedFiles lists dirty paths in the control root and every included
// nested repository, prefixed with the repository's relative path.
func ChangedFiles(ctx context.Context, root string, reg Registry) []string {
	type target struct {
		prefix string
		dir    string
	}
	targets := []target{{dir: root}}
	for _, repo := range reg.Repositories {
		if !repo.Included || repo.RelativePath == "." || repo.RelativePath == "" {
			continue
		}
		targets = append(targets, target{
			prefix: strings.TrimSuffix(filepath.ToSlash(repo.RelativePath), "/") + "/",
			dir:    filepath.Join(root, filepath.FromSlash(repo.RelativePath)),
		})
	}
	results := make([][]string, len(targets))
	if len(targets) == 1 {
		results[0] = GitStatus(ctx, targets[0].dir)
	} else {
		workers := min(len(targets), 4)
		jobs := make(chan int, len(targets))
		for i := range targets {
			jobs <- i
		}
		close(jobs)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range jobs {
					results[i] = GitStatus(ctx, targets[i].dir)
				}
			}()
		}
		wg.Wait()
	}
	seen := map[string]bool{}
	out := []string{}
	for i, t := range targets {
		for _, p := range results[i] {
			full := t.prefix + p
			if !seen[full] {
				seen[full] = true
				out = append(out, full)
			}
		}
	}
	return out
}

// GitStatus returns changed file paths from `git status --porcelain=v1 -z`,
// skipping directory entries (nested repositories).
func GitStatus(ctx context.Context, dir string) []string {
	out, _ := GitStatusErr(ctx, dir)
	return out
}

// GitStatusErr is GitStatus that reports a failed or timed-out git run, so
// callers relying on "no changes" can fail closed.
func GitStatusErr(ctx context.Context, dir string) ([]string, error) {
	run := func() ([]string, error) {
		if os.Getenv("GIT_DIR") == "" && os.Getenv("GIT_WORK_TREE") == "" {
			if _, _, inGit := FindGitDir(dir); !inGit {
				return nil, errors.New("not a git repository")
			}
		}
		raw, err := procx.Output(ctx, procx.Cmd{Argv: []string{"git", "status", "--porcelain=v1", "-z", "--untracked-files=all"},
			Dir: dir, Env: procx.InheritEnv(), Timeout: 4 * time.Second, MaxStdout: 64 << 20}) // untrimmed: the leading status column is significant
		if err != nil {
			return nil, err
		}
		if len(raw) == 0 {
			return nil, nil
		}
		fields := strings.Split(string(raw), "\x00")
		out := []string{}
		for i := 0; i < len(fields); i++ {
			f := fields[i]
			if len(f) < 4 {
				continue
			}
			if f[0] == 'R' || f[0] == 'C' {
				i++ // the following field is the rename/copy source
			}
			if p := f[3:]; !strings.HasSuffix(p, "/") {
				out = append(out, p)
			}
		}
		return out, nil
	}
	if c := gitCacheFrom(ctx); c != nil {
		abs, err := filepath.Abs(dir)
		if err != nil {
			abs = dir
		}
		return c.getStatus(ctx, filepath.Clean(abs), run)
	}
	return run()
}

// resolveExisting follows symlinks in the longest existing prefix of p, so a
// not-yet-created file below a symlinked directory cannot escape the root.
func resolveExisting(p string) string {
	rest := ""
	for cur := p; ; {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

func resolveRoot(root string) (string, error) {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if resolved, e := filepath.EvalSymlinks(rootAbs); e == nil {
		rootAbs = resolved
	}
	return rootAbs, nil
}

func withinResolved(rootAbs, raw string) (rel, abs string, err error) {
	// Reject Windows NTFS Alternate Data Streams and DOS device names
	if strings.Contains(raw, ":") {
		// Allow Windows drive letter only if it is at the very beginning (e.g. C:\)
		if len(raw) < 2 || raw[1] != ':' || strings.Contains(raw[2:], ":") {
			return "", "", errors.New("invalid path: stream or device specifier not permitted")
		}
	}
	abs = raw
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(rootAbs, filepath.FromSlash(raw))
	}
	abs = resolveExisting(filepath.Clean(abs))
	rel, err = filepath.Rel(rootAbs, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", errors.New("outside workspace")
	}
	return filepath.ToSlash(rel), abs, nil
}

// Within resolves raw (relative or absolute) against root, following symlinks,
// and rejects any path that escapes the root. rel is slash-separated.
func Within(root, raw string) (rel, abs string, err error) {
	// Reject Windows NTFS Alternate Data Streams and DOS device names
	if strings.Contains(raw, ":") {
		// Allow Windows drive letter only if it is at the very beginning (e.g. C:\)
		if len(raw) < 2 || raw[1] != ':' || strings.Contains(raw[2:], ":") {
			return "", "", errors.New("invalid path: stream or device specifier not permitted")
		}
	}
	rootAbs, err := resolveRoot(root)
	if err != nil {
		return "", "", err
	}
	return withinResolved(rootAbs, raw)
}

// streamSHA256 hashes a file without loading it into memory.
func streamSHA256(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

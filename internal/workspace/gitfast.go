package workspace

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

type gitCacheKey struct{}

type statusCall struct {
	done chan struct{}
	out  []string
	err  error
}

type headCall struct {
	done chan struct{}
	head string
	ok   bool
}

type shaCall struct {
	done chan struct{}
	sha  string
	err  error
}

type gitCache struct {
	mu      sync.Mutex
	status  map[string]*statusCall
	head    map[string]*headCall
	fileSHA map[string]*shaCall
}

// WithGitCache attaches a request-scoped single-flight cache for Git HEAD,
// Git status, and changed-file SHA-256 hashes. Callers must only share the
// returned context within a single read-only request where the workspace
// contents are not mutated underneath it.
func WithGitCache(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if gitCacheFrom(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, gitCacheKey{}, &gitCache{
		status:  make(map[string]*statusCall),
		head:    make(map[string]*headCall),
		fileSHA: make(map[string]*shaCall),
	})
}

func gitCacheFrom(ctx context.Context) *gitCache {
	if ctx == nil {
		return nil
	}
	c, _ := ctx.Value(gitCacheKey{}).(*gitCache)
	return c
}

func (c *gitCache) getStatus(ctx context.Context, key string, fn func() ([]string, error)) ([]string, error) {
	c.mu.Lock()
	call, ok := c.status[key]
	if !ok {
		call = &statusCall{done: make(chan struct{})}
		c.status[key] = call
		c.mu.Unlock()
		call.out, call.err = fn()
		close(call.done)
		return slices.Clone(call.out), call.err
	}
	c.mu.Unlock()
	select {
	case <-call.done:
		return slices.Clone(call.out), call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *gitCache) getHead(ctx context.Context, key string, fn func() (string, bool)) (string, bool) {
	c.mu.Lock()
	call, ok := c.head[key]
	if !ok {
		call = &headCall{done: make(chan struct{})}
		c.head[key] = call
		c.mu.Unlock()
		call.head, call.ok = fn()
		close(call.done)
		return call.head, call.ok
	}
	c.mu.Unlock()
	select {
	case <-call.done:
		return call.head, call.ok
	case <-ctx.Done():
		return "", false
	}
}

func (c *gitCache) getFileSHA(key string, fn func() (string, error)) (string, error) {
	c.mu.Lock()
	call, ok := c.fileSHA[key]
	if !ok {
		call = &shaCall{done: make(chan struct{})}
		c.fileSHA[key] = call
		c.mu.Unlock()
		call.sha, call.err = fn()
		close(call.done)
		return call.sha, call.err
	}
	c.mu.Unlock()
	<-call.done
	return call.sha, call.err
}

// FindGitDir walks dir and its ancestors for a .git directory or gitdir file,
// returning the resolved gitDir and commonDir (which equals gitDir unless
// commondir overrides it for a linked worktree).
func FindGitDir(dir string) (gitDir, commonDir string, ok bool) {
	if dir == "" {
		dir = "."
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", "", false
	}
	st, err := os.Stat(abs)
	if err != nil || !st.IsDir() {
		return "", "", false
	}
	for cur := abs; ; {
		dot := filepath.Join(cur, ".git")
		dst, err := os.Stat(dot)
		if err == nil {
			if dst.IsDir() {
				gitDir = dot
				break
			}
			if dst.Mode().IsRegular() {
				if b, err := os.ReadFile(dot); err == nil {
					s := strings.TrimSpace(string(b))
					if len(s) >= len("gitdir:") && strings.EqualFold(s[:len("gitdir:")], "gitdir:") {
						p := strings.TrimSpace(s[len("gitdir:"):])
						if !filepath.IsAbs(p) {
							p = filepath.Join(cur, p)
						}
						p = filepath.Clean(p)
						if pst, err := os.Stat(p); err == nil && pst.IsDir() {
							gitDir = p
							break
						}
					}
				}
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", "", false
		}
		cur = parent
	}
	commonDir = gitDir
	if b, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		if cd := strings.TrimSpace(string(b)); cd != "" {
			if !filepath.IsAbs(cd) {
				cd = filepath.Join(gitDir, cd)
			}
			cd = filepath.Clean(cd)
			if cst, err := os.Stat(cd); err == nil && cst.IsDir() {
				commonDir = cd
			}
		}
	}
	return gitDir, commonDir, true
}

func isHexSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
			return false
		}
	}
	return true
}

func resolveRefFromFiles(gitDir, commonDir, ref string) (string, bool, bool) {
	if ref == "" || !filepath.IsLocal(filepath.FromSlash(ref)) {
		return "", false, false
	}
	rel := filepath.FromSlash(ref)
	for _, base := range []string{gitDir, commonDir} {
		if base == "" {
			continue
		}
		if b, err := os.ReadFile(filepath.Join(base, rel)); err == nil {
			s := strings.TrimSpace(string(b))
			if isHexSHA(s) {
				return strings.ToLower(s), true, true
			}
		}
		if base == commonDir {
			break
		}
	}
	if b, err := os.ReadFile(filepath.Join(commonDir, "packed-refs")); err == nil {
		sc := bufio.NewScanner(bytes.NewReader(b))
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" || line[0] == '#' || line[0] == '^' {
				continue
			}
			sha, name, ok := strings.Cut(line, " ")
			if ok && strings.TrimSpace(name) == ref && isHexSHA(sha) {
				return strings.ToLower(sha), true, true
			}
		}
	}
	// If refs/ exists under gitDir or commonDir, the repository uses the files
	// backend and a missing branch ref is an unborn HEAD (no commits yet).
	if st, err := os.Stat(filepath.Join(commonDir, "refs")); err == nil && st.IsDir() {
		return "", false, true
	}
	return "", false, false
}

// ResolveGitHead returns the current Git HEAD commit SHA for dir and whether
// dir belongs to a Git repository (with a valid HEAD). It resolves standard
// file/packed-refs repositories directly without spawning a git subprocess,
// falling back to `git rev-parse HEAD` only for reftable or overridden envs.
func ResolveGitHead(ctx context.Context, dir string) (string, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	abs = filepath.Clean(abs)
	resolve := func() (string, bool) {
		if os.Getenv("GIT_DIR") != "" || os.Getenv("GIT_WORK_TREE") != "" {
			h, err := gitText(ctx, abs, "rev-parse", "HEAD")
			return h, err == nil && h != ""
		}
		gitDir, commonDir, inGit := FindGitDir(abs)
		if !inGit {
			return "", false
		}
		if _, err := os.Stat(filepath.Join(gitDir, "reftable")); err == nil {
			h, err := gitText(ctx, abs, "rev-parse", "HEAD")
			return h, err == nil && h != ""
		}
		if _, err := os.Stat(filepath.Join(commonDir, "reftable")); err == nil {
			h, err := gitText(ctx, abs, "rev-parse", "HEAD")
			return h, err == nil && h != ""
		}
		b, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
		if err == nil {
			line := strings.TrimSpace(string(b))
			if len(line) >= len("ref:") && strings.EqualFold(line[:len("ref:")], "ref:") {
				ref := strings.TrimSpace(line[len("ref:"):])
				if sha, ok, handled := resolveRefFromFiles(gitDir, commonDir, ref); handled {
					return sha, ok
				}
			} else if isHexSHA(line) {
				return strings.ToLower(line), true
			}
		}
		h, err := gitText(ctx, abs, "rev-parse", "HEAD")
		return h, err == nil && h != ""
	}
	if c := gitCacheFrom(ctx); c != nil {
		return c.getHead(ctx, abs, resolve)
	}
	return resolve()
}

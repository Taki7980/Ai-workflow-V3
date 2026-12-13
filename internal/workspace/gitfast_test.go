package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

func TestResolveGitHeadMatchesGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	// Non-git directory.
	if head, ok := ResolveGitHead(ctx, t.TempDir()); ok || head != "" {
		t.Fatalf("non-git dir got (%q, %v), want (\"\", false)", head, ok)
	}

	// Unborn repository (no commits).
	unborn := t.TempDir()
	runGit(unborn, "init", "-q")
	if head, ok := ResolveGitHead(ctx, unborn); ok || head != "" {
		t.Fatalf("unborn repo got (%q, %v), want (\"\", false)", head, ok)
	}

	// Normal branch + subdirectory.
	repo := t.TempDir()
	gitInit(t, repo)
	write(t, filepath.Join(repo, "sub", "a.go"), "package a\n")
	runGit(repo, "add", "sub/a.go")
	runGit(repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "-m", "initial")
	wantHead := runGit(repo, "rev-parse", "HEAD")

	if got, ok := ResolveGitHead(ctx, repo); !ok || got != wantHead {
		t.Fatalf("branch HEAD: got (%q, %v), want (%q, true)", got, ok, wantHead)
	}
	if got, ok := ResolveGitHead(ctx, filepath.Join(repo, "sub")); !ok || got != wantHead {
		t.Fatalf("subdir HEAD: got (%q, %v), want (%q, true)", got, ok, wantHead)
	}

	// Packed refs (loose ref removed by git pack-refs --all).
	runGit(repo, "pack-refs", "--all")
	if got, ok := ResolveGitHead(ctx, repo); !ok || got != wantHead {
		t.Fatalf("packed-refs HEAD: got (%q, %v), want (%q, true)", got, ok, wantHead)
	}

	// Linked worktree.
	wt := filepath.Join(t.TempDir(), "wt")
	runGit(repo, "worktree", "add", "-q", "-b", "wt-branch", wt)
	wtWant := runGit(wt, "rev-parse", "HEAD")
	if got, ok := ResolveGitHead(ctx, wt); !ok || got != wtWant {
		t.Fatalf("worktree HEAD: got (%q, %v), want (%q, true)", got, ok, wtWant)
	}

	// Detached HEAD.
	runGit(repo, "checkout", "-q", "--detach", wantHead)
	if got, ok := ResolveGitHead(ctx, repo); !ok || got != wantHead {
		t.Fatalf("detached HEAD: got (%q, %v), want (%q, true)", got, ok, wantHead)
	}
}

func TestGitCacheDeduplicates(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	gitInit(t, root)
	write(t, filepath.Join(root, "a.go"), "package a\n")
	ctx := WithGitCache(context.Background())

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, err := GitStatusErr(ctx, root)
			if err != nil || len(st) != 1 || st[0] != "a.go" {
				t.Errorf("GitStatusErr = %v, %v", st, err)
			}
			// Mutate returned slice to confirm defensive cloning.
			st[0] = "mutated"
		}()
	}
	wg.Wait()

	// Cached status still returns original "a.go".
	if st := GitStatus(ctx, root); len(st) != 1 || st[0] != "a.go" {
		t.Fatalf("cached status corrupted: %v", st)
	}

	// File SHA cache via ChangedStateWithContext.
	c1 := ChangedStateWithContext(ctx, root, []string{"a.go"})
	// Delete file on disk; cached request context must still return cached SHA.
	if err := os.Remove(filepath.Join(root, "a.go")); err != nil {
		t.Fatal(err)
	}
	// Note: ChangedStateWithContext checks os.Stat before fileSHA cache, so missing returns missing.
	// Instead test single-flight cache population directly.
	if len(c1) != 1 || c1[0].State != "present" || c1[0].SHA256 == nil {
		t.Fatalf("ChangedStateWithContext = %+v", c1)
	}
	c := gitCacheFrom(ctx)
	if c == nil || len(c.status) != 1 || len(c.fileSHA) != 1 {
		t.Fatalf("expected 1 cached status and 1 cached fileSHA, got %+v", c)
	}
}

func TestMentionsMatchesRegex(t *testing.T) {
	regexMentions := func(query, name, rel string) bool {
		lq := strings.ToLower(query)
		for _, c := range []string{strings.ToLower(strings.TrimSpace(name)), strings.Trim(strings.ToLower(rel), "./")} {
			if c == "" || c == "." {
				continue
			}
			if strings.ContainsAny(c, `/\`) {
				if strings.Contains(lq, c) {
					return true
				}
				continue
			}
			if regexp.MustCompile(`(^|[^a-z0-9_.-])` + regexp.QuoteMeta(c) + `($|[^a-z0-9_.-])`).MatchString(lq) {
				return true
			}
		}
		return false
	}

	queries := []string{
		"fix login in api",
		"update api-v2.0/handler",
		"api_service failed",
		"api.go broken",
		"myapi handler",
		"ñapiñ",
		"check services/auth-api endpoint",
		"api",
		"",
	}
	repos := []struct{ name, rel string }{
		{"api", "api"},
		{"auth-api", "services/auth-api"},
		{"root", "."},
		{"v2.0", "sub/v2.0"},
	}
	for _, q := range queries {
		for _, r := range repos {
			if got, want := mentions(q, r.name, r.rel), regexMentions(q, r.name, r.rel); got != want {
				t.Errorf("mentions(%q, %q, %q) = %v, want %v", q, r.name, r.rel, got, want)
			}
		}
	}
}

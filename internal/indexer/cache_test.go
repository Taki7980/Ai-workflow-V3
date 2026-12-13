package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Taki7980/ai-workflow-v3/internal/storage"
	"github.com/Taki7980/ai-workflow-v3/internal/workspace"
)

func TestReadIndexFileReloadsOnlyAfterRewrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.json")
	if err := storage.WriteJSON(path, Index{Repository: "a"}); err != nil {
		t.Fatal(err)
	}
	first, err := readIndexFile(path)
	if err != nil || first.Repository != "a" {
		t.Fatalf("first read: %v %+v", err, first)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// Same size and mtime, as on a coarse clock: only file identity differs.
	if err := storage.WriteJSON(path, Index{Repository: "b"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	second, err := readIndexFile(path)
	if err != nil || second.Repository != "b" {
		t.Fatalf("rewritten file must be re-read: %v %+v", err, second)
	}
	fileCache.Lock()
	fileCache.m[path] = cachedFile{info: fileCache.m[path].info, idx: Index{Repository: "cached"}}
	fileCache.Unlock()
	if third, _ := readIndexFile(path); third.Repository != "cached" {
		t.Fatalf("unchanged file must come from cache, got %+v", third)
	}
}

func TestSearchCacheReusesAndRebuilds(t *testing.T) {
	idx := Index{Symbols: []Symbol{{Name: "parseConfig", Kind: "function", Path: "config.go", Line: 1}}}
	Search("parse config", map[string]Index{"r": idx}, 5)
	built := lastSearch.idx
	Search("config", map[string]Index{"r": idx}, 5)
	if lastSearch.idx != built {
		t.Fatal("same symbol slice must reuse the built index")
	}
	changed := Index{Symbols: slices.Clone(idx.Symbols)}
	changed.Symbols[0].Name = "renderPage"
	hits := Search("render page", map[string]Index{"r": changed}, 5)
	if lastSearch.idx == built || len(hits) != 1 || hits[0].Symbol != "renderPage" {
		t.Fatalf("new symbol slice must rebuild, got %v", hits)
	}
}

func TestSearchCacheMultiSubsetNoThrash(t *testing.T) {
	a := Index{Symbols: []Symbol{{Name: "AlphaService", Kind: "function", Path: "a.go", Line: 1}}}
	b := Index{Symbols: []Symbol{{Name: "BetaService", Kind: "function", Path: "b.go", Line: 1}}}
	lastSearch.Lock()
	lastSearch.idx = nil
	lastSearch.entries = nil
	lastSearch.Unlock()

	Search("AlphaService", map[string]Index{"a": a}, 5)
	sa := lastSearch.idx
	Search("BetaService", map[string]Index{"b": b}, 5)
	sb := lastSearch.idx
	Search("AlphaService", map[string]Index{"a": a, "b": b}, 5)
	sab := lastSearch.idx

	Search("AlphaService", map[string]Index{"a": a}, 5)
	if lastSearch.idx != sa {
		t.Fatal("subset {a} should hit MRU cache instead of rebuilding")
	}
	Search("BetaService", map[string]Index{"b": b}, 5)
	if lastSearch.idx != sb {
		t.Fatal("subset {b} should hit MRU cache instead of rebuilding")
	}
	Search("AlphaService", map[string]Index{"a": a, "b": b}, 5)
	if lastSearch.idx != sab {
		t.Fatal("subset {a,b} should hit MRU cache instead of rebuilding")
	}
}

func TestIndexStateDigestMatchesCanonicalJSON(t *testing.T) {
	indexes := map[string]Index{
		".": {
			Files: map[string]FileState{
				"a/file.go":    {SHA256: "abc123", Size: 42, MTimeNS: 1700000000},
				"b/<weird>.go": {SHA256: "def456", Size: 99, MTimeNS: 1700000001},
			},
		},
		"sub/repo": {
			Files: map[string]FileState{},
		},
		"nilfiles": {
			Files: nil,
		},
	}
	indexFiles := make(map[string]any, len(indexes))
	for rel, idx := range indexes {
		indexFiles[rel] = idx.Files
	}
	b, err := workspace.CanonicalJSON(indexFiles)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	want := hex.EncodeToString(sum[:])
	got := IndexStateDigest(indexes)
	if got != want {
		t.Fatalf("IndexStateDigest = %s, want %s (json=%s)", got, want, b)
	}
	if empty := IndexStateDigest(map[string]Index{}); empty != "" {
		t.Fatalf("empty indexes digest = %q, want empty", empty)
	}
}

func TestIncrementalNoChangeSkipsRewrite(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	repo := incrementalRepo()
	writeSource(t, root, "a.go", "package fixture\nfunc Alpha() {}\n")
	for _, args := range [][]string{{"init", "-q"}, {"add", "a.go"}, {"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "-m", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if _, _, err := BuildWithMode(context.Background(), root, repo, BuildFull); err != nil {
		t.Fatal(err)
	}
	indexPath := Path(root, repo)
	beforeInfo, err := os.Stat(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	os.SameFile(beforeInfo, beforeInfo)
	time.Sleep(20 * time.Millisecond)

	idx, stats, err := BuildWithMode(context.Background(), root, repo, BuildIncremental)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Reparsed != 0 || stats.Reused != 1 || stats.Added != 0 || stats.Changed != 0 || stats.Removed != 0 {
		t.Fatalf("unexpected stats: %#v", stats)
	}
	afterInfo, err := os.Stat(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(beforeInfo, afterInfo) || !beforeInfo.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatalf("no-op incremental build rewrote index.json")
	}
	if len(idx.History) == 0 || idx.HistoryHead == "" {
		t.Fatalf("expected git history and history_head to be retained, got history=%v head=%q", idx.History, idx.HistoryHead)
	}
}

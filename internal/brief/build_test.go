package brief

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Taki7980/ai-workflow-v3/internal/handoff"
	"github.com/Taki7980/ai-workflow-v3/internal/indexer"
	"github.com/Taki7980/ai-workflow-v3/internal/storage"
	"github.com/Taki7980/ai-workflow-v3/internal/workspace"
)

// newWorkspace creates a git-backed control root with files, a config,
// registry and index, mirroring `ai-workflow setup`.
func newWorkspace(t *testing.T, files map[string]string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	for rel, text := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	reindex(t, root)
	return root
}

func reindex(t *testing.T, root string) {
	t.Helper()
	ctx := context.Background()
	repos, err := workspace.Discover(ctx, root, 8, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := workspace.Save(root, repos); err != nil {
		t.Fatal(err)
	}
	reg := workspace.Registry{Version: workspace.RegistryVersion, ReviewRequired: true, Repositories: repos}
	if _, err := indexer.BuildWorkspaceWithMode(ctx, root, reg, indexer.BuildFull); err != nil {
		t.Fatal(err)
	}
}

const payGo = "package pay\n\n// RetryPayment retries with backoff.\nfunc RetryPayment() error {\n\treturn nil\n}\n"

func firstSource(p Packet, source string) (string, bool) {
	for _, it := range p.Context {
		if it.Source == source {
			return it.Text, true
		}
	}
	return "", false
}

func TestBriefPacketShape(t *testing.T) {
	root := newWorkspace(t, map[string]string{"pay.go": payGo})
	p, err := Build(context.Background(), root, "fix RetryPayment backoff", Options{})
	if err != nil {
		t.Fatal(err)
	}
	text, ok := firstSource(p, "lightweight_index")
	if !ok || !strings.HasPrefix(text, `{"symbol":"RetryPayment"`) || !strings.Contains(text, "func RetryPayment() error {") {
		t.Fatalf("index item = %q (context %+v)", text, p.Context)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(p.Retrieval.WorkspaceState.Fingerprint) {
		t.Fatalf("fingerprint %q", p.Retrieval.WorkspaceState.Fingerprint)
	}
	if p.Lane == "answer" {
		t.Fatalf("mutation routed to answer: %+v", p.RouteDecision)
	}
	if _, err := os.Stat(filepath.Join(root, "ai-workspace", "generated", "last-brief.json")); err != nil {
		t.Fatal("last-brief.json not written")
	}
	if p.EstimatedContextTokensUsed <= 0 || p.EstimatedContextTokensUsed > p.Retrieval.HardContextTokens {
		t.Fatalf("token accounting %d / %d", p.EstimatedContextTokensUsed, p.Retrieval.HardContextTokens)
	}
}

func TestBriefFingerprintChangesOnEdit(t *testing.T) {
	root := newWorkspace(t, map[string]string{"pay.go": payGo})
	opt := Options{ChangedFiles: []string{"pay.go"}}
	a, _ := Build(context.Background(), root, "fix RetryPayment", opt)
	b, _ := Build(context.Background(), root, "fix RetryPayment", opt)
	if a.Retrieval.WorkspaceState.Fingerprint != b.Retrieval.WorkspaceState.Fingerprint {
		t.Fatal("fingerprint unstable")
	}
	if err := os.WriteFile(filepath.Join(root, "pay.go"), []byte(payGo+"// edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, _ := Build(context.Background(), root, "fix RetryPayment", opt)
	if c.Retrieval.WorkspaceState.Fingerprint == a.Retrieval.WorkspaceState.Fingerprint {
		t.Fatal("fingerprint ignored edit")
	}
}

func TestBriefStaleSnippetDropped(t *testing.T) {
	root := newWorkspace(t, map[string]string{"pay.go": payGo})
	if err := os.WriteFile(filepath.Join(root, "pay.go"), []byte(payGo+"// edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := Build(context.Background(), root, "fix RetryPayment", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if text, ok := firstSource(p, "lightweight_index"); ok {
		t.Fatalf("stale index item served: %q", text)
	}
	if !slices.Contains(p.Retrieval.Fallbacks, "index stale: . (1 files)") {
		t.Fatalf("stale index not reported: %q", p.Retrieval.Fallbacks)
	}
}

func TestBriefCorruptMemoryLineSkipped(t *testing.T) {
	root := newWorkspace(t, map[string]string{"pay.go": payGo})
	rec := `{"id":"mem-aaaaaaaaaaaa","type":"decision","keywords":["retrypayment"],"summary":"RetryPayment uses jittered backoff","files":[],"source_hashes":{},"confidence":0.9}`
	if err := storage.WriteFileAtomic(filepath.Join(root, "ai-workspace", "memory", "memory.jsonl"), []byte("not json\n"+rec+"\n")); err != nil {
		t.Fatal(err)
	}
	p, err := Build(context.Background(), root, "fix RetryPayment backoff", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := firstSource(p, "durable_memory"); !ok {
		t.Fatalf("valid memory dropped because of one corrupt line: %q", p.Retrieval.Fallbacks)
	}
	if !slices.Contains(p.Retrieval.Fallbacks, "memory: skipped 1 corrupt line(s)") {
		t.Fatalf("corrupt line not reported: %q", p.Retrieval.Fallbacks)
	}
}

func TestBriefDeterministicTargetedSource(t *testing.T) {
	files := map[string]string{}
	for i := range 40 {
		files[fmt.Sprintf("f%02d.go", i)] = "package p // uses RetryPayment here\n"
	}
	root := newWorkspace(t, files)
	for _, mode := range []string{"ripgrep", "scan"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "scan" {
				old := rgPath
				rgPath = func() (string, error) { return "", errors.New("missing") }
				t.Cleanup(func() { rgPath = old })
			} else if _, err := rgPath(); err != nil {
				t.Skip("ripgrep not installed")
			}
			first := ""
			for i := range 6 {
				p, err := Build(context.Background(), root, "explain RetryPayment", Options{ChangedFiles: []string{"x"}})
				if err != nil {
					t.Fatal(err)
				}
				got := []string{}
				for _, it := range p.Context {
					if it.Source == "targeted_source" {
						got = append(got, it.Text)
					}
				}
				joined := strings.Join(got, "|")
				if i == 0 {
					first = joined
				} else if joined != first {
					t.Fatalf("run %d differs:\n%s\nvs\n%s", i, joined, first)
				}
			}
			if !strings.HasPrefix(first, "f00.go:1:") {
				t.Fatalf("targeted results not path-ordered: %s", first)
			}
		})
	}
}

func TestBriefMissingIndexDegrades(t *testing.T) {
	root := newWorkspace(t, map[string]string{"pay.go": payGo})
	reg, _ := workspace.Load(root)
	if err := os.Remove(indexer.Path(root, reg.Repositories[0])); err != nil {
		t.Fatal(err)
	}
	p, err := Build(context.Background(), root, "fix RetryPayment", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(p.Retrieval.Fallbacks, "index unavailable: . (run `ai-workflow index`)") {
		t.Fatalf("fallbacks %q", p.Retrieval.Fallbacks)
	}
}

func TestBriefTargetedSourceFallback(t *testing.T) {
	// retry.go has no symbols, so its match is not covered by an index window.
	root := newWorkspace(t, map[string]string{"pay.go": payGo, "retry.go": "package pay\n\n// callers use RetryPayment\nvar attempts = 3\n"})
	old := rgPath
	rgPath = func() (string, error) { return "", errors.New("missing") }
	t.Cleanup(func() { rgPath = old })
	p, err := Build(context.Background(), root, "fix RetryPayment", Options{})
	if err != nil {
		t.Fatal(err)
	}
	text, ok := firstSource(p, "targeted_source")
	if !ok || !strings.HasPrefix(text, "retry.go:") {
		t.Fatalf("targeted = %q context %+v", text, p.Context)
	}
	for _, it := range p.Context {
		if it.Source == "targeted_source" && strings.HasPrefix(it.Text, "pay.go:") {
			t.Fatalf("match inside the RetryPayment index window was not deduped: %q", it.Text)
		}
	}
	if !slices.Contains(p.Retrieval.Fallbacks, "ripgrep unavailable; file scan used") {
		t.Fatalf("fallbacks %q", p.Retrieval.Fallbacks)
	}
}

func TestBriefAnswerAbstains(t *testing.T) {
	root := newWorkspace(t, map[string]string{"main.go": "package main\n"})
	p, err := Build(context.Background(), root, "explain how quantum flux works", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Lane != "answer" || p.Retrieval.EvidenceState != "abstain" {
		t.Fatalf("lane %s evidence %s", p.Lane, p.Retrieval.EvidenceState)
	}
	if _, err := os.Stat(filepath.Join(root, "ai-workspace", "generated", "last-brief.json")); err == nil {
		t.Fatal("answer lane must not write last-brief.json")
	}
}

func TestBriefWriteHandoff(t *testing.T) {
	root := newWorkspace(t, map[string]string{"pay.go": payGo})
	p, err := Build(context.Background(), root, "refactor payment retry architecture", Options{WriteHandoff: true, ChangedFiles: []string{"pay.go"}})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(handoff.Path(root))
	if err != nil || !strings.Contains(string(data), "detected at routing: pay.go") || !strings.Contains(string(data), "evidence="+p.Retrieval.EvidenceState) || !strings.Contains(string(data), LastBriefPath) {
		t.Fatalf("missing routing state: %v %s", err, data)
	}
	if p.HandoffWritten != handoff.RelativePath {
		t.Fatalf("handoff_written %q", p.HandoffWritten)
	}
	if errs := handoff.Validate(root, 30); len(errs) != 0 {
		t.Fatalf("written handoff invalid: %q", errs)
	}
}

func TestBriefCRLFSnippet(t *testing.T) {
	root := newWorkspace(t, map[string]string{"pay.go": strings.ReplaceAll(payGo, "\n", "\r\n")})
	p, err := Build(context.Background(), root, "fix RetryPayment", Options{})
	if err != nil {
		t.Fatal(err)
	}
	text, ok := firstSource(p, "lightweight_index")
	if !ok || strings.Contains(text, "\r") {
		t.Fatalf("CRLF snippet %q", text)
	}
}

func TestBriefIncludesFreshMemory(t *testing.T) {
	root := newWorkspace(t, map[string]string{"pay.go": payGo})
	rec := `{"id":"mem-aaaaaaaaaaaa","type":"decision","created_at":"x","verified_at":"x","keywords":["retrypayment","retry","payment"],"summary":"RetryPayment uses jittered backoff","evidence":"","files":[],"source_hashes":{},"confidence":0.9}` + "\n"
	if err := storage.WriteFileAtomic(filepath.Join(root, "ai-workspace", "memory", "memory.jsonl"), []byte(rec)); err != nil {
		t.Fatal(err)
	}
	p, err := Build(context.Background(), root, "fix RetryPayment backoff", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if text, ok := firstSource(p, "durable_memory"); !ok || !strings.Contains(text, "jittered backoff") {
		t.Fatalf("memory item missing: %+v", p.Context)
	}
}

func TestBriefIncludesNamedNonCodeFile(t *testing.T) {
	root := newWorkspace(t, map[string]string{"pay.go": payGo, "docs/GUIDE.md": "# Guide\n\nRetry teh payment.\n"})
	p, err := Build(context.Background(), root, "fix a typo in docs/GUIDE.md", Options{ChangedFiles: []string{"x"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range p.Context {
		if it.Metadata["path"] == "docs/GUIDE.md" && strings.Contains(it.Text, "Retry teh payment.") {
			return
		}
	}
	t.Fatalf("named file missing from context: %+v", p.Context)
}

func TestBriefDropsWeakIndexHits(t *testing.T) {
	root := newWorkspace(t, map[string]string{"pay.go": payGo, "status.go": "package pay\n\ntype PaymentStatus int\n"})
	p, err := Build(context.Background(), root, "fix RetryPayment backoff", Options{ChangedFiles: []string{"x"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range p.Context {
		if it.Source == "lightweight_index" && it.Metadata["path"] == "status.go" {
			t.Fatalf("weak partial-name hit kept: %q", it.Text)
		}
	}
	if _, ok := firstSource(p, "lightweight_index"); !ok {
		t.Fatal("strong hit dropped")
	}
}

func TestBriefTaskEchoIsNotEvidence(t *testing.T) {
	// The TODO only restates the task; no code implements it yet.
	root := newWorkspace(t, map[string]string{
		"pay.go":  payGo,
		"TODO.md": "# TODO\n\n- add rate limiting to the upload endpoint\n",
	})
	p, err := Build(context.Background(), root, "add rate limiting to the upload endpoint", Options{ChangedFiles: []string{"x"}})
	if err != nil {
		t.Fatal(err)
	}
	if p.Retrieval.EvidenceState == "sufficient" {
		t.Fatalf("task echo in TODO.md counted as evidence: %+v", p.Context)
	}
}

func TestBriefKeepsOneIndexHitPerFile(t *testing.T) {
	root := newWorkspace(t, map[string]string{"pay.go": payGo + "\n// RetryPaymentLater queues a retry.\nfunc RetryPaymentLater() error {\n\treturn nil\n}\n"})
	p, err := Build(context.Background(), root, "fix RetryPayment and RetryPaymentLater", Options{ChangedFiles: []string{"x"}})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, it := range p.Context {
		if it.Source == "lightweight_index" && it.Metadata["path"] == "pay.go" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("pay.go index items = %d, want 1: %+v", n, p.Context)
	}
}

func TestBriefMultiRepoRoutingDoesNotLeakSkippedRepoIndex(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	for _, sub := range []string{"api", "web"} {
		dir := filepath.Join(root, sub)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("git", "init", "-q")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git init %s: %v %s", sub, err, out)
		}
	}
	writeFile := func(rel, body string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("api/pay.go", payGo)
	writeFile("web/app.ts", "export function RetryPayment() { return true }\n")
	reindex(t, root)

	p, err := Build(context.Background(), root, "fix RetryPayment", Options{ChangedFiles: []string{"api/pay.go"}})
	if err != nil {
		t.Fatal(err)
	}
	if p.Retrieval.RepositoryRouting == nil || len(p.Retrieval.RepositoryRouting.Skipped) != 1 {
		t.Fatalf("expected web repo to be skipped by routing: %+v", p.Retrieval.RepositoryRouting)
	}
	for _, it := range p.Candidates {
		if repo, _ := it.Metadata["repository"].(string); repo == "web" {
			t.Fatalf("skipped repository leaked into candidates: %+v", it)
		}
	}

	// Missing index in a skipped repo must not produce an index-unavailable fallback.
	reg, _ := workspace.Load(root)
	for _, r := range reg.Repositories {
		if r.RelativePath == "web" {
			if err := os.Remove(indexer.Path(root, r)); err != nil {
				t.Fatal(err)
			}
		}
	}
	p2, err := Build(context.Background(), root, "fix RetryPayment", Options{ChangedFiles: []string{"api/pay.go"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, fb := range p2.Retrieval.Fallbacks {
		if strings.Contains(fb, "index unavailable: web") {
			t.Fatalf("skipped repo reported missing index: %q", p2.Retrieval.Fallbacks)
		}
	}
}

func TestBriefNamedZeroSymbolCodeFileIncludedWhenFresh(t *testing.T) {
	const constants = "package pay\n\nconst MaxRetries = 5\n"
	root := newWorkspace(t, map[string]string{
		"pay.go":       payGo,
		"constants.go": constants,
	})
	p, err := Build(context.Background(), root, "check constants.go limit", Options{ChangedFiles: []string{"x"}})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, it := range p.Context {
		if it.Source == "lightweight_index" && it.Metadata["path"] == "constants.go" && strings.Contains(it.Text, "MaxRetries = 5") {
			found = true
		}
	}
	if !found {
		t.Fatalf("fresh named zero-symbol code file missing from context: %+v", p.Context)
	}

	// Mutating the file without reindexing must prevent serving stale contents.
	if err := os.WriteFile(filepath.Join(root, "constants.go"), []byte(constants+"const StaleEdit = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p2, err := Build(context.Background(), root, "check constants.go limit", Options{ChangedFiles: []string{"x"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range p2.Context {
		if it.Source == "lightweight_index" && it.Metadata["path"] == "constants.go" {
			t.Fatalf("stale named code file was served: %+v", it)
		}
	}
}

func BenchmarkBriefBuild(b *testing.B) {
	files := make(map[string]string, 200)
	files["pay.go"] = payGo
	for i := 1; i < 200; i++ {
		files[fmt.Sprintf("pkg/svc%d/file_%03d.go", i%10, i)] = fmt.Sprintf("package svc%d\nfunc Worker%03d() int { return %d }\n", i%10, i, i)
	}
	root := b.TempDir()
	for rel, text := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := exec.LookPath("git"); err == nil {
		cmd := exec.Command("git", "init", "-q")
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			b.Fatalf("git init: %v %s", err, out)
		}
	}
	ctx := context.Background()
	repos, err := workspace.Discover(ctx, root, 8, true)
	if err != nil {
		b.Fatal(err)
	}
	if err := workspace.Save(root, repos); err != nil {
		b.Fatal(err)
	}
	reg := workspace.Registry{Version: workspace.RegistryVersion, ReviewRequired: true, Repositories: repos}
	if _, err := indexer.BuildWorkspaceWithMode(ctx, root, reg, indexer.BuildFull); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := Build(ctx, root, "fix RetryPayment backoff", Options{ReadOnly: true, ChangedFiles: []string{"pay.go"}}); err != nil {
			b.Fatal(err)
		}
	}
}

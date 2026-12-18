package indexer

import (
	"fmt"
	"reflect"
	"testing"
)

func TestSearchFavoursFilesMatchingSeveralTerms(t *testing.T) {
	sym := func(path string, names ...string) []Symbol {
		out := []Symbol{}
		for i, n := range names {
			out = append(out, Symbol{Name: n, Kind: "function", Path: path, Line: i + 1})
		}
		return out
	}
	symbols := append(sym("lexer.go", "parseInput", "readHeader", "nextToken"), sym("types.go", "Token")...)
	// Common terms elsewhere make "token" the rarest query term, so the short
	// lone Token symbol scores highest on its own.
	for _, f := range []string{"a.go", "b.go"} {
		symbols = append(symbols, sym(f, "parseConfig", "headerName")...)
	}
	hits := Search("parse header token", map[string]Index{".": {Symbols: symbols}}, 1)
	if len(hits) != 1 || hits[0].Path != "lexer.go" {
		t.Fatalf("want lexer.go first, got %+v", hits)
	}
}

func TestSearchTopKHeapMatchesFullSort(t *testing.T) {
	symbols := make([]Symbol, 0, 500)
	history := make(map[string]float64, 20)
	for i := range 500 {
		path := fmt.Sprintf("pkg/mod%02d/handler_%03d.go", i%17, i)
		symbols = append(symbols, Symbol{
			Name: fmt.Sprintf("processPaymentToken_%03d", i%31),
			Kind: "function",
			Path: path,
			Line: (i % 40) + 1,
		})
		if i < 20 {
			history[path] = float64(i%5+1) * 0.25
		}
	}
	indexes := map[string]Index{
		"repo": {
			Symbols: symbols,
			History: history,
		},
	}
	const query = "payment token handler"
	full := Search(query, indexes, 500)
	if len(full) < 20 {
		t.Fatalf("expected >= 20 hits to exercise heap top-k pruning, got %d", len(full))
	}
	for _, limit := range []int{6, 20} {
		got := Search(query, indexes, limit)
		want := full[:limit]
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("limit=%d: top-k heap mismatch:\ngot:  %+v\nwant: %+v", limit, got, want)
		}
	}
}

// BenchmarkSearch100k tracks query latency on a monorepo-sized index, where
// Search rebuilds both BM25 indexes per query.
func BenchmarkSearch100k(b *testing.B) {
	idx := Index{}
	for i := range 100_000 {
		idx.Symbols = append(idx.Symbols, Symbol{Name: fmt.Sprintf("handleRequest%dRetry", i%5000), Kind: "function", Path: fmt.Sprintf("pkg/sub%d/file%d.go", i%500, i/10), Line: i % 300})
	}
	indexes := map[string]Index{"r": idx}
	// cold rebuilds the BM25 indexes each query, as a one-shot CLI run does;
	// warm reuses them, as the long-running MCP server does.
	b.Run("cold", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			lastSearch.idx = nil
			Search("refactor payment retry handler", indexes, 200)
		}
	})
	b.Run("warm", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			Search("refactor payment retry handler", indexes, 200)
		}
	})
	b.Run("warm_hits", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			Search("handle sub0 file", indexes, 200)
		}
	})
}

func TestSearchLayerScope(t *testing.T) {
	idx := Index{Symbols: []Symbol{{Name: "CreateAccount", Path: "accounts.go", Kind: "function", Line: 1}}}
	for _, tc := range []struct {
		query, repo string
		want        int
	}{
		{"frontend account", "services/backend", 0},
		{"backend account", "frontend", 0},
		{"frontend backend account", "backend", 1},
		{"frontend account", "shared", 1},
		{"account", "frontend", 1},
	} {
		if got := Search(tc.query, map[string]Index{tc.repo: idx}, 1); len(got) != tc.want {
			t.Errorf("%+v: %v", tc, got)
		}
	}
}

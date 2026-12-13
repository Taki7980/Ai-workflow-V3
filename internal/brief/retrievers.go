package brief

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/Taki7980/ai-workflow-v3/internal/config"
	"github.com/Taki7980/ai-workflow-v3/internal/indexer"
	"github.com/Taki7980/ai-workflow-v3/internal/model"
	"github.com/Taki7980/ai-workflow-v3/internal/provider"
	"github.com/Taki7980/ai-workflow-v3/internal/workspace"
)

const maxProviderConcurrency = 4

var (
	camelRE    = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	alnumRE    = regexp.MustCompile(`[A-Za-z0-9]+`)
	nonAlnumRE = regexp.MustCompile(`[^a-z0-9]+`)
)

func semanticTerms(s string) map[string]bool {
	out := map[string]bool{}
	for _, t := range alnumRE.FindAllString(strings.ToLower(camelRE.ReplaceAllString(s, "$1 $2")), -1) {
		if len(t) >= 2 {
			out[t] = true
		}
	}
	return out
}

func trigrams(s string) map[string]bool {
	c := strings.TrimSpace(nonAlnumRE.ReplaceAllString(strings.ToLower(s), " "))
	out := map[string]bool{}
	if len(c) < 3 {
		if c != "" {
			out[c] = true
		}
		return out
	}
	for i := 0; i+3 <= len(c); i++ {
		out[c[i:i+3]] = true
	}
	return out
}

func jaccard(a, b map[string]bool) float64 {
	inter, union := 0, len(b)
	for k := range a {
		if b[k] {
			inter++
		} else {
			union++
		}
	}
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func hybridSimilaritySlow(query, candidate string) float64 {
	bonus := 0.0
	if strings.Contains(strings.ToLower(candidate), strings.ToLower(strings.TrimSpace(query))) {
		bonus = .25
	}
	return min(1, .7*jaccard(semanticTerms(query), semanticTerms(candidate))+.3*jaccard(trigrams(query), trigrams(candidate))+bonus)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func isASCIILowerOrDigit(c byte) bool { return 'a' <= c && c <= 'z' || '0' <= c && c <= '9' }
func isASCIIUpper(c byte) bool        { return 'A' <= c && c <= 'Z' }
func isASCIIAlnum(c byte) bool        { return isASCIILowerOrDigit(c) || isASCIIUpper(c) }

func packTri3(a, b, c byte) uint32 {
	return uint32(3)<<24 | uint32(a)<<16 | uint32(b)<<8 | uint32(c)
}

func packTriBytes(b []byte) uint32 {
	switch len(b) {
	case 1:
		return uint32(1)<<24 | uint32(b[0])<<16
	case 2:
		return uint32(2)<<24 | uint32(b[0])<<16 | uint32(b[1])<<8
	case 3:
		return packTri3(b[0], b[1], b[2])
	}
	return 0
}

type termSpan struct {
	start, end uint32
}

type semanticScratch struct {
	rawLower  []byte
	normBuf   []byte
	termSpans []termSpan
	triBuf    []uint32
}

type semanticQuery struct {
	ascii       bool
	raw         string
	qLowerBytes []byte
	termSet     map[string]struct{}
	tris        []uint32
}

func newSemanticQuery(query string) semanticQuery {
	qTrim := strings.TrimSpace(query)
	qLower := strings.ToLower(qTrim)
	ascii := isASCII(query)
	terms := semanticTerms(query)
	termSet := make(map[string]struct{}, len(terms))
	for t := range terms {
		termSet[t] = struct{}{}
	}
	var tris []uint32
	if ascii {
		triMap := trigrams(query)
		tris = make([]uint32, 0, len(triMap))
		for tri := range triMap {
			tris = append(tris, packTriBytes([]byte(tri)))
		}
		slices.Sort(tris)
	}
	return semanticQuery{
		ascii:       ascii,
		raw:         query,
		qLowerBytes: []byte(qLower),
		termSet:     termSet,
		tris:        tris,
	}
}

func scanSegTermSpans(seg string, base int, spans []termSpan) []termSpan {
	for i := 0; i < len(seg); {
		if !isASCIIAlnum(seg[i]) {
			i++
			continue
		}
		j := i + 1
		for j < len(seg) && isASCIIAlnum(seg[j]) {
			j++
		}
		start := i
		for k := i + 1; k < j; k++ {
			if isASCIILowerOrDigit(seg[k-1]) && isASCIIUpper(seg[k]) {
				if k-start >= 2 {
					spans = append(spans, termSpan{uint32(base + start), uint32(base + k)})
				}
				start = k
			}
		}
		if j-start >= 2 {
			spans = append(spans, termSpan{uint32(base + start), uint32(base + j)})
		}
		i = j
	}
	return spans
}

func (q semanticQuery) scoreSymbol(name, kind, path string, sc *semanticScratch) float64 {
	if !q.ascii || !isASCII(name) || !isASCII(kind) || !isASCII(path) {
		return hybridSimilaritySlow(q.raw, name+" "+kind+" "+path)
	}
	needLen := len(name) + 1 + len(kind) + 1 + len(path)
	raw := sc.rawLower[:0]
	if cap(raw) < needLen {
		raw = make([]byte, 0, max(needLen, 128))
	}
	appendLower := func(dst []byte, s string) []byte {
		for i := 0; i < len(s); i++ {
			c := s[i]
			if isASCIIUpper(c) {
				c += 'a' - 'A'
			}
			dst = append(dst, c)
		}
		return dst
	}
	nameOff := 0
	raw = appendLower(raw, name)
	raw = append(raw, ' ')
	kindOff := len(raw)
	raw = appendLower(raw, kind)
	raw = append(raw, ' ')
	pathOff := len(raw)
	raw = appendLower(raw, path)
	sc.rawLower = raw

	bonus := 0.0
	if bytes.Contains(raw, q.qLowerBytes) {
		bonus = .25
	}

	termJaccard := 0.0
	if len(q.termSet) > 0 {
		spans := sc.termSpans[:0]
		spans = scanSegTermSpans(name, nameOff, spans)
		spans = scanSegTermSpans(kind, kindOff, spans)
		spans = scanSegTermSpans(path, pathOff, spans)
		sc.termSpans = spans
		if len(spans) > 0 {
			if len(spans) <= 16 {
				for i := 1; i < len(spans); i++ {
					v := spans[i]
					vb := raw[v.start:v.end]
					j := i - 1
					for j >= 0 && bytes.Compare(raw[spans[j].start:spans[j].end], vb) > 0 {
						spans[j+1] = spans[j]
						j--
					}
					spans[j+1] = v
				}
			} else {
				slices.SortFunc(spans, func(a, b termSpan) int {
					return bytes.Compare(raw[a.start:a.end], raw[b.start:b.end])
				})
			}
			candUnique := 0
			termInter := 0
			var prev []byte
			for i, sp := range spans {
				tok := raw[sp.start:sp.end]
				if i > 0 && bytes.Equal(tok, prev) {
					continue
				}
				prev = tok
				candUnique++
				if _, hit := q.termSet[string(tok)]; hit {
					termInter++
				}
			}
			if union := len(q.termSet) + candUnique - termInter; union > 0 {
				termJaccard = float64(termInter) / float64(union)
			}
		}
	}

	triJaccard := 0.0
	if len(q.tris) > 0 {
		norm := sc.normBuf[:0]
		inSpace := true
		for _, b := range raw {
			if isASCIILowerOrDigit(b) {
				norm = append(norm, b)
				inSpace = false
			} else if !inSpace {
				norm = append(norm, ' ')
				inSpace = true
			}
		}
		if len(norm) > 0 && norm[len(norm)-1] == ' ' {
			norm = norm[:len(norm)-1]
		}
		sc.normBuf = norm
		if len(norm) > 0 {
			triInter := 0
			candTriUnique := 0
			if len(norm) < 3 {
				candTriUnique = 1
				if slices.Contains(q.tris, packTriBytes(norm)) {
					triInter = 1
				}
			} else {
				tris := sc.triBuf[:0]
				for i := 0; i+3 <= len(norm); i++ {
					tris = append(tris, packTri3(norm[i], norm[i+1], norm[i+2]))
				}
				slices.Sort(tris)
				tris = slices.Compact(tris)
				sc.triBuf = tris
				candTriUnique = len(tris)
				i, j := 0, 0
				for i < len(q.tris) && j < len(tris) {
					qt, ct := q.tris[i], tris[j]
					if qt == ct {
						triInter++
						i++
						j++
					} else if qt < ct {
						i++
					} else {
						j++
					}
				}
			}
			if union := len(q.tris) + candTriUnique - triInter; union > 0 {
				triJaccard = float64(triInter) / float64(union)
			}
		}
	}

	return min(1, .7*termJaccard+.3*triJaccard+bonus)
}

// hybridSimilarity ports V2 _hybrid_similarity: token Jaccard, trigram
// Jaccard and an exact-phrase bonus.
func hybridSimilarity(query, candidate string) float64 {
	sq := newSemanticQuery(query)
	if !sq.ascii || !isASCII(candidate) {
		return hybridSimilaritySlow(query, candidate)
	}
	var sc semanticScratch
	return sq.scoreSymbol(candidate, "", "", &sc)
}

// gatherBuiltinSemantic ranks indexed symbols by hybrid similarity and emits
// at most two fresh 3-line snippets (V2 builtin-local provider).
func gatherBuiltinSemantic(g *gathered, root, query string, repos []workspace.Repository, indexes map[string]indexer.Index, limit int) {
	type cand struct {
		score float64
		repo  workspace.Repository
		sym   indexer.Symbol
	}
	sq := newSemanticQuery(query)
	var sc semanticScratch
	ranked := []cand{}
	for _, r := range repos {
		idx, ok := indexes[r.RelativePath]
		if !ok {
			continue
		}
		for _, s := range idx.Symbols {
			if score := sq.scoreSymbol(s.Name, s.Kind, s.Path, &sc); score >= .08 {
				ranked = append(ranked, cand{score, r, s})
			}
		}
	}
	slices.SortFunc(ranked, func(a, b cand) int {
		if a.score > b.score {
			return -1
		}
		if a.score < b.score {
			return 1
		}
		if pa, pb := prefix(a.repo.RelativePath, a.sym.Path), prefix(b.repo.RelativePath, b.sym.Path); pa != pb {
			return strings.Compare(pa, pb)
		}
		if a.sym.Line < b.sym.Line {
			return -1
		}
		if a.sym.Line > b.sym.Line {
			return 1
		}
		return 0
	})
	seen, added := map[string]bool{}, 0
	for _, c := range ranked {
		if added >= min(2, max(1, limit)) {
			break
		}
		rel := prefix(c.repo.RelativePath, c.sym.Path)
		key := fmt.Sprintf("%s:%d", rel, c.sym.Line)
		if seen[key] {
			continue
		}
		seen[key] = true
		lines, _ := g.cachedFreshLines(root, c.repo.RelativePath, c.sym.Path, indexes[c.repo.RelativePath].Files[c.sym.Path].SHA256)
		if lines == nil {
			continue
		}
		lo, hi := max(1, c.sym.Line-1), min(len(lines), c.sym.Line+1)
		snippet := []string{}
		for n := lo; n <= hi; n++ {
			snippet = append(snippet, fmt.Sprintf("%d: %s", n, lines[n-1]))
		}
		if len(snippet) == 0 {
			continue
		}
		g.items = append(g.items, model.ContextItem{
			Source: "semantic", Text: key + "\n" + strings.Join(snippet, "\n"), Score: c.score,
			Metadata: map[string]any{"repository": c.repo.RelativePath, "repository_id": c.repo.RepositoryID, "path": c.sym.Path,
				"line": c.sym.Line, "symbol": c.sym.Name, "kind": c.sym.Kind, "retriever": "semantic", "provider": config.BuiltinSemanticProvider},
		})
		added++
	}
}

// runProvider executes a resolved provider once per included repository.
func runProvider(ctx context.Context, g *gathered, root string, spec provider.Spec, query, intent, source string, defaults map[string]any,
	repos []workspace.Repository, changed []string, limit int, errs map[string]string, errKey string) {
	// Bounded concurrency across repositories; results merge in repository order.
	results := make([]provider.Result, len(repos))
	sem := make(chan struct{}, maxProviderConcurrency)
	var wg sync.WaitGroup
	for i, r := range repos {
		meta := map[string]any{"repository": r.RelativePath, "repository_id": r.RepositoryID}
		for k, v := range defaults {
			meta[k] = v
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = provider.Run(ctx, spec, provider.Request{Query: query, Root: filepath.Join(root, filepath.FromSlash(r.RelativePath)),
				Limit: max(1, limit), Intent: intent, ChangedFiles: changed, Defaults: meta}, source)
		}()
	}
	wg.Wait()
	for i, r := range repos {
		res := results[i]
		if !res.OK() {
			errs[errKey] = res.ErrorKind + ": " + res.Error
			g.note("%s failed for %s: %s", errKey, r.RelativePath, res.ErrorKind)
			continue
		}
		g.items = append(g.items, res.Items...)
	}
}

// gatherSemantic runs the configured semantic provider (V2 semantic_result).
func gatherSemantic(ctx context.Context, g *gathered, root, query string, repos []workspace.Repository, indexes map[string]indexer.Index,
	cfg config.Config, changed []string, skipped, errs map[string]string) {
	sc := cfg.Context.Semantic
	limit := sc.MaxResults
	if limit <= 0 {
		limit = cfg.Context.MaxResultsPerSource
	}
	id := sc.SemanticProviderID()
	switch {
	case strings.EqualFold(sc.Mode, "off"):
		skipped["semantic"] = "semantic provider disabled"
		return
	case id == config.BuiltinSemanticProvider:
		g.attempted = append(g.attempted, "semantic")
		gatherBuiltinSemantic(g, root, query, repos, indexes, limit)
		return
	case id == "" && !provider.UnsafeRepoCommandsEnabled():
		skipped["semantic"] = "repository-defined semantic command requires " + provider.UnsafeRepoCommandEnv + "=1"
		return
	}
	raw := map[string]any{"name": "semantic"}
	if id != "" {
		raw["provider_id"] = id
	} else if env := strings.TrimSpace(os.Getenv("AI_WORKFLOW_SEMANTIC_CMD")); env != "" {
		raw["command"] = env
	} else {
		raw["command"] = sc.Command
	}
	if sc.TimeoutSeconds > 0 {
		raw["timeout_seconds"] = sc.TimeoutSeconds
	}
	if sc.MaxOutputBytes > 0 {
		raw["max_output_bytes"] = sc.MaxOutputBytes
	}
	b, _ := json.Marshal(raw)
	spec, err := provider.ResolveProject(root, b, "semantic")
	if err != nil {
		errs["semantic"] = "configuration: " + err.Error()
		g.note("semantic provider unavailable: %s", err)
		return
	}
	g.attempted = append(g.attempted, "semantic")
	runProvider(ctx, g, root, spec, query, "semantic", "semantic", map[string]any{"retriever": "semantic"}, repos, changed, limit, errs, "semantic")
}

var validIntents = map[string]bool{"exact": true, "semantic": true, "structural": true, "mixed": true, "all": true}

// gatherExternal runs every enabled external retriever registered for intent
// (V2 retriever_plugins). Each failure degrades to the remaining evidence.
func gatherExternal(ctx context.Context, g *gathered, root, query, intent string, repos []workspace.Repository, cfg config.Config,
	changed []string, errs map[string]string) {
	for i, raw := range cfg.Context.ExternalRetrievers {
		var head struct {
			Name       string          `json:"name"`
			Enabled    *bool           `json:"enabled"`
			ProviderID string          `json:"provider_id"`
			Command    json.RawMessage `json:"command"`
			Intents    []string        `json:"intents"`
			MaxResults int             `json:"max_results"`
		}
		if json.Unmarshal(raw, &head) != nil || strings.TrimSpace(head.Name) == "" || (head.Enabled != nil && !*head.Enabled) {
			continue
		}
		intents := head.Intents
		if len(intents) == 0 {
			intents = []string{"all"}
		}
		match, valid := false, true
		for _, it := range intents {
			it = strings.ToLower(strings.TrimSpace(it))
			valid = valid && validIntents[it]
			match = match || it == "all" || it == intent
		}
		if !valid || !match {
			continue
		}
		name := strings.TrimSpace(head.Name)
		key := "external:" + name
		spec, err := provider.ResolveProject(root, raw, name)
		if err != nil {
			errs[key] = fmt.Sprintf("configuration (external_retrievers[%d]): %s", i, err)
			continue
		}
		g.attempted = append(g.attempted, key)
		limit := head.MaxResults
		if limit <= 0 {
			limit = cfg.Context.MaxResultsPerSource
		}
		runProvider(ctx, g, root, spec, query, intent, key, map[string]any{"retriever": name, "plugin": true}, repos, changed, limit, errs, key)
	}
}

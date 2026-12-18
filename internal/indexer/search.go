package indexer

import (
	"fmt"
	"math"
	"path"
	"slices"
	"strings"

	"github.com/Taki7980/ai-workflow-v3/internal/retrieval"
	"github.com/Taki7980/ai-workflow-v3/internal/workspace"
)

type Hit struct {
	Repository string  `json:"repository"`
	Path       string  `json:"path"`
	Line       int     `json:"line"`
	Kind       string  `json:"kind"`
	Symbol     string  `json:"symbol"`
	Score      float64 `json:"score"`
}

func loadRaw(controlRoot string, repo workspace.Repository) (Index, error) {
	return readIndexFile(Path(controlRoot, repo))
}

// Load reads and validates the on-disk index for repo within the workspace
// rooted at controlRoot. Stale or incompatible index state is rejected.
func Load(controlRoot string, repo workspace.Repository) (Index, error) {
	idx, err := loadRaw(controlRoot, repo)
	if err != nil {
		return Index{}, err
	}
	if idx.Version != IndexVersion {
		return Index{}, fmt.Errorf("unsupported index version %d (want %d)", idx.Version, IndexVersion)
	}
	if idx.Repository != repo.RelativePath {
		return Index{}, fmt.Errorf("index repository %q does not match %q", idx.Repository, repo.RelativePath)
	}
	if idx.RepositoryID != repo.RepositoryID {
		return Index{}, fmt.Errorf("index repository id mismatch for %s", repo.RelativePath)
	}
	if idx.ExtractorRevision != currentExtractorRevision() {
		return Index{}, fmt.Errorf("index extractor revision %q does not match current %q", idx.ExtractorRevision, currentExtractorRevision())
	}
	return idx, nil
}

// fileBM25B is the length normalisation for whole-file documents, below the
// symbol-level 0.75 because large central files are the ones changes touch
// most (BugLocator, Zhou et al., ICSE 2012).
const fileBM25B = 0.3

// historyWeight scales the change-history prior: the most recently and often
// changed file scores up to 1.5x. Held-out commits, prior off -> on: V2 file
// recall@5 .682->.703, ky MRR .432->.492, cobra .666->.673, click .616->.629.
const historyWeight = 0.5

// Search ranks the symbols across all indexes against query using BM25 and
// returns up to limit hits (defaulting to 6 when limit is non-positive),
// ordered by descending relevance score. A symbol's score adds its file's
// BM25 score over the file name and every symbol name in the file, so a file
// matching several query terms across symbols outranks a lone name match.
// The sum is then scaled by the file's change-history prior (fileHistory),
// on a log scale relative to the repository's most changed file; an index
// without history ranks by text alone.
// Directories stay out of the file document: the symbol text already carries
// the full path, and counting directory terms twice let a "tests" directory
// outrank the definition a query names.
// Indexes are treated as read-only: the built BM25 indexes are cached across
// calls while each repository's symbol slice is the same one (searchIndexes).
type scoredSearchHit struct {
	doc        int32
	symScore   float64
	totalScore float64
	hit        Hit
}

func betterScoredHit(a, b scoredSearchHit) bool {
	if a.totalScore != b.totalScore {
		return a.totalScore > b.totalScore
	}
	if a.symScore != b.symScore {
		return a.symScore > b.symScore
	}
	return a.doc < b.doc
}

func siftDownMinHit(h []scoredSearchHit, i, n int) {
	for {
		left := 2*i + 1
		if left >= n {
			return
		}
		worst := left
		if right := left + 1; right < n && betterScoredHit(h[left], h[right]) {
			worst = right
		}
		if !betterScoredHit(h[i], h[worst]) {
			return
		}
		h[i], h[worst] = h[worst], h[i]
		i = worst
	}
}

// An explicit layer conflicts only with an unambiguous opposite path.
// Unlabelled repositories and cross-layer queries retain normal ranking.
func layer(terms []string) string {
	front, back := slices.Contains(terms, "frontend"), slices.Contains(terms, "backend")
	if front == back {
		return ""
	}
	if front {
		return "frontend"
	}
	return "backend"
}

// LayerFilter constrains explicit frontend/backend requests without treating
// a compound identifier (e.g. BackendClient) as a repository directive.
func LayerFilter(query string) func(string) bool {
	requested := layer(strings.Fields(strings.ToLower(query)))
	return func(location string) bool {
		if requested == "" {
			return true
		}
		scope := layer(retrieval.Tokenize(location))
		return scope == "" || scope == requested
	}
}

func Search(query string, indexes map[string]Index, limit int) []Hit {
	si := searchIndexes(indexes)
	rawSyms := si.symbols.RankRawDocs(query)
	if len(rawSyms) == 0 {
		return []Hit{}
	}
	rawFiles := si.files.RankRawDocs(query)
	var fileScore map[int32]float64
	if len(rawFiles) > 0 {
		fileScore = make(map[int32]float64, len(rawFiles))
		for _, r := range rawFiles {
			fileScore[r.Value] = r.Score
		}
	}
	var histScale map[string]float64
	for repo, idx := range indexes {
		if len(idx.History) == 0 {
			continue
		}
		m := 0.0
		for _, v := range idx.History {
			m = max(m, v)
		}
		if m > 0 {
			if histScale == nil {
				histScale = make(map[string]float64, len(indexes))
			}
			histScale[repo] = historyWeight / math.Log1p(m)
		}
	}
	allowed := LayerFilter(query)
	scored := make([]scoredSearchHit, 0, len(rawSyms))
	for _, r := range rawSyms {
		if !allowed(r.Value.Repository + "/" + r.Value.Path) {
			continue
		}
		total := r.Score
		if fileScore != nil {
			total += fileScore[si.symFileID[r.Doc]]
		}
		if histScale != nil {
			if scale := histScale[r.Value.Repository]; scale > 0 {
				if hv := indexes[r.Value.Repository].History[r.Value.Path]; hv > 0 {
					total *= 1 + scale*math.Log1p(hv)
				}
			}
		}
		scored = append(scored, scoredSearchHit{doc: r.Doc, symScore: r.Score, totalScore: total, hit: r.Value})
	}
	if limit <= 0 {
		limit = 6
	}
	if len(scored) > limit*4 {
		// Maintain a min-heap of the top `limit` items so we only sort `limit` items.
		for i := limit/2 - 1; i >= 0; i-- {
			siftDownMinHit(scored, i, limit)
		}
		for i := limit; i < len(scored); i++ {
			if betterScoredHit(scored[i], scored[0]) {
				scored[0] = scored[i]
				siftDownMinHit(scored, 0, limit)
			}
		}
		scored = scored[:limit]
	}
	slices.SortFunc(scored, func(a, b scoredSearchHit) int {
		if a.totalScore > b.totalScore {
			return -1
		}
		if a.totalScore < b.totalScore {
			return 1
		}
		if a.symScore > b.symScore {
			return -1
		}
		if a.symScore < b.symScore {
			return 1
		}
		if a.doc < b.doc {
			return -1
		}
		if a.doc > b.doc {
			return 1
		}
		return 0
	})
	if len(scored) > limit {
		scored = scored[:limit]
	}
	out := make([]Hit, len(scored))
	for i, s := range scored {
		h := s.hit
		h.Score = s.totalScore
		out[i] = h
	}
	return out
}

// buildSearchIndex builds the symbol BM25 index and the file BM25 index,
// whose documents are a file's name and every symbol name in it, over repos
// in order; sorted repositories make tie order deterministic across runs.
func buildSearchIndex(repos []string, indexes map[string]Index) *searchIndex {
	totalSyms := 0
	totalFiles := 0
	for _, repo := range repos {
		idx := indexes[repo]
		totalSyms += len(idx.Symbols)
		totalFiles += len(idx.Files)
	}
	symBuilder := retrieval.NewBM25Builder[Hit](totalSyms)
	symFileID := make([]int32, 0, totalSyms)
	fileBuilder := retrieval.NewBM25Builder[int32](totalFiles)
	kindTermCache := make(map[string][]int32, 8)
	var preBuf []int32

	type fileSyms struct {
		path  string
		names []string
	}
	fileBase := 0
	for _, repo := range repos {
		syms := indexes[repo].Symbols
		if len(syms) == 0 {
			continue
		}
		fileIdxByPath := make(map[string]int32, max(len(indexes[repo].Files), len(syms)/4))
		fileList := make([]fileSyms, 0, max(len(indexes[repo].Files), 16))
		prevPath := ""
		var prevLocalFileIdx int32 = -1
		var prevPathTerms []int32
		var pathTermBuf []int32

		for i := range syms {
			s := syms[i]
			var localFileIdx int32
			if s.Path == prevPath && prevLocalFileIdx >= 0 {
				localFileIdx = prevLocalFileIdx
			} else {
				var ok bool
				localFileIdx, ok = fileIdxByPath[s.Path]
				if !ok {
					localFileIdx = int32(len(fileList))
					fileIdxByPath[s.Path] = localFileIdx
					fileList = append(fileList, fileSyms{path: s.Path, names: make([]string, 0, 8)})
				}
				prevPath = s.Path
				prevLocalFileIdx = localFileIdx
				prevPathTerms = symBuilder.InternTokens(s.Path, pathTermBuf[:0])
				pathTermBuf = prevPathTerms
			}
			fileList[localFileIdx].names = append(fileList[localFileIdx].names, s.Name)

			kindTerms, ok := kindTermCache[s.Kind]
			if !ok {
				kindTerms = symBuilder.InternTokens(s.Kind, nil)
				kindTermCache[s.Kind] = kindTerms
			}
			preBuf = append(preBuf[:0], kindTerms...)
			preBuf = append(preBuf, prevPathTerms...)

			symFileID = append(symFileID, int32(fileBase)+localFileIdx)
			symBuilder.AddWithPrecomputed(
				Hit{Repository: repo, Path: s.Path, Line: s.Line, Kind: s.Kind, Symbol: s.Name},
				preBuf,
				s.Name,
			)
		}
		for localIdx, f := range fileList {
			fileBuilder.AddParts(int32(fileBase+localIdx), path.Base(f.path), f.names)
		}
		fileBase += len(fileList)
	}
	files := fileBuilder.Build()
	files.B = fileBM25B
	return &searchIndex{symbols: symBuilder.Build(), files: files, symFileID: symFileID}
}

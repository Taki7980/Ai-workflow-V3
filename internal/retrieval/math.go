package retrieval

import (
	"math"
	"slices"
	"strings"
	"sync"
)

// Tokenize splits text into lowercase ASCII alphanumeric tokens, additionally
// emitting camelCase-split sub-tokens for improved matching. Underscores and
// every non-ASCII byte separate tokens.
func Tokenize(text string) []string {
	return appendTokens(make([]string, 0, len(text)/4), text)
}

// appendTokens is Tokenize into a reusable buffer. A byte scanner instead of
// a regular expression: index builds tokenize every symbol on every query.
func appendTokens(out []string, text string) []string {
	for i := 0; i < len(text); {
		if !isAlnum(text[i]) {
			i++
			continue
		}
		j := i + 1
		for j < len(text) && isAlnum(text[j]) {
			j++
		}
		tok := text[i:j]
		i = j
		if len(tok) >= 2 {
			out = append(out, strings.ToLower(tok))
		}
		// camelCase parts are emitted only when the token splits at least once.
		start := 0
		for k := 1; k < len(tok); k++ {
			if isLower(tok[k-1]) && isUpper(tok[k]) || isUpper(tok[k-1]) && isUpper(tok[k]) && k+1 < len(tok) && isLower(tok[k+1]) {
				out = appendPart(out, tok[start:k])
				start = k
			}
		}
		if start > 0 {
			out = appendPart(out, tok[start:])
		}
	}
	return out
}

func appendPart(out []string, p string) []string {
	if len(p) >= 2 {
		out = append(out, strings.ToLower(p))
	}
	return out
}

func isLower(c byte) bool { return 'a' <= c && c <= 'z' }
func isUpper(c byte) bool { return 'A' <= c && c <= 'Z' }
func isAlnum(c byte) bool { return isLower(c) || isUpper(c) || '0' <= c && c <= '9' }

// stems maps tokens to a crude English stem so task prose ("gathering",
// "tiers") matches identifiers ("gather", "tier"). BM25 only: routing counts
// raw Tokenize output and must stay V2-identical.
func stems(toks []string) []string {
	for i, t := range toks {
		switch n := len(t); {
		case n > 5 && strings.HasSuffix(t, "ing"):
			t = t[:n-3]
		case n > 4 && strings.HasSuffix(t, "ed"):
			t = t[:n-2]
		case n > 3 && strings.HasSuffix(t, "s") && !strings.HasSuffix(t, "ss"):
			t = t[:n-1]
		}
		if len(t) > 4 && strings.HasSuffix(t, "e") {
			t = t[:len(t)-1]
		}
		toks[i] = t
	}
	return toks
}

func stemBytesInPlace(b []byte) []byte {
	switch n := len(b); {
	case n > 5 && b[n-3] == 'i' && b[n-2] == 'n' && b[n-1] == 'g':
		b = b[:n-3]
	case n > 4 && b[n-2] == 'e' && b[n-1] == 'd':
		b = b[:n-2]
	case n > 3 && b[n-1] == 's' && b[n-2] != 's':
		b = b[:n-1]
	}
	if len(b) > 4 && b[len(b)-1] == 'e' {
		b = b[:len(b)-1]
	}
	return b
}

// forEachStemmedToken scans text identically to appendTokens + stems without
// allocating per-token strings, invoking fn with each stemmed lowercase ASCII
// token stored temporarily in buf.
func forEachStemmedToken(text string, buf []byte, fn func(tok []byte)) []byte {
	emit := func(sub string) {
		if len(sub) < 2 {
			return
		}
		if cap(buf) < len(sub) {
			buf = make([]byte, len(sub))
		} else {
			buf = buf[:len(sub)]
		}
		for i := 0; i < len(sub); i++ {
			c := sub[i]
			if isUpper(c) {
				c += 'a' - 'A'
			}
			buf[i] = c
		}
		fn(stemBytesInPlace(buf))
	}
	for i := 0; i < len(text); {
		if !isAlnum(text[i]) {
			i++
			continue
		}
		j := i + 1
		for j < len(text) && isAlnum(text[j]) {
			j++
		}
		tok := text[i:j]
		i = j
		emit(tok)
		start := 0
		for k := 1; k < len(tok); k++ {
			if isLower(tok[k-1]) && isUpper(tok[k]) || isUpper(tok[k-1]) && isUpper(tok[k]) && k+1 < len(tok) && isLower(tok[k+1]) {
				emit(tok[start:k])
				start = k
			}
		}
		if start > 0 {
			emit(tok[start:])
		}
	}
	return buf[:0]
}

type posting struct {
	doc, tf int32
}

type scoreScratch struct {
	scores  []float64
	touched []int32
}

// BM25 is an inverted index: Rank touches only documents that contain a
// query term, so query cost follows matches, not corpus size.
type BM25[T any] struct {
	K1        float64
	B         float64
	values    []T
	lengths   []int32
	termID    map[string]int32
	postings  [][]posting
	avgDL     float64
	scorePool sync.Pool
}

type Scored[T any] struct {
	Score float64
	Value T
}

// ScoredDoc is a BM25 match paired with its dense document index.
type ScoredDoc[T any] struct {
	Doc   int32
	Score float64
	Value T
}

// BM25Builder constructs a BM25 index incrementally without concatenating
// document parts or allocating intermediate token slices.
type BM25Builder[T any] struct {
	values   []T
	lengths  []int32
	termID   map[string]int32
	postings [][]posting
	totalLen int
	tokBuf   []byte
	docTerms []int32
}

// NewBM25Builder initializes a BM25Builder sized for expectedDocs documents.
func NewBM25Builder[T any](expectedDocs int) *BM25Builder[T] {
	vocabCap := min(max(expectedDocs/8, 64), 4096)
	return &BM25Builder[T]{
		values:   make([]T, 0, expectedDocs),
		lengths:  make([]int32, 0, expectedDocs),
		termID:   make(map[string]int32, vocabCap),
		postings: make([][]posting, 0, vocabCap),
		tokBuf:   make([]byte, 0, 128),
		docTerms: make([]int32, 0, 32),
	}
}

// InternTokens appends the interned stemmed term IDs of text into dst.
func (b *BM25Builder[T]) InternTokens(text string, dst []int32) []int32 {
	b.tokBuf = forEachStemmedToken(text, b.tokBuf, func(tok []byte) {
		id, ok := b.termID[string(tok)]
		if !ok {
			id = int32(len(b.postings))
			b.termID[string(tok)] = id
			b.postings = append(b.postings, nil)
		}
		dst = append(dst, id)
	})
	return dst
}

// Add appends one document composed of parts to the index.
func (b *BM25Builder[T]) Add(value T, parts ...string) {
	b.AddWithPrecomputed(value, nil, parts...)
}

// AddParts appends one document composed of head followed by tail parts without
// requiring callers to allocate a combined slice.
func (b *BM25Builder[T]) AddParts(value T, head string, tail []string) {
	docID := int32(len(b.values))
	terms := b.docTerms[:0]
	if head != "" {
		terms = b.InternTokens(head, terms)
	}
	for _, part := range tail {
		if part != "" {
			terms = b.InternTokens(part, terms)
		}
	}
	b.finishDoc(docID, value, terms)
}

// AddWithPrecomputed appends one document composed of precomputed term IDs
// plus additional text parts to the index.
func (b *BM25Builder[T]) AddWithPrecomputed(value T, precomputed []int32, parts ...string) {
	docID := int32(len(b.values))
	terms := append(b.docTerms[:0], precomputed...)
	for _, part := range parts {
		if part != "" {
			terms = b.InternTokens(part, terms)
		}
	}
	b.finishDoc(docID, value, terms)
}

func (b *BM25Builder[T]) finishDoc(docID int32, value T, terms []int32) {
	b.docTerms = terms
	n := len(terms)
	if n > 1 {
		if n <= 16 {
			for i := 1; i < n; i++ {
				v := terms[i]
				j := i - 1
				for j >= 0 && terms[j] > v {
					terms[j+1] = terms[j]
					j--
				}
				terms[j+1] = v
			}
		} else {
			slices.Sort(terms)
		}
	}
	for j := 0; j < n; {
		id := terms[j]
		k := j + 1
		for k < n && terms[k] == id {
			k++
		}
		b.postings[id] = append(b.postings[id], posting{doc: docID, tf: int32(k - j)})
		j = k
	}
	b.values = append(b.values, value)
	b.lengths = append(b.lengths, int32(n))
	b.totalLen += n
}

// Build finalizes the BM25 index without copying the builder's slices.
func (b *BM25Builder[T]) Build() *BM25[T] {
	idx := &BM25[T]{
		K1:       1.5,
		B:        .75,
		values:   b.values,
		lengths:  b.lengths,
		termID:   b.termID,
		postings: b.postings,
	}
	if len(b.values) > 0 {
		idx.avgDL = float64(b.totalLen) / float64(len(b.values))
	}
	return idx
}

// NewBM25 builds a BM25 index over texts, pairing each text with its
// corresponding value. Mismatched lengths yield an empty index.
func NewBM25[T any](texts []string, values []T) *BM25[T] {
	if len(texts) != len(values) || len(texts) == 0 {
		return &BM25[T]{K1: 1.5, B: .75}
	}
	builder := NewBM25Builder[T](len(texts))
	for i, t := range texts {
		builder.Add(values[i], t)
	}
	return builder.Build()
}

// RankRawDocs scores matching documents against query without sorting them.
func (b *BM25[T]) RankRawDocs(query string) []ScoredDoc[T] {
	if b.avgDL <= 0 || len(b.values) == 0 {
		return nil
	}
	var stackTok [64]byte
	var stackIDs [16]int32
	ids := stackIDs[:0]
	forEachStemmedToken(query, stackTok[:0], func(tok []byte) {
		if id, ok := b.termID[string(tok)]; ok {
			ids = append(ids, id)
		}
	})
	if len(ids) == 0 {
		return nil
	}
	if len(ids) > 1 {
		slices.Sort(ids)
		ids = slices.Compact(ids)
	}

	n := float64(len(b.values))
	k1Plus1 := b.K1 + 1
	k1Base := b.K1 * (1 - b.B)
	k1BOverAvg := b.K1 * b.B / b.avgDL

	if len(ids) == 1 {
		ps := b.postings[ids[0]]
		if len(ps) == 0 {
			return nil
		}
		df := float64(len(ps))
		idfK1 := math.Max(math.Log(1+(n-df+.5)/(df+.5)), .01) * k1Plus1
		out := make([]ScoredDoc[T], len(ps))
		for i, p := range ps {
			f := float64(p.tf)
			out[i] = ScoredDoc[T]{
				Doc:   p.doc,
				Score: idfK1 * f / (f + k1Base + k1BOverAvg*float64(b.lengths[p.doc])),
				Value: b.values[p.doc],
			}
		}
		return out
	}

	totalPostings := 0
	for _, id := range ids {
		totalPostings += len(b.postings[id])
	}
	if totalPostings == 0 {
		return nil
	}

	rawScratch := b.scorePool.Get()
	if rawScratch == nil && totalPostings < len(b.values)/8 {
		docIdx := make(map[int32]int32, totalPostings)
		out := make([]ScoredDoc[T], 0, totalPostings)
		for _, id := range ids {
			ps := b.postings[id]
			df := float64(len(ps))
			idfK1 := math.Max(math.Log(1+(n-df+.5)/(df+.5)), .01) * k1Plus1
			for _, p := range ps {
				f := float64(p.tf)
				contrib := idfK1 * f / (f + k1Base + k1BOverAvg*float64(b.lengths[p.doc]))
				if idx, ok := docIdx[p.doc]; ok {
					out[idx].Score += contrib
				} else {
					docIdx[p.doc] = int32(len(out))
					out = append(out, ScoredDoc[T]{Doc: p.doc, Score: contrib, Value: b.values[p.doc]})
				}
			}
		}
		return out
	}

	var sc *scoreScratch
	if rawScratch != nil {
		sc = rawScratch.(*scoreScratch)
	} else {
		sc = &scoreScratch{
			scores:  make([]float64, len(b.values)),
			touched: make([]int32, 0, min(totalPostings, len(b.values))),
		}
	}
	scores := sc.scores
	touched := sc.touched[:0]
	for _, id := range ids {
		ps := b.postings[id]
		df := float64(len(ps))
		idfK1 := math.Max(math.Log(1+(n-df+.5)/(df+.5)), .01) * k1Plus1
		for _, p := range ps {
			f := float64(p.tf)
			contrib := idfK1 * f / (f + k1Base + k1BOverAvg*float64(b.lengths[p.doc]))
			if scores[p.doc] == 0 && contrib > 0 {
				touched = append(touched, p.doc)
			}
			scores[p.doc] += contrib
		}
	}
	out := make([]ScoredDoc[T], len(touched))
	for i, doc := range touched {
		out[i] = ScoredDoc[T]{Doc: doc, Score: scores[doc], Value: b.values[doc]}
		scores[doc] = 0
	}
	sc.touched = touched[:0]
	b.scorePool.Put(sc)
	return out
}

// Rank scores the documents in b against query using the BM25 formula and
// returns those matching at least one query term, sorted by descending score;
// ties keep document order.
func (b *BM25[T]) Rank(query string) []Scored[T] {
	raw := b.RankRawDocs(query)
	if len(raw) == 0 {
		return nil
	}
	slices.SortFunc(raw, func(a, b ScoredDoc[T]) int {
		if a.Score > b.Score {
			return -1
		}
		if a.Score < b.Score {
			return 1
		}
		if a.Doc < b.Doc {
			return -1
		}
		if a.Doc > b.Doc {
			return 1
		}
		return 0
	})
	out := make([]Scored[T], len(raw))
	for i, r := range raw {
		out[i] = Scored[T]{Score: r.Score, Value: r.Value}
	}
	return out
}

type Ranked[T any] struct {
	Value T
	Key   string
}

// RRF combines multiple ranked lists using Reciprocal Rank Fusion with
// smoothing constant k (defaulting to 60 when non-positive), returning the
// fused results sorted by descending score.
func RRF[T any](rankings [][]Ranked[T], k float64) []Scored[T] {
	if k <= 0 {
		k = 60
	}
	scores := map[string]float64{}
	values := map[string]T{}
	order := map[string]int{}
	seen := 0
	for _, ranking := range rankings {
		local := map[string]struct{}{}
		for i, item := range ranking {
			if _, ok := local[item.Key]; ok {
				continue
			}
			local[item.Key] = struct{}{}
			if _, ok := order[item.Key]; !ok {
				order[item.Key] = seen
				seen++
				values[item.Key] = item.Value
			}
			scores[item.Key] += 1 / (k + float64(i+1))
		}
	}
	keys := make([]string, 0, len(scores))
	for k := range scores {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		if scores[a] > scores[b] {
			return -1
		}
		if scores[a] < scores[b] {
			return 1
		}
		if order[a] < order[b] {
			return -1
		}
		if order[a] > order[b] {
			return 1
		}
		return 0
	})
	out := make([]Scored[T], 0, len(keys))
	for _, key := range keys {
		out = append(out, Scored[T]{Score: scores[key], Value: values[key]})
	}
	return out
}

// Jaccard returns the Jaccard similarity coefficient between sets a and b,
// or 0 if they have no elements in common.
func Jaccard(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	inter := 0
	for x := range a {
		if _, ok := b[x]; ok {
			inter++
		}
	}
	if inter == 0 {
		return 0
	}
	return float64(inter) / float64(len(a)+len(b)-inter)
}

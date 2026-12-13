package indexer

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strconv"
	"sync"

	"github.com/Taki7980/ai-workflow-v3/internal/retrieval"
)

// The MCP server answers every request in one long-running process, so it
// would otherwise re-read each index file and rebuild both BM25 indexes per
// query. These caches skip both while the inputs are unchanged. Cached
// indexes are shared between callers and must be treated as read-only.

type cachedFile struct {
	info os.FileInfo
	idx  Index
}

var fileCache = struct {
	sync.Mutex
	m map[string]cachedFile
}{m: map[string]cachedFile{}}

// readIndexFile decodes the index at path, reusing the last decode while the
// file is the same one with the same size and modification time. Index
// writes replace the file by rename, so a rebuild is a different file even
// where modification times are coarse.
func readIndexFile(path string) (Index, error) {
	st, err := os.Stat(path)
	if err != nil {
		return Index{}, err
	}
	// On Windows Stat loads the file ID lazily from the path on first
	// comparison; load it now, or a cached FileInfo would always match the
	// file currently at path.
	os.SameFile(st, st)
	fileCache.Lock()
	c, ok := fileCache.m[path]
	fileCache.Unlock()
	if ok && os.SameFile(c.info, st) && c.info.Size() == st.Size() && c.info.ModTime().Equal(st.ModTime()) {
		return c.idx, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return Index{}, err
	}
	var idx Index
	if err := json.Unmarshal(b, &idx); err != nil {
		return Index{}, err
	}
	fileCache.Lock()
	fileCache.m[path] = cachedFile{info: st, idx: idx}
	fileCache.Unlock()
	return idx, nil
}

// searchKey identifies one repository's symbols by the identity of their
// backing array, which readIndexFile keeps stable for an unchanged file.
type searchKey struct {
	repo  string
	first *Symbol
	n     int
}

type searchIndex struct {
	keys      []searchKey
	symbols   *retrieval.BM25[Hit]
	files     *retrieval.BM25[int32]
	symFileID []int32
}

const maxSearchCacheEntries = 8

var lastSearch = struct {
	sync.Mutex
	idx     *searchIndex
	entries []*searchIndex
}{}

// searchIndexes returns the symbol and file BM25 indexes over indexes,
// caching up to maxSearchCacheEntries distinct repository subsets so
// multi-repository routing does not thrash the cache.
func searchIndexes(indexes map[string]Index) *searchIndex {
	repos := slices.Sorted(maps.Keys(indexes))
	keys := make([]searchKey, len(repos))
	for i, repo := range repos {
		syms := indexes[repo].Symbols
		keys[i] = searchKey{repo: repo, n: len(syms)}
		if len(syms) > 0 {
			keys[i].first = &syms[0]
		}
	}
	lastSearch.Lock()
	if lastSearch.idx == nil {
		lastSearch.entries = nil
	} else if slices.Equal(lastSearch.idx.keys, keys) {
		cached := lastSearch.idx
		lastSearch.Unlock()
		return cached
	} else {
		for idx, e := range lastSearch.entries {
			if slices.Equal(e.keys, keys) {
				if idx > 0 {
					copy(lastSearch.entries[1:idx+1], lastSearch.entries[:idx])
					lastSearch.entries[0] = e
				}
				lastSearch.idx = e
				lastSearch.Unlock()
				return e
			}
		}
	}
	lastSearch.Unlock()

	s := buildSearchIndex(repos, indexes)
	s.keys = keys

	lastSearch.Lock()
	lastSearch.idx = s
	lastSearch.entries = append([]*searchIndex{s}, lastSearch.entries...)
	if len(lastSearch.entries) > maxSearchCacheEntries {
		lastSearch.entries = lastSearch.entries[:maxSearchCacheEntries]
	}
	lastSearch.Unlock()
	return s
}

func appendJSONString(buf []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b < 0x20 || b == '"' || b == '\\' || b >= 0x80 {
			var jb bytes.Buffer
			enc := json.NewEncoder(&jb)
			enc.SetEscapeHTML(false)
			_ = enc.Encode(s)
			return append(buf, bytes.TrimSuffix(jb.Bytes(), []byte("\n"))...)
		}
	}
	buf = append(buf, '"')
	buf = append(buf, s...)
	return append(buf, '"')
}

// IndexStateDigest computes the SHA-256 hex digest of the canonical JSON
// representation of all index.Files maps without allocating an intermediate
// map[string]any tree. Returns "" when indexes is empty.
func IndexStateDigest(indexes map[string]Index) string {
	if len(indexes) == 0 {
		return ""
	}
	h := sha256.New()
	buf := make([]byte, 0, 8192)
	flush := func(force bool) {
		if force || len(buf) >= 4096 {
			_, _ = h.Write(buf)
			buf = buf[:0]
		}
	}
	buf = append(buf, '{')
	repos := slices.Sorted(maps.Keys(indexes))
	var pathBuf []string
	for ri, repo := range repos {
		if ri > 0 {
			buf = append(buf, ',')
		}
		buf = appendJSONString(buf, repo)
		buf = append(buf, ':')
		files := indexes[repo].Files
		if files == nil {
			buf = append(buf, "null"...)
			flush(false)
			continue
		}
		buf = append(buf, '{')
		pathBuf = pathBuf[:0]
		for p := range files {
			pathBuf = append(pathBuf, p)
		}
		slices.Sort(pathBuf)
		for fi, p := range pathBuf {
			if fi > 0 {
				buf = append(buf, ',')
			}
			fs := files[p]
			buf = appendJSONString(buf, p)
			buf = append(buf, `:{"mtime_ns":`...)
			buf = strconv.AppendInt(buf, fs.MTimeNS, 10)
			buf = append(buf, `,"sha256":`...)
			buf = appendJSONString(buf, fs.SHA256)
			buf = append(buf, `,"size":`...)
			buf = strconv.AppendInt(buf, fs.Size, 10)
			buf = append(buf, '}')
			flush(false)
		}
		buf = append(buf, '}')
		flush(false)
	}
	buf = append(buf, '}')
	flush(true)
	return hex.EncodeToString(h.Sum(nil))
}

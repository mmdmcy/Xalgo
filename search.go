package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
)

// Retrieval: the clone is cut into chunks of chunkLines lines, each chunk
// and the query are split into identifier parts, and chunks are ranked by
// BM25 over those parts. Only the query's terms are counted, so nothing is
// indexed ahead of time.
const (
	chunkLines  = 40
	chunkStep   = 30
	maxFileSize = 512 << 10
	bm25K1      = 1.2
	bm25B       = 0.75
	perFileMax  = 2
)

// skipDirs are folders that hold no first-party source.
var skipDirs = map[string]bool{
	".git": true, "node_modules": true, "vendor": true, "third_party": true,
	"target": true, "dist": true, "build": true, ".venv": true, "venv": true,
	"__pycache__": true,
}

// skipExts are files that are binary, generated or data.
var skipExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".svg": true, ".ico": true,
	".pdf": true, ".zip": true, ".gz": true, ".tgz": true, ".tar": true, ".jar": true,
	".bin": true, ".so": true, ".a": true, ".o": true, ".pyc": true, ".class": true,
	".npy": true, ".npz": true, ".pt": true, ".pb": true, ".onnx": true, ".parquet": true,
	".safetensors": true, ".ckpt": true, ".lock": true, ".woff": true, ".woff2": true,
	".ttf": true, ".mp4": true, ".webp": true,
}

// stopwords are left out of queries.
var stopwords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`a an and are as at be by can do does for from has have how i
		in is it its my of on or so that the their them then there these this to was what when
		where which who why will with would you your me we our get got post posts tweet x feed
		into onto about than very much many
		code work works happen happened`) {
		stopwords[w] = true
	}
}

// chunk is a span of lines of one file.
type chunk struct {
	Path  string   `json:"path"`
	Start int      `json:"start"`
	End   int      `json:"end"`
	Score float64  `json:"score"`
	Terms []string `json:"matched_terms"`
	Text  string   `json:"text,omitempty"`
	lines []string
	tf    map[string]int
	n     int
}

// queryTerm is a stemmed term with a weight.
type queryTerm struct {
	term   string
	weight float64
}

// stem strips a few English suffixes so that weight, weights and
// weighted match, score, scores, scored and scoring match, and reply
// and replies match.
func stem(w string) string {
	switch {
	case len(w) > 4 && strings.HasSuffix(w, "ies"):
		return w[:len(w)-3] + "y"
	case len(w) > 5 && strings.HasSuffix(w, "ing"):
		w = w[:len(w)-3]
	case len(w) > 4 && strings.HasSuffix(w, "ed"):
		w = w[:len(w)-2]
	case len(w) > 3 && strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss"):
		w = w[:len(w)-1]
	}
	if len(w) > 3 && strings.HasSuffix(w, "e") {
		w = w[:len(w)-1]
	}
	return w
}

// tokens splits text into lower-case, stemmed terms. An identifier such
// as PhoenixScorer or fav_weight gives its parts (phoenix, scorer) and,
// when it has more than one part, the whole (phoenixscorer).
func tokens(text string) []string {
	var out []string
	words := strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	})
	for _, word := range words {
		parts := splitIdent(word)
		for _, p := range parts {
			if len(p) > 1 {
				out = append(out, stem(p))
			}
		}
		if len(parts) > 1 {
			out = append(out, strings.ToLower(strings.ReplaceAll(word, "_", "")))
		}
	}
	return out
}

// splitIdent splits on underscores, lower-to-upper case changes and
// letter-digit boundaries, keeping runs of capitals (HTTPServer gives
// http, server).
func splitIdent(word string) []string {
	var parts []string
	for _, piece := range strings.Split(word, "_") {
		rs := []rune(piece)
		start := 0
		for i := 1; i < len(rs); i++ {
			prev, cur := rs[i-1], rs[i]
			split := unicode.IsLower(prev) && unicode.IsUpper(cur) ||
				unicode.IsLetter(prev) != unicode.IsLetter(cur) ||
				unicode.IsUpper(prev) && unicode.IsUpper(cur) && i+1 < len(rs) && unicode.IsLower(rs[i+1])
			if split {
				parts = append(parts, strings.ToLower(string(rs[start:i])))
				start = i
			}
		}
		if start < len(rs) {
			parts = append(parts, strings.ToLower(string(rs[start:])))
		}
	}
	return parts
}

// parseQuery turns a question into weighted terms, without stopwords and
// duplicates.
func parseQuery(q string, weight float64) []queryTerm {
	seen := map[string]bool{}
	var terms []queryTerm
	words := strings.FieldsFunc(q, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	})
	for _, w := range words {
		if stopwords[strings.ToLower(w)] {
			continue
		}
		for _, t := range tokens(w) {
			if !seen[t] && !stopwords[t] {
				seen[t] = true
				terms = append(terms, queryTerm{t, weight})
			}
		}
	}
	return terms
}

// searchResult is the outcome of one search.
type searchResult struct {
	Commit string   `json:"commit"`
	Query  []string `json:"query_terms"`
	Files  int      `json:"files_searched"`
	Chunks int      `json:"chunks_searched"`
	Hits   []*chunk `json:"results"`
}

// search ranks the chunks of the tree under root against terms and keeps
// the best k, at most perFileMax per file.
func search(root string, terms []queryTerm, k int) (*searchResult, error) {
	res := &searchResult{Query: []string{}, Hits: []*chunk{}}
	for _, t := range terms {
		res.Query = append(res.Query, t.term)
	}
	if len(terms) == 0 {
		return res, nil
	}
	want := map[string]bool{}
	for _, t := range terms {
		want[t.term] = true
	}

	var chunks []*chunk // only chunks with at least one query term
	totalLen, nChunks := 0, 0
	df := map[string]int{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && (skipDirs[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || skipExts[strings.ToLower(filepath.Ext(path))] {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > maxFileSize || info.Size() == 0 {
			return nil
		}
		lines, ok := readText(path)
		if !ok {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		res.Files++
		pathTerms := tokens(rel)
		for start := 0; start < len(lines); start += chunkStep {
			end := min(start+chunkLines, len(lines))
			c := &chunk{Path: rel, Start: start + 1, End: end, lines: lines[start:end], tf: map[string]int{}}
			count := func(t string) {
				c.n++
				if want[t] {
					c.tf[t]++
				}
			}
			for _, t := range pathTerms {
				count(t)
			}
			for _, l := range c.lines {
				for _, t := range tokens(l) {
					count(t)
				}
			}
			for t := range c.tf {
				df[t]++
			}
			totalLen += c.n
			nChunks++
			if len(c.tf) > 0 {
				chunks = append(chunks, c)
			}
			if end == len(lines) {
				break
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	res.Chunks = nChunks
	if len(chunks) == 0 {
		return res, nil
	}

	n := float64(nChunks)
	avg := float64(totalLen) / n
	var hits []*chunk
	for _, c := range chunks {
		for _, t := range terms {
			tf := float64(c.tf[t.term])
			if tf == 0 {
				continue
			}
			idf := math.Log(1 + (n-float64(df[t.term])+0.5)/(float64(df[t.term])+0.5))
			c.Score += t.weight * idf * tf * (bm25K1 + 1) / (tf + bm25K1*(1-bm25B+bm25B*float64(c.n)/avg))
			c.Terms = append(c.Terms, t.term)
		}
		if c.Score > 0 {
			hits = append(hits, c)
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		if hits[i].Path != hits[j].Path {
			return hits[i].Path < hits[j].Path
		}
		return hits[i].Start < hits[j].Start
	})
	perFile := map[string]int{}
	for _, c := range hits {
		if len(res.Hits) == k {
			break
		}
		if perFile[c.Path] == perFileMax || overlaps(res.Hits, c) {
			continue
		}
		perFile[c.Path]++
		c.Score = math.Round(c.Score*1000) / 1000
		res.Hits = append(res.Hits, c)
	}
	return res, nil
}

// overlaps reports whether c shares lines with a chunk already kept.
func overlaps(kept []*chunk, c *chunk) bool {
	for _, o := range kept {
		if o.Path == c.Path && c.Start <= o.End && o.Start <= c.End {
			return true
		}
	}
	return false
}

// readText reads a file as lines, or reports false for a binary file.
func readText(path string) ([]string, bool) {
	b, err := os.ReadFile(path)
	if err != nil || bytes.IndexByte(b[:min(len(b), 8000)], 0) >= 0 {
		return nil, false
	}
	var lines []string
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64<<10), maxFileSize)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	return lines, sc.Err() == nil
}

// numbered returns the chunk's lines prefixed with their line numbers.
func (c *chunk) numbered() string {
	var b strings.Builder
	for i, l := range c.lines {
		fmt.Fprintf(&b, "%d| %s\n", c.Start+i, l)
	}
	return b.String()
}

// searchPinned searches the pinned clone.
func searchPinned(terms []queryTerm, k int) (*searchResult, error) {
	st, clone, err := loadState()
	if err != nil {
		return nil, err
	}
	res, err := search(clone, terms, k)
	if err != nil {
		return nil, err
	}
	res.Commit = st.Commit
	return res, nil
}

func cmdSearch(args []string, out *output) error {
	fs, format := newFlags("search")
	k := fs.Int("k", 10, "number of results")
	text := fs.Bool("text", false, "include each result's code")
	pos, err := parse(fs, format, args)
	if err != nil {
		return err
	}
	q := joinArgs(pos)
	if q == "" {
		return usageErr("search needs terms, for example: xalgo search \"action weights score\"")
	}
	if *k < 1 {
		return usageErr("-k must be at least 1")
	}
	res, err := searchPinned(parseQuery(q, 1), *k)
	if err != nil {
		return err
	}
	if *text {
		for _, c := range res.Hits {
			c.Text = c.numbered()
		}
	}
	out.emit(res, func(w io.Writer) {
		fmt.Fprintf(w, "terms: %s (%d files, %d chunks at %s)\n", strings.Join(res.Query, " "), res.Files, res.Chunks, short(res.Commit))
		if len(res.Hits) == 0 {
			fmt.Fprintln(w, "no code matches these terms")
		}
		for _, c := range res.Hits {
			fmt.Fprintf(w, "%7.3f  %s:%d-%d  [%s]\n", c.Score, c.Path, c.Start, c.End, strings.Join(c.Terms, " "))
			if *text {
				fmt.Fprintln(w, c.Text)
			}
		}
	})
	return nil
}

func short(commit string) string {
	if len(commit) > 12 {
		return commit[:12]
	}
	return commit
}

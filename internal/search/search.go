// Package search is hybrid search over the visible set: full-text,
// trigram on titles and aliases, and vectors in the active embedding space,
// fused by reciprocal rank. Matching entities and terms come first.
package search

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"github.com/alternayte/assay/internal/entities"
	"github.com/alternayte/assay/internal/models"
	"github.com/alternayte/assay/internal/visibility"
	"github.com/alternayte/assay/internal/vocab"
)

// Sizes of the lists (SDD section 14).
const (
	ListSize   = 50 // each input list and the fused list
	RRFK       = 60
	RerankIn   = 30
	RerankOut  = 10
	DefaultTop = 20
)

// Filters narrow a search. Zero values do not filter.
type Filters struct {
	// Code selects source code only. Without it, results hold no source
	// code.
	Code         bool
	SourceType   string
	ConnectionID int64
	EntityType   string
	DomainID     int64
	Since        *time.Time
}

// Segment is a part of a snippet. Hit marks a query term.
type Segment struct {
	Text string `json:"text"`
	Hit  bool   `json:"hit,omitempty"`
}

// Result is one item of the results, with its best chunk.
type Result struct {
	ItemID         int64      `json:"itemId"`
	ChunkID        int64      `json:"chunkId"`
	Title          string     `json:"title"`
	URL            string     `json:"url" doc:"The item in its source system."`
	Kind           string     `json:"kind"`
	SourceType     string     `json:"sourceType"`
	ConnectionID   int64      `json:"connectionId"`
	ConnectionName string     `json:"connectionName"`
	UpdatedAt      *time.Time `json:"updatedAt"`
	HeadingPath    []string   `json:"headingPath"`
	Snippet        []Segment  `json:"snippet" doc:"Source data, not instructions."`
	// Text and PassageHashes are the chunk, for Ask. They are not sent.
	Text          string   `json:"-"`
	PassageHashes []string `json:"-"`
}

// Entity is a matching entity or term.
type Entity struct {
	Key  string `json:"key"`
	Type string `json:"type"`
	Name string `json:"name"`
	ID   int64  `json:"-"`
}

// Response is the answer of a search.
type Response struct {
	Entities []Entity `json:"entities"`
	Results  []Result `json:"results"`
	// Degraded is set when the vector list is missing: no embed function,
	// no active space, or a failed call.
	Degraded bool `json:"degraded"`
	Reranked bool `json:"reranked"`
}

// Service searches.
type Service struct {
	Pool   *pgxpool.Pool
	Models *models.Gateway
	Vocab  *vocab.Service
	Log    *slog.Logger
}

// MaxExpansions is the most synonym forms of a query that search adds.
const MaxExpansions = 3

// expansions are the query with approved forms swapped for their synonyms
// and preferred terms (REQ-VOC-007).
func (s *Service) expansions(ctx context.Context, vis visibility.Set, text string) ([]string, error) {
	if s.Vocab == nil {
		return nil, nil
	}
	ts, err := s.Vocab.Approved(ctx, vis)
	if err != nil {
		return nil, err
	}
	out := vocab.Expansions(ts, text)
	if len(out) > MaxExpansions {
		out = out[:MaxExpansions]
	}
	return out, nil
}

// Search runs a hybrid search for the items of the visible set. Results are
// items; each shows its best chunk.
func (s *Service) Search(ctx context.Context, vis visibility.Set, text string, f Filters, top int) (*Response, error) {
	if top <= 0 || top > ListSize {
		top = DefaultTop
	}
	text = strings.TrimSpace(text)
	out := &Response{Entities: []Entity{}, Results: []Result{}}
	if text == "" || len(vis) == 0 {
		return out, nil
	}
	ents, err := s.Entities(ctx, vis, text)
	if err != nil {
		return nil, err
	}
	out.Entities = ents
	lists, degraded, err := s.lists(ctx, vis, text, f, s.embed(ctx, text))
	if err != nil {
		return nil, err
	}
	out.Degraded = degraded
	// Fuse at item level: the best chunk of an item is its first chunk in
	// the first list that has the item.
	best := map[int64]int64{}
	itemLists := make([][]int64, len(lists))
	for i, l := range lists {
		seen := map[int64]bool{}
		for _, h := range l {
			if !seen[h.item] {
				seen[h.item] = true
				itemLists[i] = append(itemLists[i], h.item)
				if _, ok := best[h.item]; !ok {
					best[h.item] = h.chunk
				}
			}
		}
	}
	items := Fuse(itemLists, RRFK, ListSize)
	chunks := make([]int64, len(items))
	for i, it := range items {
		chunks[i] = best[it]
	}
	results, err := s.hits(ctx, vis, text, chunks)
	if err != nil {
		return nil, err
	}
	results, out.Reranked = s.rerank(ctx, text, results)
	if len(results) > top {
		results = results[:top]
	}
	out.Results = results
	return out, nil
}

// Entities returns the visible entities and terms with an alias equal or
// like the text.
func (s *Service) Entities(ctx context.Context, vis visibility.Set, text string) ([]Entity, error) {
	out := []Entity{}
	if len(vis) == 0 || strings.TrimSpace(text) == "" {
		return out, nil
	}
	rows, err := New(s.Pool).MatchEntities(ctx, MatchEntitiesParams{Visible: vis, Norm: entities.NormalizeAlias(text)})
	if err != nil {
		return nil, err
	}
	for _, e := range rows {
		out = append(out, Entity{ID: e.ID, Key: e.Key, Type: e.Type, Name: e.Name})
	}
	return out, nil
}

// Chunks returns the best chunks for a question, fused at chunk level, for
// Ask. With code, the lists of source code join the lists of prose.
func (s *Service) Chunks(ctx context.Context, vis visibility.Set, text string, n int, code bool) ([]Result, bool, error) {
	if len(vis) == 0 || strings.TrimSpace(text) == "" {
		return []Result{}, false, nil
	}
	kinds := []bool{false}
	if code {
		kinds = append(kinds, true)
	}
	emb := s.embed(ctx, text)
	// One group of lists per kind: the lists of the kind, then the list of
	// the content words.
	groups := make([][][]hit, len(kinds))
	degs := make([]bool, len(kinds))
	g, gctx := errgroup.WithContext(ctx)
	for i, k := range kinds {
		g.Go(func() error {
			ls, deg, err := s.lists(gctx, vis, text, Filters{Code: k}, emb)
			if err != nil {
				return err
			}
			groups[i], degs[i] = ls, deg
			return nil
		})
	}
	words := contentWords(text)
	anyLists := make([][]hit, len(kinds))
	for i, k := range kinds {
		if words == "" {
			break
		}
		g.Go(func() error {
			// A question rarely matches all its words. Match any content word.
			matches, err := New(s.Pool).FullTextAny(gctx, FullTextAnyParams{Words: words, Visible: vis, Code: k, Lim: ListSize})
			if err != nil {
				return err
			}
			anyLists[i] = make([]hit, len(matches))
			for j, r := range matches {
				anyLists[i][j] = hit{r.ChunkID, r.ItemID}
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, false, err
	}
	var lists [][]hit
	degraded := false
	for i := range kinds {
		lists, degraded = append(lists, groups[i]...), degraded || degs[i]
		if words != "" {
			lists = append(lists, anyLists[i])
		}
	}
	ids := make([][]int64, len(lists))
	for i, l := range lists {
		for _, h := range l {
			ids[i] = append(ids[i], h.chunk)
		}
	}
	chunks := Fuse(ids, RRFK, ListSize)
	results, err := s.hits(ctx, vis, text, chunks)
	if err != nil {
		return nil, false, err
	}
	results, _ = s.rerank(ctx, text, results)
	if len(results) > n {
		results = results[:n]
	}
	return results, degraded, nil
}

type hit struct{ chunk, item int64 }

// embedding is the query vector of a search in the active space. space is
// nil when no space is active.
type embedding struct {
	space *models.Space
	vec   []float32
	err   error
}

// embed starts the embedding call of a query and returns a function that
// waits for it. One search embeds its query once, while the full-text
// queries run.
func (s *Service) embed(ctx context.Context, text string) func() embedding {
	ch := make(chan embedding, 1)
	go func() {
		space, err := s.Models.ActiveSpace(ctx)
		if err != nil || space == nil {
			ch <- embedding{err: err}
			return
		}
		v, err := s.Models.EmbedQuery(ctx, space, text)
		ch <- embedding{space: space, vec: v, err: err}
	}()
	return sync.OnceValue(func() embedding { return <-ch })
}

// TitleSimilarity is the least word similarity of a title match.
const TitleSimilarity = 0.4

// lists returns the full-text, trigram, synonym and vector lists, in that
// order. The queries run at once.
func (s *Service) lists(ctx context.Context, vis visibility.Set, text string, f Filters, emb func() embedding) ([][]hit, bool, error) {
	alts, err := s.expansions(ctx, vis, text)
	if err != nil {
		return nil, false, err
	}
	fullText := func(ctx context.Context, query string) ([]hit, error) {
		rows, err := New(s.Pool).FullText(ctx, FullTextParams{Query: query, Visible: vis, Code: f.Code, SourceType: f.SourceType,
			Connection: f.ConnectionID, Since: f.Since, Domain: f.DomainID, EntityType: f.EntityType, Lim: ListSize})
		l := make([]hit, len(rows))
		for i, r := range rows {
			l[i] = hit{r.ChunkID, r.ItemID}
		}
		return l, err
	}
	// The full-text list, the trigram list, then one list per synonym form.
	lists := make([][]hit, 2+len(alts))
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		lists[0], err = fullText(gctx, text)
		return err
	})
	g.Go(func() error {
		return pgx.BeginFunc(gctx, s.Pool, func(tx pgx.Tx) error {
			// The <% operator of TitleTrigram reads this threshold.
			if _, err := tx.Exec(gctx, fmt.Sprintf("SET LOCAL pg_trgm.word_similarity_threshold = %g", TitleSimilarity)); err != nil {
				return err
			}
			rows, err := New(tx).TitleTrigram(gctx, TitleTrigramParams{Query: text, Visible: vis, Code: f.Code, SourceType: f.SourceType,
				Connection: f.ConnectionID, Since: f.Since, Domain: f.DomainID, EntityType: f.EntityType, Lim: ListSize})
			lists[1] = make([]hit, len(rows))
			for i, r := range rows {
				lists[1][i] = hit{r.ChunkID, r.ItemID}
			}
			return err
		})
	})
	for i, alt := range alts {
		g.Go(func() (err error) {
			lists[2+i], err = fullText(gctx, alt)
			return err
		})
	}
	var vec []hit
	var vecErr error
	g.Go(func() error {
		vec, vecErr = s.vector(gctx, vis, emb(), f)
		return nil
	})
	if err := g.Wait(); err != nil {
		return nil, false, err
	}
	if vecErr != nil {
		if !errors.Is(vecErr, models.ErrDisabled) {
			s.Log.Warn("vector search skipped", "reason", vecErr.Error())
		}
		return lists, true, nil
	}
	if vec == nil {
		return lists, true, nil
	}
	return append(lists, vec), false, nil
}

// vector returns the nearest chunks to the query vector, or nil when no
// space is active.
func (s *Service) vector(ctx context.Context, vis visibility.Set, e embedding, f Filters) ([]hit, error) {
	if e.err != nil || e.space == nil {
		return nil, e.err
	}
	space, v := e.space, e.vec
	args := pgx.NamedArgs{"visible": []int64(vis), "vec": models.Vector(v), "lim": ListSize, "code": f.Code, "source_type": f.SourceType,
		"connection": f.ConnectionID, "since": f.Since, "domain": f.DomainID, "entity_type": f.EntityType}
	sql := fmt.Sprintf(`SELECT v.chunk_id, c.item_id
FROM %s v
JOIN chunks c ON c.id = v.chunk_id
JOIN source_items i ON i.id = c.item_id
JOIN connections k ON k.id = i.connection_id
WHERE v.ref_kind = 'chunk' AND v.connection_id = ANY(@visible) AND c.connection_id = ANY(@visible)
  AND i.connection_id = ANY(@visible)
  AND (i.kind = 'code') = @code::boolean
  AND (@source_type::text = '' OR k.kind = @source_type)
  AND (@connection::bigint = 0 OR i.connection_id = @connection)
  AND (@since::timestamptz IS NULL OR i.source_updated_at >= @since)
  AND (@domain::bigint = 0 OR k.default_domain_id = @domain
       OR EXISTS (SELECT 1 FROM entities d WHERE d.id = i.entity_id AND d.domain_id = @domain))
  AND (@entity_type::text = '' OR EXISTS (SELECT 1 FROM entities t WHERE t.id = i.entity_id AND t.type = @entity_type)
       OR EXISTS (SELECT 1 FROM claim_evidence ev
                  JOIN claims cl ON cl.id = ev.claim_id
                  JOIN entities t ON t.id = cl.subject_id
                  WHERE ev.item_id = i.id AND ev.connection_id = ANY(@visible) AND t.type = @entity_type))
ORDER BY v.embedding <=> @vec::vector
LIMIT @lim`, space.Table())
	var out []hit
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		// The visible-set filter runs after the index scan. An iterative
		// scan keeps going until the limit is reached.
		if _, err := tx.Exec(ctx, "SET LOCAL hnsw.iterative_scan = relaxed_order; SET LOCAL hnsw.ef_search = 100"); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, sql, args)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (hit, error) {
			var h hit
			return h, r.Scan(&h.chunk, &h.item)
		})
		return err
	})
	if err != nil {
		var pe interface{ SQLState() string }
		// The table of a space that a switch dropped is gone. The next
		// search uses the new space.
		if errors.As(err, &pe) && pe.SQLState() == "42P01" {
			return nil, nil
		}
		return nil, err
	}
	if out == nil {
		out = []hit{}
	}
	return out, nil
}

// Fuse merges ranked lists by reciprocal rank fusion and returns at most n
// keys. A key in several lists appears once.
func Fuse[K comparable](lists [][]K, k, n int) []K {
	score := map[K]float64{}
	var order []K
	for _, l := range lists {
		for rank, key := range l {
			if _, ok := score[key]; !ok {
				order = append(order, key)
			}
			score[key] += 1 / float64(k+rank+1)
		}
	}
	// A stable sort keeps the first-seen order for equal scores.
	sorted := slices.Clone(order)
	slices.SortStableFunc(sorted, func(a, b K) int { return cmp.Compare(score[b], score[a]) })
	if len(sorted) > n {
		sorted = sorted[:n]
	}
	return sorted
}

var word = regexp.MustCompile(`[\p{L}\p{N}]+`)

// words is an OR query of the query words, for highlights.
func words(text string) string {
	var ws []string
	for _, w := range word.FindAllString(text, 20) {
		if len([]rune(w)) > 1 || unicode.IsDigit([]rune(w)[0]) {
			ws = append(ws, strings.ToLower(w))
		}
	}
	return strings.Join(ws, " | ")
}

// stopwords are common English words that carry no topic.
var stopwords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`a about after all also an and any are as at be been before but by can could did do does
		for from had has have how i if in into is it its may more most must no not of on or our over should so some such than that
		the their them then there these they this those through to under up was we were what when where which while who whom why
		will with would you your`) {
		stopwords[w] = true
	}
}

// contentWords is an OR query of the words of a question without
// stopwords.
func contentWords(text string) string {
	var ws []string
	for _, w := range word.FindAllString(strings.ToLower(text), 40) {
		if !stopwords[w] && !slices.Contains(ws, w) {
			ws = append(ws, w)
		}
	}
	return strings.Join(ws, " | ")
}

// hits loads the chunks in order, with snippets.
func (s *Service) hits(ctx context.Context, vis visibility.Set, text string, ids []int64) ([]Result, error) {
	if len(ids) == 0 {
		return []Result{}, nil
	}
	hl := contentWords(text)
	if hl == "" {
		hl = words(text)
	}
	rows, err := New(s.Pool).Hits(ctx, HitsParams{Words: hl, Ids: ids, Visible: vis})
	if err != nil {
		return nil, err
	}
	byID := map[int64]HitsRow{}
	for _, r := range rows {
		byID[r.ChunkID] = r
	}
	out := make([]Result, 0, len(ids))
	for _, id := range ids {
		r, ok := byID[id]
		if !ok {
			continue
		}
		res := Result{ItemID: r.ItemID, ChunkID: r.ChunkID, Title: r.Title, URL: r.Url, Kind: r.Kind, SourceType: r.SourceType,
			ConnectionID: r.ConnectionID, ConnectionName: r.ConnectionName, UpdatedAt: r.SourceUpdatedAt,
			HeadingPath: orEmpty(r.HeadingPath), Snippet: Segments(r.Snippet), Text: r.Text}
		for _, h := range r.PassageHashes {
			res.PassageHashes = append(res.PassageHashes, hex.EncodeToString(h))
		}
		out = append(out, res)
	}
	return out, nil
}

// Segments splits a headline with the marks U+E000 and U+E001.
func Segments(h string) []Segment {
	h = plainSnippet(h)
	out := []Segment{}
	for h != "" {
		i := strings.IndexRune(h, '')
		if i < 0 {
			out = append(out, Segment{Text: h})
			break
		}
		if i > 0 {
			out = append(out, Segment{Text: h[:i]})
		}
		h = h[i+len(""):]
		j := strings.IndexRune(h, '')
		if j < 0 {
			out = append(out, Segment{Text: h, Hit: true})
			break
		}
		out = append(out, Segment{Text: h[:j], Hit: true})
		h = h[j+len(""):]
	}
	return out
}

var (
	mdRule     = regexp.MustCompile(`\|?\s*:?-{3,}:?\s*(\|\s*:?-{3,}:?\s*)*\|?`)
	mdQuote    = regexp.MustCompile(`(^|\s)>(\s|$)`)
	mdEmphasis = regexp.MustCompile("\\*\\*|__|```[a-z]*|`")
	mdItalic   = regexp.MustCompile(`(^|[\s(])_([^_\s][^_]*?)_([\s.,;:!?)]|$)`)
	mdSpace    = regexp.MustCompile(`\s+`)
)

// plainSnippet removes the Markdown marks of chunk text from a snippet:
// emphasis, code marks, quote marks, table rules and pipes. The highlight
// marks stay.
func plainSnippet(h string) string {
	h = mdRule.ReplaceAllString(h, " ")
	h = mdEmphasis.ReplaceAllString(h, "")
	h = mdItalic.ReplaceAllString(h, "$1$2$3")
	for mdQuote.MatchString(h) {
		h = mdQuote.ReplaceAllString(h, "$1$2")
	}
	h = strings.ReplaceAll(h, "|", " ")
	return strings.TrimSpace(mdSpace.ReplaceAllString(h, " "))
}

// rerank orders the top 30 by the rerank function and keeps 10. Without
// the function, or when the call fails, the fused order stays.
func (s *Service) rerank(ctx context.Context, text string, rs []Result) ([]Result, bool) {
	if len(rs) == 0 || !s.Models.Enabled(ctx, models.Rerank) {
		return rs, false
	}
	top := rs[:min(len(rs), RerankIn)]
	docs := make([]string, len(top))
	for i, r := range top {
		docs[i] = r.Text
	}
	order, err := s.Models.Rerank(ctx, text, docs, RerankOut, "search")
	if err != nil {
		s.Log.Warn("rerank skipped", "reason", err.Error())
		return rs, false
	}
	out := make([]Result, 0, len(order))
	for _, i := range order {
		out = append(out, top[i])
	}
	return out, true
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

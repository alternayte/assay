package content

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SplitSource splits the Markdown body of a source code item into its
// passages. The code package sets it, so that reindex splits code as sync
// does.
var SplitSource func(file, body string) []Passage

// SplitFile splits the body of a knowledge file that sync splits by lines,
// such as a spec file, and returns nil for another file. The tree package
// sets it.
var SplitFile func(file, body string) []Passage

// Reindexed counts the result of a reindex.
type Reindexed struct {
	Items, Passages, Chunks int
}

// Reindex splits the current version of every item again and replaces its
// passages, chunks and full-text vectors, one transaction per item. A chunk
// whose text is unchanged keeps its embedding vectors; the embed job builds
// the vectors of the new chunks. Evidence whose passage is gone becomes stale. It is the
// operator command assay reindex, for a change of the splitter or the
// chunker, or for a damaged index.
func Reindex(ctx context.Context, pool *pgxpool.Pool) (Reindexed, error) {
	var out Reindexed
	var after int64
	for {
		items, err := New(pool).ReindexItems(ctx, ReindexItemsParams{After: after, Lim: 100})
		if err != nil {
			return out, err
		}
		for _, it := range items {
			err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				ps, chunks, err := writeIndex(ctx, New(tx), it.ID, it.VersionID, it.ConnectionID, it.Title, it.Body,
					filePassages(it.Kind, it.ExternalID, it.Body))
				out.Passages += len(ps)
				out.Chunks += chunks
				return err
			})
			if err != nil {
				return out, err
			}
			out.Items++
			after = it.ID
		}
		if len(items) < 100 {
			return out, nil
		}
	}
}

// SplitStored returns the passages of a stored body of an item, as sync
// splits it: source code and line-split knowledge files by their lines,
// and other items as Markdown.
func SplitStored(kind, externalID, body string) []Passage {
	if ps := filePassages(kind, externalID, body); ps != nil {
		return ps
	}
	return Split(body)
}

// filePassages splits the body of a source code item or of a line-split
// knowledge file, and returns nil for another item.
func filePassages(kind, externalID, body string) []Passage {
	var ps []Passage
	_, file, _ := strings.Cut(externalID, ":")
	// The last change section follows the file. Sync splits the file alone
	// and adds the section as Markdown.
	head, last := CutLastChange(body)
	switch {
	case kind == "code" && SplitSource != nil:
		ps = SplitSource(file, head)
	case kind == "file" && SplitFile != nil:
		ps = SplitFile(file, head)
	}
	if ps != nil && last != "" {
		ps = appendLastChange(ps, last)
	}
	return ps
}

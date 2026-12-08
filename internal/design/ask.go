package design

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/alternayte/assay/internal/ask"
	"github.com/alternayte/assay/internal/visibility"
)

// citeMarkers are the markers of a section, such as [S1] or [S1, C2].
var citeMarkers = regexp.MustCompile(`\s*\[[SC]\d+(?:\s*[,;]\s*[SC]\d+)*\]`)

// AskContext returns the design page of a deep Ask context: the page of
// the first of entityIDs that has one for the reader, else the page of the
// repository of the code item. It returns nil when there is none.
func (s *Service) AskContext(ctx context.Context, vis visibility.Set, entityIDs []int64, codeItemID int64) (*ask.DesignContext, error) {
	q := New(s.Pool)
	var keys []string
	if len(entityIDs) > 0 {
		rows, err := q.EntityKeysOf(ctx, entityIDs)
		if err != nil {
			return nil, err
		}
		for _, id := range entityIDs {
			for _, r := range rows {
				if r.ID == id {
					keys = append(keys, r.Key)
				}
			}
		}
	}
	if codeItemID != 0 {
		key, err := q.CodeItemRepository(ctx, CodeItemRepositoryParams{ItemID: codeItemID, Visible: vis})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if key != "" {
			keys = append(keys, key)
		}
	}
	for _, key := range keys {
		p, err := s.Get(ctx, vis, key)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if d := askContext(p); d != nil {
			return d, nil
		}
	}
	return nil, nil
}

// askContext is the text and the cited passages of the sections of a page
// that have text. The text has no markers and at most ask.MaxDesignChars.
func askContext(p *DesignPage) *ask.DesignContext {
	d := &ask.DesignContext{Name: p.Name, Connections: p.connections}
	var b strings.Builder
	seen := map[string]bool{}
	for _, sec := range p.Sections {
		text := strings.TrimSpace(citeMarkers.ReplaceAllString(sec.Markdown, ""))
		if sec.State == StateMissing || text == "" {
			continue
		}
		part := "## " + sec.Title + "\n" + text + "\n\n"
		if b.Len()+len(part) > ask.MaxDesignChars {
			break
		}
		b.WriteString(part)
		for _, c := range sec.Cites {
			key := c.Hash
			if c.Kind != "passage" || c.Stale || c.ItemID == 0 || c.Hash == "" || seen[key] {
				continue
			}
			seen[key] = true
			d.Passages = append(d.Passages, ask.DesignPassage{ItemID: c.ItemID, Hash: c.Hash})
		}
	}
	if b.Len() == 0 {
		return nil
	}
	d.Text = strings.TrimSpace(b.String())
	return d
}

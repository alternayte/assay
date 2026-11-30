package agents

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/alternayte/assay/internal/ask"
	"github.com/alternayte/assay/internal/entities"
	"github.com/alternayte/assay/internal/search"
	"github.com/alternayte/assay/internal/visibility"
)

// The Factoree context source contract (issue #22): factoree_discover lists
// items with a ref and a version, and factoree_fetch returns the text of one
// item. Factoree freezes each text with its SHA-256, so the same version of an
// item always gives the same bytes, and the version is that SHA-256.

// DiscoverInput is the input of factoree_discover.
type DiscoverInput struct {
	Goal       string   `json:"goal,omitempty" jsonschema:"The work item text."`
	Topics     []string `json:"topics,omitempty" jsonschema:"The keywords of the work item."`
	Repository string   `json:"repository,omitempty" jsonschema:"The repository slug, such as org/repo. Its items come first."`
}

// ContextItem is one item of factoree_discover.
type ContextItem struct {
	Ref           string `json:"ref" jsonschema:"Give it to factoree_fetch."`
	SourceVersion string `json:"sourceVersion" jsonschema:"The SHA-256 of the factoree_fetch text."`
	Title         string `json:"title"`
	Reason        string `json:"reason"`
	SizeBytes     int    `json:"sizeBytes" jsonschema:"The length of the factoree_fetch text in bytes."`
}

// DiscoverOutput is the output of factoree_discover.
type DiscoverOutput struct {
	Notice string        `json:"notice"`
	Items  []ContextItem `json:"items"`
}

func (s *Service) discover(ctx context.Context, vis visibility.Set, in DiscoverInput) (DiscoverOutput, error) {
	out := DiscoverOutput{Notice: Notice, Items: []ContextItem{}}
	q := strings.Join(strings.Fields(in.Goal+" "+strings.Join(in.Topics, " ")), " ")
	if q == "" {
		return out, &userError{"Give a goal or topics."}
	}
	chunks, _, err := s.Ask.Search.Chunks(ctx, vis, q, search.ListSize, ask.HowQuestion(q))
	if err != nil {
		return out, err
	}
	// The best chunk of each item, in rank order.
	var ids []int64
	best := map[int64]search.Result{}
	for _, c := range chunks {
		if _, ok := best[c.ItemID]; !ok {
			best[c.ItemID] = c
			ids = append(ids, c.ItemID)
		}
	}
	rows, err := New(s.Pool).ContextItems(ctx, ContextItemsParams{Ids: ids, Visible: vis})
	if err != nil {
		return out, err
	}
	byID := make(map[int64]ContextItemsRow, len(rows))
	for _, r := range rows {
		byID[r.ID] = r
	}
	repo := strings.TrimSpace(in.Repository)
	var linked, other []ContextItem
	for _, id := range ids {
		r, ok := byID[id]
		if !ok {
			continue
		}
		if r.EntityType == "decision" {
			d, err := s.Entities.Get(ctx, vis, r.EntityKey)
			if err != nil && !errors.Is(err, entities.ErrNotFound) {
				return out, err
			}
			if d != nil {
				if st := strings.ToLower(strings.TrimSpace(decisionStatus(d))); st == "superseded" || st == "rejected" {
					continue
				}
			}
		}
		text := contextText(r.Title, r.Url, r.Body)
		sum := sha256.Sum256([]byte(text))
		reason := "It matches the search"
		if hp := best[id].HeadingPath; len(hp) > 0 {
			reason += " in the section " + strings.Join(hp, " > ")
		}
		isLinked := repo != "" && strings.EqualFold(r.Part, repo)
		if isLinked {
			reason += ", and it is in the repository " + repo
		}
		it := ContextItem{Ref: "item:" + strconv.FormatInt(id, 10), SourceVersion: hex.EncodeToString(sum[:]), Title: r.Title,
			Reason: reason + ".", SizeBytes: len(text)}
		if isLinked {
			linked = append(linked, it)
		} else {
			other = append(other, it)
		}
	}
	out.Items = append(append(out.Items, linked...), other...)
	return out, nil
}

// FetchInput is the input of factoree_fetch.
type FetchInput struct {
	Ref string `json:"ref" jsonschema:"The ref of an item from factoree_discover, such as item:1234."`
}

func (s *Service) fetch(ctx context.Context, vis visibility.Set, in FetchInput) (string, error) {
	raw, ok := strings.CutPrefix(strings.TrimSpace(in.Ref), "item:")
	id, err := strconv.ParseInt(raw, 10, 64)
	if !ok || err != nil || id <= 0 {
		return "", &userError{"Give a ref such as item:1234."}
	}
	rows, err := New(s.Pool).ContextItems(ctx, ContextItemsParams{Ids: []int64{id}, Visible: vis})
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(rows, func(r ContextItemsRow) bool { return r.ID == id })
	if i < 0 {
		return "", errNotFound
	}
	return contextText(rows[i].Title, rows[i].Url, rows[i].Body), nil
}

// contextText is the full text of an item for Factoree: the title, the
// source URL and the stored Markdown body of the current version. It holds
// nothing else, so the same version gives the same bytes.
func contextText(title, url, body string) string {
	var b strings.Builder
	b.WriteString("# " + strings.TrimSpace(title) + "\n\n")
	if url = strings.TrimSpace(url); url != "" {
		b.WriteString("Source: " + url + "\n\n")
	}
	b.WriteString(strings.TrimSpace(body) + "\n")
	return b.String()
}

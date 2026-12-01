package agents

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/alternayte/assay/internal/review"
	"github.com/alternayte/assay/internal/visibility"
)

// changesDays is how far back get_changes reads, as /api/v1/updates.
const changesDays = 90

// changesFetch is the number of changes that one get_changes call reads
// before the output limit cuts it.
const changesFetch = 100

// ChangesInput is the input of get_changes.
type ChangesInput struct {
	Since        string `json:"since" jsonschema:"An RFC 3339 time, at most 90 days back. Returns the changes after it. Set it to next of the last output."`
	After        string `json:"after,omitempty" jsonschema:"Set it to after of the last output, together with since set to next. Then a change at the time next that the last output left out is not missed."`
	EntityKey    string `json:"entity_key,omitempty" jsonschema:"Only the changes of this entity."`
	ConnectionID int64  `json:"connection_id,omitempty" jsonschema:"Only the changes of this connection."`
}

// ChangedCard is a decided card.
type ChangedCard struct {
	ID       int64  `json:"id"`
	Kind     string `json:"kind"`
	Status   string `json:"status" jsonschema:"accepted, rejected, needs_evidence or closed."`
	Reason   string `json:"reason,omitempty"`
	Subjects []Ref  `json:"subjects"`
}

// ChangedItem is a new or changed item with the entities that it is about
// and the conflicting claims with current evidence on it.
type ChangedItem struct {
	ItemID     int64   `json:"itemId" jsonschema:"Give it to get_item."`
	Title      string  `json:"title"`
	URL        string  `json:"url"`
	Connection string  `json:"connection"`
	Changed    bool    `json:"changed" jsonschema:"False for an item with its first version."`
	Entities   []Ref   `json:"entities"`
	Conflicts  []Claim `json:"conflicts" jsonschema:"Conflicting claims with current evidence on the item."`
}

// Change is one change. Kind tells which of item, term and card is set.
type Change struct {
	Kind string       `json:"kind" jsonschema:"item, term or card."`
	At   time.Time    `json:"at"`
	Item *ChangedItem `json:"item,omitempty"`
	Term *Ref         `json:"term,omitempty" jsonschema:"A new term. Give its key to get_terms."`
	Card *ChangedCard `json:"card,omitempty"`
}

// ChangesOutput is the output of get_changes.
type ChangesOutput struct {
	Notice    string     `json:"notice"`
	Changes   []Change   `json:"changes" jsonschema:"In time order, the oldest first."`
	Truncated bool       `json:"truncated" jsonschema:"True when more changes follow. Call again with since set to next and after set to after."`
	Next      *time.Time `json:"next,omitempty" jsonschema:"The time of the last change. Give it as since in the next call."`
	After     string     `json:"after,omitempty" jsonschema:"The position of the last change at the time next. Give it as after in the next call."`
}

func (s *Service) getChanges(ctx context.Context, vis visibility.Set, in ChangesInput) (ChangesOutput, error) {
	out := ChangesOutput{Notice: Notice, Changes: []Change{}}
	since, err := parseTime("since", in.Since)
	if err != nil {
		return out, err
	}
	if since.Before(s.now().AddDate(0, 0, -changesDays)) {
		return out, &userError{"Give since at most 90 days back."}
	}
	f := review.ChangeFilter{After: review.Cursor{At: since}}
	if a := strings.TrimSpace(in.After); a != "" {
		if f.After.Kind, f.After.ID, err = review.ParseAfter(a); err != nil {
			return out, &userError{"Give after as it was in the last output, such as item:42."}
		}
	}
	key := strings.TrimSpace(in.EntityKey)
	if key != "" && in.ConnectionID != 0 {
		return out, &userError{"Give entity_key or connection_id, not both."}
	}
	if in.ConnectionID != 0 {
		if !slices.Contains(vis, in.ConnectionID) {
			return out, errNotFound
		}
		f.ConnectionID = in.ConnectionID
	}
	if key != "" {
		e, err := review.New(s.Pool).VisibleEntity(ctx, review.VisibleEntityParams{Key: key, Visible: vis})
		if errors.Is(err, pgx.ErrNoRows) {
			return out, errNotFound
		}
		if err != nil {
			return out, err
		}
		f.EntityID, f.EntityKey = e.ID, e.Key
	}
	cs, more, err := s.Review.Changes(ctx, vis, f, changesFetch)
	if err != nil {
		return out, err
	}
	for _, c := range cs {
		x := Change{Kind: c.Kind, At: c.At.UTC()}
		switch c.Kind {
		case review.ChangeItem:
			x.Item = &ChangedItem{ItemID: c.ID, Title: c.Title, URL: c.URL, Connection: c.Connection, Changed: c.Changed,
				Entities: refs(c.Entities), Conflicts: toClaims(c.Conflicts)}
		case review.ChangeTerm:
			x.Term = &Ref{Key: c.Term.Key, Name: c.Term.Name, Type: c.Term.Type}
		case review.ChangeCard:
			x.Card = &ChangedCard{ID: c.ID, Kind: c.CardKind, Status: c.Status, Reason: c.Reason, Subjects: refs(c.Entities)}
		}
		out.Changes = append(out.Changes, x)
	}
	// Whole changes leave from the end. When one change alone does not fit,
	// its conflicts leave, then its entities.
	cut := fit(&out, 0, func() bool {
		if len(out.Changes) > 1 {
			out.Changes = out.Changes[:len(out.Changes)-1]
			return true
		}
		if len(out.Changes) == 0 || out.Changes[0].Item == nil {
			return false
		}
		it := out.Changes[0].Item
		switch {
		case len(it.Conflicts) > 0:
			it.Conflicts = it.Conflicts[:len(it.Conflicts)-1]
		case len(it.Entities) > 0:
			it.Entities = it.Entities[:len(it.Entities)-1]
		default:
			return false
		}
		return true
	})
	out.Truncated = more || cut
	if n := len(out.Changes); n > 0 {
		next := cs[n-1].At.UTC()
		out.Next, out.After = &next, cs[n-1].After()
	}
	return out, nil
}

func refs(es []review.ChangedEntity) []Ref {
	out := make([]Ref, len(es))
	for i, e := range es {
		out[i] = Ref{Key: e.Key, Name: e.Name, Type: e.Type}
	}
	return out
}

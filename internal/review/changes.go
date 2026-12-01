package review

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/alternayte/assay/internal/claims"
	"github.com/alternayte/assay/internal/visibility"
)

// Change kinds, in the order of changes with the same time.
const (
	ChangeCard = "card"
	ChangeItem = "item"
	ChangeTerm = "term"
)

var changeRank = map[string]int{ChangeCard: 0, ChangeItem: 1, ChangeTerm: 2}

// Cursor is the position of one change: its time, its kind and its ID.
// Changes are in the order of time, then kind, then ID.
type Cursor struct {
	At   time.Time
	Kind string
	ID   int64
}

// ParseAfter reads the kind:id form of a cursor without its time.
func ParseAfter(s string) (kind string, id int64, err error) {
	k, n, ok := strings.Cut(s, ":")
	id, perr := strconv.ParseInt(n, 10, 64)
	if _, known := changeRank[k]; !ok || !known || perr != nil || id <= 0 {
		return "", 0, fmt.Errorf("review: bad cursor %q", s)
	}
	return k, id, nil
}

// After is the kind:id form of the cursor.
func (c Cursor) After() string { return c.Kind + ":" + strconv.FormatInt(c.ID, 10) }

func (c Cursor) less(d Cursor) bool {
	if !c.At.Equal(d.At) {
		return c.At.Before(d.At)
	}
	if c.Kind != d.Kind {
		return changeRank[c.Kind] < changeRank[d.Kind]
	}
	return c.ID < d.ID
}

// ChangeFilter selects changes after a cursor. A cursor without a kind
// selects the changes after its time. ConnectionID and EntityID limit the
// changes when they are not 0; EntityKey is the key of EntityID.
type ChangeFilter struct {
	After        Cursor
	ConnectionID int64
	EntityID     int64
	EntityKey    string
}

// ChangedEntity is an entity of a change.
type ChangedEntity struct {
	Key, Name, Type string
}

// Change is one visible change: a new or changed item with its entities
// and the conflicting claims with current evidence on it, a new term, or a
// decided card.
type Change struct {
	Cursor
	// Item
	Title, URL, Connection string
	Changed                bool
	Entities               []ChangedEntity
	Conflicts              []claims.Claim
	// Term
	Term ChangedEntity
	// Card
	CardKind, Status, Reason string
}

// ChangeSettle is how long a change waits before Changes lists it. A row
// gets the start time of its transaction, so a long transaction can commit a
// change older than a cursor that Changes already returned. Changes lists a
// change only after that time has passed, and an agent then misses nothing.
const ChangeSettle = time.Minute

func (s *Service) settle() float64 {
	if s.NoSettle {
		return 0
	}
	return ChangeSettle.Seconds()
}

// Changes lists up to limit visible changes after the cursor of f, oldest
// first. more reports that changes after the last one exist.
func (s *Service) Changes(ctx context.Context, vis visibility.Set, f ChangeFilter, limit int) (out []Change, more bool, err error) {
	if len(vis) == 0 {
		return []Change{}, false, nil
	}
	q := New(s.Pool)
	// Each kind starts after the cursor: a kind before the cursor kind
	// starts after its time, the cursor kind after its ID, and a kind after
	// the cursor kind at its time.
	afterID := func(kind string) int64 {
		switch {
		case f.After.Kind == "" || changeRank[kind] < changeRank[f.After.Kind]:
			return math.MaxInt64
		case kind == f.After.Kind:
			return f.After.ID
		}
		return 0
	}
	lim := int32(limit + 1) //nolint:gosec // The limit is small.
	since := f.After.At
	items, err := q.ChangedItemsAfter(ctx, ChangedItemsAfterParams{Visible: vis, Since: since, ConnectionID: f.ConnectionID,
		EntityID: f.EntityID, AfterID: afterID(ChangeItem), Lim: lim, SettleSecs: s.settle()})
	if err != nil {
		return nil, false, err
	}
	for _, r := range items {
		c := Change{Cursor: Cursor{At: r.At, Kind: ChangeItem, ID: r.ID}, Title: r.Title, URL: r.Url, Connection: r.Connection,
			Changed: r.Changed, Entities: []ChangedEntity{}, Conflicts: []claims.Claim{}}
		for i, k := range r.EntityKeys {
			c.Entities = append(c.Entities, ChangedEntity{Key: k, Name: r.EntityNames[i], Type: r.EntityTypes[i]})
		}
		out = append(out, c)
	}
	terms, err := q.NewTermsAfter(ctx, NewTermsAfterParams{Visible: vis, Since: since, AfterID: afterID(ChangeTerm), EntityID: f.EntityID,
		ConnectionID: f.ConnectionID, Lim: lim, SettleSecs: s.settle()})
	if err != nil {
		return nil, false, err
	}
	for _, r := range terms {
		out = append(out, Change{Cursor: Cursor{At: r.CreatedAt, Kind: ChangeTerm, ID: r.ID}, Term: ChangedEntity{Key: r.Key, Name: r.Name, Type: r.Type}})
	}
	cards, err := q.DecidedCardsAfter(ctx, DecidedCardsAfterParams{Since: since, AfterID: afterID(ChangeCard), Visible: vis,
		ConnectionID: f.ConnectionID, EntityKey: f.EntityKey, Lim: lim, SettleSecs: s.settle()})
	if err != nil {
		return nil, false, err
	}
	var keys []string
	for _, r := range cards {
		keys = append(keys, cardKeys(r)...)
	}
	var ents []EntitiesOfKeysRow
	if len(keys) > 0 {
		if ents, err = q.EntitiesOfKeys(ctx, EntitiesOfKeysParams{Keys: keys, Visible: vis}); err != nil {
			return nil, false, err
		}
	}
	for _, r := range cards {
		c := Change{Cursor: Cursor{At: r.DecidedAt, Kind: ChangeCard, ID: r.ID}, CardKind: r.Kind, Status: r.Status, Reason: r.Reason,
			Entities: []ChangedEntity{}}
		for _, k := range cardKeys(r) {
			if i := slices.IndexFunc(ents, func(e EntitiesOfKeysRow) bool { return e.Key == k }); i >= 0 {
				c.Entities = append(c.Entities, ChangedEntity{Key: ents[i].Key, Name: ents[i].Name, Type: ents[i].Type})
			}
		}
		out = append(out, c)
	}

	slices.SortFunc(out, func(a, b Change) int {
		switch {
		case a.less(b.Cursor):
			return -1
		case b.less(a.Cursor):
			return 1
		}
		return 0
	})
	if len(out) > limit {
		out, more = out[:limit], true
	}

	// Conflicts: conflicting claims with current evidence on a listed item.
	var ids []int64
	for _, c := range out {
		if c.Kind == ChangeItem {
			ids = append(ids, c.ID)
		}
	}
	if len(ids) == 0 {
		return out, more, nil
	}
	claimIDs, err := q.ItemClaims(ctx, ItemClaimsParams{Items: ids, Visible: vis})
	if err != nil || len(claimIDs) == 0 {
		return out, more, err
	}
	cs, err := claims.Load(ctx, s.Pool, vis, claims.Query{IDs: claimIDs})
	if err != nil {
		return nil, false, err
	}
	for i := range out {
		if out[i].Kind != ChangeItem {
			continue
		}
		for _, c := range cs {
			if c.Status == claims.Conflicting && slices.ContainsFunc(c.Evidence, func(e claims.Evidence) bool {
				return e.ItemID == out[i].ID && e.State == "current"
			}) {
				out[i].Conflicts = append(out[i].Conflicts, c)
			}
		}
	}
	return out, more, nil
}

// cardKeys are the subject keys of a card, as the review queue names them.
func cardKeys(r DecidedCardsAfterRow) []string {
	if len(r.SubjectRefs) == 0 && strings.HasPrefix(r.Target, "entity:") {
		return []string{strings.TrimPrefix(r.Target, "entity:")}
	}
	return r.SubjectRefs
}

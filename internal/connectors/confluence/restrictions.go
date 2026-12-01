package confluence

import (
	"context"
	"encoding/json"
	"net/url"
)

// restrictionExpand is the expansion of the read restrictions of a page in
// REST v1, on Data Center and on Cloud.
const restrictionExpand = "restrictions.read.restrictions.user,restrictions.read.restrictions.group"

// readRestrictions are the users and groups of the read restriction of a
// page. Both lists are empty when the page has no read restriction.
type readRestrictions struct {
	User  restrictionList `json:"user"`
	Group restrictionList `json:"group"`
}

type restrictionList struct {
	Results []json.RawMessage `json:"results"`
	Size    int               `json:"size"`
}

func (r readRestrictions) any() bool {
	return len(r.User.Results) > 0 || len(r.Group.Results) > 0 || r.User.Size > 0 || r.Group.Size > 0
}

// pageRestrictions is the restrictions expansion of a page. It is nil when
// the answer has no expansion.
type pageRestrictions struct {
	Read struct {
		Restrictions readRestrictions `json:"restrictions"`
	} `json:"read"`
}

// ownRestricted reports whether a page has a read restriction of its own.
// It reads the restriction once per connector.
func (k *Connector) ownRestricted(ctx context.Context, id string) (bool, error) {
	k.mu.Lock()
	v, ok := k.own[id]
	k.mu.Unlock()
	if ok {
		return v, nil
	}
	var out struct {
		Restrictions readRestrictions `json:"restrictions"`
	}
	path := k.prefix() + "/rest/api/content/" + url.PathEscape(id) + "/restriction/byOperation/read"
	if err := k.c.GetJSON(ctx, path, nil, &out); err != nil {
		return false, err
	}
	k.setOwn(id, out.Restrictions.any())
	return out.Restrictions.any(), nil
}

func (k *Connector) setOwn(id string, restricted bool) {
	k.mu.Lock()
	k.own[id] = restricted
	k.mu.Unlock()
}

// restricted reports whether a page or one of its ancestors has a read
// restriction. The restrictions API does not return the restrictions that
// a page inherits, so each ancestor is read. own is the restriction of the
// page itself when the answer expanded it, or nil.
func (k *Connector) restricted(ctx context.Context, id string, own *pageRestrictions, ancestors []string) (bool, error) {
	if own != nil {
		k.setOwn(id, own.Read.Restrictions.any())
	}
	r, err := k.ownRestricted(ctx, id)
	if err != nil || r {
		return r, err
	}
	for _, a := range ancestors {
		if r, err := k.ownRestricted(ctx, a); err != nil || r {
			return r, err
		}
	}
	return false, nil
}

// pageRestricted reports whether a page by ID is restricted, with its own
// restriction and those of its ancestors. An attachment is restricted when
// its page is.
func (k *Connector) pageRestricted(ctx context.Context, id string) (bool, error) {
	k.mu.Lock()
	v, ok := k.blocked[id]
	k.mu.Unlock()
	if ok {
		return v, nil
	}
	var ancestors []string
	var own *pageRestrictions
	if k.cloud {
		err := k.cursor(ctx, "/wiki/api/v2/pages/"+url.PathEscape(id)+"/ancestors", url.Values{"limit": {"250"}}, func(raw json.RawMessage) error {
			var a struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(raw, &a); err != nil {
				return err
			}
			ancestors = append(ancestors, a.ID)
			return nil
		})
		if err != nil {
			return false, err
		}
	} else {
		var p pageJSON
		q := url.Values{"expand": {"ancestors," + restrictionExpand}}
		if err := k.c.GetJSON(ctx, "/rest/api/content/"+url.PathEscape(id), q, &p); err != nil {
			return false, err
		}
		own, ancestors = p.Restrictions, p.ancestorIDs()
	}
	r, err := k.restricted(ctx, id, own, ancestors)
	if err != nil {
		return false, err
	}
	k.setBlocked(id, r)
	return r, nil
}

func (k *Connector) setBlocked(id string, restricted bool) {
	k.mu.Lock()
	k.blocked[id] = restricted
	k.mu.Unlock()
}

// listedRestricted reports whether a page of a listing or a v1 read is
// restricted.
func (k *Connector) listedRestricted(ctx context.Context, p *pageJSON) (bool, error) {
	r, err := k.restricted(ctx, p.ID, p.Restrictions, p.ancestorIDs())
	if err != nil {
		return false, err
	}
	k.setBlocked(p.ID, r)
	return r, nil
}

func (p *pageJSON) ancestorIDs() []string {
	out := make([]string, 0, len(p.Ancestors))
	for _, a := range p.Ancestors {
		out = append(out, a.ID)
	}
	return out
}

//go:build contract

package confluence_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/alternayte/assay/internal/connectors"
	"github.com/alternayte/assay/internal/connectors/confluence"
	"github.com/alternayte/assay/internal/fixtures"
	"github.com/alternayte/assay/internal/testkit"
)

func TestSCN_CON_026_RestrictedPagesAreSkipped(t *testing.T) {
	src, base := testkit.FakeSources(t)
	// 1001 has a read restriction. Its children 1002 and 1009 inherit it,
	// and so do the attachments of 1009.
	src.RestrictPage("1001", true)
	ctx := context.Background()
	scope := []byte(`{"spaces":["ENG"]}`)
	limits := connectors.Limits{MaxItemBytes: 512 << 10}
	type mk func() (*confluence.Connector, error)
	for _, tc := range []struct {
		name  string
		open  mk
		id    func(string) string
		attID func(string) string
	}{
		{"data center", func() (*confluence.Connector, error) {
			return confluence.New(testkit.SourceClient(t, base+"/confluence"), scope, testkit.DefaultRules, limits)
		}, func(id string) string { return id }, func(id string) string { return id }},
		{"cloud", func() (*confluence.Connector, error) {
			return confluence.NewCloud(cloudClient(t, base+fixtures.CloudSitePath, ""), scope, testkit.DefaultRules, limits)
		}, fixtures.CloudPageID, fixtures.CloudAttachmentID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restricted := []string{tc.id("1001"), tc.id("1002"), tc.id("1009")}
			part := connectors.Part{Key: "ENG"}

			k, err := tc.open()
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			if err := k.ListIDs(ctx, part, func(id string) error { ids = append(ids, id); return nil }); err != nil {
				t.Fatal(err)
			}
			for _, id := range append(slices.Clone(restricted), "att:"+tc.attID("att5001")) {
				if slices.Contains(ids, id) {
					t.Errorf("the listing holds the restricted %s", id)
				}
			}
			if !slices.Contains(ids, tc.id("1003")) {
				t.Errorf("the listing %v has no 1003", ids)
			}

			// The sync of a stored page reads its attachments too.
			k, _ = tc.open()
			k.Recall(part, []connectors.Known{{ID: tc.id("1009")}})
			skips := map[string]string{}
			err = k.Changed(ctx, part, time.Time{}, func(r connectors.Ref) error {
				if r.Skip != "" {
					skips[r.ID] = r.Skip
				}
				if r.Item != nil && slices.Contains(restricted, r.ID) {
					t.Errorf("the sync read the restricted %s", r.ID)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range append(slices.Clone(restricted), "att:"+tc.attID("att5001")) {
				if skips[id] != "restricted" {
					t.Errorf("%s: skip %q, want restricted (%v)", id, skips[id], skips)
				}
			}

			k, _ = tc.open()
			for _, id := range []string{tc.id("1002"), "att:" + tc.attID("att5001")} {
				_, err := k.Fetch(ctx, id)
				var skip *connectors.SkipError
				if !errors.As(err, &skip) || skip.Reason != "restricted" {
					t.Errorf("fetch %s: %v, want the skip restricted", id, err)
				}
			}
			if _, err := k.Fetch(ctx, tc.id("1003")); err != nil {
				t.Errorf("fetch of an open page: %v", err)
			}
		})
	}
}

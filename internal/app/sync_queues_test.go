package app_test

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/alternayte/assay/internal/app"
	syncer "github.com/alternayte/assay/internal/sync"
	"github.com/alternayte/assay/internal/testkit"
)

func TestSCN_SYN_032_LongPartHoldsBackNoSplit(t *testing.T) {
	db := testkit.DB(t)
	env := testkit.StartOn(t, db)
	admin := env.Setup("owner@acme.test")
	src, base := testkit.FakeSources(t)
	slow := testkit.CreateConnection(t, admin, testkit.Connection{Name: "acme-public", Kind: "confluence", BaseURL: base,
		Scope: map[string]any{"spaces": []string{"ENG"}}})
	// The source asks the client to wait five minutes, so the part of the
	// slow connection holds the only sync worker.
	src.Fail("/confluence/rest/api/content/", http.StatusServiceUnavailable, 1, "300")
	if _, err := env.Server.Sync().Queue(t.Context(), slow, "sync", "manual"); err != nil {
		t.Fatal(err)
	}
	worker(t, db, func(c *app.Config) { c.SyncWorkers = 1 })
	held := "SELECT count(*) FROM connection_rates WHERE connection_id = $1 AND held_until > now() + interval '4 minutes'"
	for end := time.Now().Add(15 * time.Second); env.Count(held, slow) == 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the client saved no Retry-After hold")
		}
	}
	if n := env.Count("SELECT count(*) FROM river_job WHERE kind = 'sync_part' AND state = 'running'"); n != 1 {
		t.Fatalf("%d running part jobs, want 1", n)
	}

	// The run of another connection splits while the part holds the sync
	// worker. Its parts wait for a free sync worker.
	other := testkit.CreateConnection(t, admin, testkit.Connection{Name: "acme-research", Kind: "confluence", BaseURL: base,
		Scope: map[string]any{"spaces": []string{"RST"}}})
	if _, err := env.Server.Sync().Queue(t.Context(), other, "sync", "manual"); err != nil && !errors.Is(err, syncer.ErrRunActive) {
		t.Fatal(err)
	}
	var run int64
	if err := env.Server.Pool().QueryRow(t.Context(), "SELECT id FROM sync_runs WHERE connection_id = $1", other).Scan(&run); err != nil {
		t.Fatal(err)
	}
	waitRun(t, env, run, "running", 15*time.Second)
	// The split marks the run running before it lists and writes the parts.
	parts := "SELECT count(*) FROM sync_parts WHERE run_id = $1"
	for end := time.Now().Add(15 * time.Second); env.Count(parts, run) == 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the run wrote no part")
		}
	}
	if n := env.Count(parts, run); n != 1 {
		t.Fatalf("the run has %d parts, want 1", n)
	}
}

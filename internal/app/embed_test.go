package app_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/alternayte/assay/internal/content"
	"github.com/alternayte/assay/internal/fixtures"
	"github.com/alternayte/assay/internal/testkit"
)

// embedCorpus inserts n chunks with distinct texts in one Acme page
// connection, turns the embed function on with the fake model, and returns
// the fake model.
func embedCorpus(t *testing.T, env *testkit.Env, n int) *fixtures.Models {
	t.Helper()
	admin := env.Setup("owner@acme.test")
	ctx := t.Context()
	pool := env.Server.Pool()
	var conn int64
	if err := pool.QueryRow(ctx, `INSERT INTO connections (kind, name, base_url, owner_id)
SELECT 'confluence', 'acme-embed', 'http://wiki.acme.test', id FROM auth_users WHERE email = 'owner@acme.test' RETURNING id`).Scan(&conn); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO source_items (connection_id, external_id, kind, title, url, content_hash)
VALUES ($1, 'runbook', 'page', 'Acme payments runbook', 'http://wiki.acme.test/runbook', '\x00')`,
		`INSERT INTO source_versions (item_id, connection_id, content_hash, title, body)
SELECT id, connection_id, '\x00', title, '' FROM source_items WHERE connection_id = $1`,
		`UPDATE source_items i SET version_id = v.id FROM source_versions v WHERE v.item_id = i.id AND i.connection_id = $1`,
	} {
		if _, err := pool.Exec(ctx, q, conn); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO chunks (item_id, version_id, connection_id, ordinal, text, passage_hashes, tokens, tsv)
SELECT i.id, i.version_id, i.connection_id, g, 'Acme payments runbook step ' || g, ARRAY[sha256(g::text::bytea)], 8, to_tsvector('simple', 'step')
FROM source_items i, generate_series(1, $2::int) g WHERE i.connection_id = $1`, conn, n); err != nil {
		t.Fatal(err)
	}
	fake, openai, _ := testkit.FakeModels(t)
	ep := testkit.CreateEndpoint(t, admin, "fake", "openai", openai, fixtures.FakeKey, nil)
	testkit.SetFunction(t, admin, "embed", testkit.Function{Endpoint: ep, Model: "fake-embed-64"})
	return fake
}

type rangeJob struct {
	id   int64
	args content.EmbedRangeArgs
}

func rangeJobs(t *testing.T, env *testkit.Env) []rangeJob {
	t.Helper()
	rows, err := env.Server.Pool().Query(t.Context(), `SELECT id, (args->>'space')::bigint, (args->>'first')::bigint, (args->>'last')::bigint
FROM river_job WHERE kind = 'embed_range' AND state = 'available' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []rangeJob
	for rows.Next() {
		var j rangeJob
		if err := rows.Scan(&j.id, &j.args.Space, &j.args.First, &j.args.Last); err != nil {
			t.Fatal(err)
		}
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func finishJob(t *testing.T, env *testkit.Env, id int64) {
	t.Helper()
	if _, err := env.Server.Pool().Exec(t.Context(), "UPDATE river_job SET state = 'completed', finalized_at = now() WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}
}

func TestSCN_OPS_011_EmbedRangesEmbedEachChunkOnce(t *testing.T) {
	env := testkit.Start(t)
	const chunks = 10*content.EmbedBatch + 5
	fake := embedCorpus(t, env, chunks)
	e := env.Server.Embedder()
	rc := env.Server.Extract().River
	ctx := t.Context()

	// A second plan while the ranges wait adds no job.
	for range 2 {
		if err := e.Plan(ctx, rc); err != nil {
			t.Fatal(err)
		}
	}
	jobs := rangeJobs(t, env)
	if len(jobs) != 11 {
		t.Fatalf("%d range jobs for %d chunks, want 11", len(jobs), chunks)
	}
	for i := 1; i < len(jobs); i++ {
		if jobs[i].args.First <= jobs[i-1].args.Last {
			t.Fatalf("ranges overlap: %+v and %+v", jobs[i-1].args, jobs[i].args)
		}
	}

	// Eight workers take the ranges at once, as several processes do.
	fake.Reset()
	work := make(chan content.EmbedRangeArgs)
	errs := make(chan error, len(jobs))
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for r := range work {
				errs <- e.Range(ctx, r)
			}
		})
	}
	for _, j := range jobs {
		work <- j.args
	}
	close(work)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	var space int64
	if err := env.Server.Pool().QueryRow(ctx, "SELECT id FROM embedding_spaces WHERE status = 'building'").Scan(&space); err != nil {
		t.Fatal(err)
	}
	if n := env.Count(fmt.Sprintf("SELECT count(*) FROM emb_%d WHERE ref_kind = 'chunk'", space)); n != chunks {
		t.Fatalf("%d chunk vectors for %d chunks", n, chunks)
	}
	if n := env.Count(fmt.Sprintf("SELECT count(*) FROM (SELECT chunk_id FROM emb_%d GROUP BY chunk_id HAVING count(*) > 1) d", space)); n != 0 {
		t.Fatalf("%d chunks have two vector rows", n)
	}
	inputs := 0
	for _, r := range fake.RequestsTo("/v1/embeddings") {
		in, _ := r.Body["input"].([]any)
		for _, x := range in {
			if s, _ := x.(string); strings.HasPrefix(s, "Acme payments runbook step") {
				inputs++
			}
		}
	}
	if inputs != chunks {
		t.Fatalf("the model embedded %d chunk texts for %d chunks", inputs, chunks)
	}
	if n := env.Count("SELECT done FROM embedding_spaces WHERE id = $1", space); n != chunks {
		t.Fatalf("done %d after the ranges, want %d", n, chunks)
	}
}

func TestSCN_OPS_012_SpaceActiveAfterLastRange(t *testing.T) {
	env := testkit.Start(t)
	embedCorpus(t, env, 3*content.EmbedBatch)
	e := env.Server.Embedder()
	rc := env.Server.Extract().River
	ctx := t.Context()
	building := func() int {
		return env.Count("SELECT count(*) FROM embedding_spaces WHERE status = 'building'")
	}

	if err := e.Plan(ctx, rc); err != nil {
		t.Fatal(err)
	}
	jobs := rangeJobs(t, env)
	if len(jobs) != 3 {
		t.Fatalf("%d range jobs, want 3", len(jobs))
	}
	// All chunks get vectors, but the last range job is not finished yet.
	for i, j := range jobs {
		if err := e.Range(ctx, j.args); err != nil {
			t.Fatal(err)
		}
		if i < len(jobs)-1 {
			finishJob(t, env, j.id)
		}
	}
	if err := e.Plan(ctx, rc); err != nil {
		t.Fatal(err)
	}
	if building() != 1 {
		t.Fatal("the space is active while a range job is unfinished")
	}
	if n := env.Count("SELECT count(*) FROM river_job WHERE kind = 'embed_range' AND state = 'available'"); n != 1 {
		t.Fatalf("%d waiting range jobs after the second plan, want 1", n)
	}

	finishJob(t, env, jobs[len(jobs)-1].id)
	if err := e.Plan(ctx, rc); err != nil {
		t.Fatal(err)
	}
	if building() != 0 || env.Count("SELECT count(*) FROM embedding_spaces WHERE status = 'active'") != 1 {
		t.Fatal("the space is not active after the last range job ended")
	}
}

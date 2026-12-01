package content

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/alternayte/assay/internal/models"
)

// EmbedBatch is the number of chunks in one embed call and in one range
// job.
const EmbedBatch = 64

// maxEmbedRunes bounds one embed input. A chunk of MaxChunkTokens has fewer
// runes. A chunk stored before Chunks cut long words can have many more,
// and the embed model refuses an input past its own limit; its vector then
// covers the start of the chunk.
const maxEmbedRunes = 4 * MaxChunkTokens

func embedText(s string) string {
	if utf8.RuneCountInString(s) <= maxEmbedRunes {
		return s
	}
	return string([]rune(s)[:maxEmbedRunes])
}

// Embedder fills the target embedding space with chunk and profile vectors
// and activates it when it is complete. A plan job splits the pending
// chunks into ranges, and range jobs embed them. River hands each range
// job to one worker of one process, so two workers never embed the same
// range, and more worker processes embed more ranges at once.
type Embedder struct {
	Pool   *pgxpool.Pool
	Models *models.Gateway
	Log    *slog.Logger
}

// recountEvery is the time between two exact counts of done and total.
const recountEvery = 5 * time.Minute

// planPage is the number of pending chunk IDs that the plan reads in one
// statement: the chunks of 100 ranges.
const planPage = 100 * EmbedBatch

type pendingChunk struct {
	id, conn int64
	text     string
}

// Run embeds all pending chunks and profiles of the target space in this
// process. It activates a complete building space when no range job of the
// space is unfinished. The command assay reindex uses it.
func (e *Embedder) Run(ctx context.Context) error {
	space, err := e.Models.TargetSpace(ctx)
	if err != nil {
		return e.stop(err)
	}
	if space == nil {
		return nil
	}
	if err := e.recountDue(ctx, space); err != nil {
		return err
	}
	err = e.plan(ctx, space, 0, func(rs []EmbedRangeArgs) error {
		for _, r := range rs {
			if err := e.embedRange(ctx, space, r); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return e.stop(err)
	}
	open, err := e.openRanges(ctx, space)
	if err != nil {
		return err
	}
	return e.settle(ctx, space, open > 0)
}

// Plan inserts one range job for each run of EmbedBatch pending chunks of
// the target space, embeds the pending profiles, and activates a complete
// building space. It reads only the chunks after the last chunk of the
// unfinished range jobs, so a chunk that a range job holds gets no second
// job. A building space becomes active only when the plan finds no pending
// chunk and no range job of the space is unfinished.
func (e *Embedder) Plan(ctx context.Context, rc *river.Client[pgx.Tx]) error {
	space, err := e.Models.TargetSpace(ctx)
	if err != nil {
		return e.stop(err)
	}
	if space == nil {
		return nil
	}
	if err := e.recountDue(ctx, space); err != nil {
		return err
	}
	after, err := e.openRanges(ctx, space)
	if err != nil {
		return err
	}
	open := after > 0
	err = e.plan(ctx, space, after, func(rs []EmbedRangeArgs) error {
		jobs := make([]river.InsertManyParams, len(rs))
		for i, r := range rs {
			jobs[i] = river.InsertManyParams{Args: r}
		}
		open = true
		_, err := rc.InsertMany(ctx, jobs)
		return err
	})
	if err != nil {
		return err
	}
	return e.settle(ctx, space, open)
}

// openRanges returns the last chunk ID of the unfinished range jobs of a
// space, or 0 when none is unfinished.
func (e *Embedder) openRanges(ctx context.Context, space *models.Space) (int64, error) {
	var last *int64
	err := e.Pool.QueryRow(ctx, `SELECT max((args->>'last')::bigint) FROM river_job
WHERE kind = 'embed_range' AND state IN ('available', 'pending', 'retryable', 'running', 'scheduled')
  AND (args->>'space')::bigint = $1`, space.ID).Scan(&last)
	if err != nil || last == nil {
		return 0, err
	}
	return max(*last, 1), nil
}

// plan reads the IDs of the pending chunks of a space after a chunk ID with
// keyset paging, and calls fn with their ranges, one page at a time.
func (e *Embedder) plan(ctx context.Context, space *models.Space, after int64, fn func([]EmbedRangeArgs) error) error {
	// The plan reads all chunks, as sync does: no visible set applies.
	pending := fmt.Sprintf(`-- vis:system
SELECT c.id FROM chunks c
WHERE c.id > $1 AND NOT EXISTS (SELECT 1 FROM %s v WHERE v.chunk_id = c.id)
ORDER BY c.id LIMIT %d`, space.Table(), planPage)
	for {
		rows, err := e.Pool.Query(ctx, pending, after)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil || len(ids) == 0 {
			return err
		}
		var rs []EmbedRangeArgs
		for part := range slices.Chunk(ids, EmbedBatch) {
			rs = append(rs, EmbedRangeArgs{Space: space.ID, First: part[0], Last: part[len(part)-1]})
		}
		if err := fn(rs); err != nil {
			return err
		}
		if len(ids) < planPage {
			return nil
		}
		after = ids[len(ids)-1]
	}
}

// Range embeds the pending chunks of one range job. A range of a space that
// is no longer the target does nothing.
func (e *Embedder) Range(ctx context.Context, r EmbedRangeArgs) error {
	space, err := e.Models.TargetSpace(ctx)
	if err != nil {
		return err
	}
	if space == nil || space.ID != r.Space {
		return nil
	}
	return e.embedRange(ctx, space, r)
}

// embedRange embeds the chunks from r.First to r.Last that have no vector
// in the space, and adds their number to done. A failed call is recorded
// as the error of the space.
func (e *Embedder) embedRange(ctx context.Context, space *models.Space, r EmbedRangeArgs) error {
	// The job reads all chunks, as sync does: no visible set applies.
	pending := fmt.Sprintf(`-- vis:system
SELECT c.id, c.connection_id, c.text FROM chunks c
WHERE c.id > $1 AND c.id <= $2 AND NOT EXISTS (SELECT 1 FROM %s v WHERE v.chunk_id = c.id)
ORDER BY c.id LIMIT %d`, space.Table(), EmbedBatch)
	last := r.First - 1
	for {
		rows, err := e.Pool.Query(ctx, pending, last, r.Last)
		if err != nil {
			return err
		}
		batch, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pendingChunk, error) {
			var c pendingChunk
			return c, r.Scan(&c.id, &c.conn, &c.text)
		})
		if err != nil || len(batch) == 0 {
			return err
		}
		last = batch[len(batch)-1].id
		added, err := e.embedChunks(ctx, space, batch)
		if err != nil {
			if serr := e.Models.SetSpaceError(ctx, space.ID, err.Error()); serr != nil {
				return serr
			}
			return err
		}
		if err := e.Models.AddSpaceDone(ctx, space.ID, added); err != nil {
			return err
		}
		if len(batch) < EmbedBatch {
			return nil
		}
	}
}

// settle embeds the pending profiles. Then, when no range job of the space
// is open, it activates a building space that has no pending chunk or
// profile.
func (e *Embedder) settle(ctx context.Context, space *models.Space, open bool) error {
	if err := e.profiles(ctx, space); err != nil {
		return e.stop(err)
	}
	if space.Status != "building" || open {
		return nil
	}
	var busy bool
	if err := e.Pool.QueryRow(ctx, fmt.Sprintf(`-- vis:system
SELECT EXISTS (SELECT 1 FROM chunks c WHERE NOT EXISTS (SELECT 1 FROM %[1]s v WHERE v.chunk_id = c.id))
    OR EXISTS (SELECT 1 FROM entity_profiles p WHERE NOT EXISTS (SELECT 1 FROM %[1]s v WHERE v.ref_kind = 'profile' AND v.ref_id = p.entity_id))`,
		space.Table())).Scan(&busy); err != nil || busy {
		return err
	}
	if err := e.Models.ActivateSpace(ctx, space.ID); err != nil {
		return err
	}
	if err := e.recount(ctx, space); err != nil {
		return err
	}
	e.Log.Info("embedding space active", "space", space.ID, "model", space.Model)
	return nil
}

// embedChunks writes the vectors of a batch and returns the number of new
// vector rows. A chunk whose text hash matches a chunk with a vector in the
// space gets a copy of that vector. The rest go to the model once per
// distinct text. A vector holds no text, and both chunks hold the same
// text, so a copy shows no one anything new.
func (e *Embedder) embedChunks(ctx context.Context, space *models.Space, batch []pendingChunk) (int, error) {
	tbl := space.Table()
	ids := make([]int64, len(batch))
	for i, c := range batch {
		ids[i] = c.id
	}
	rows, err := e.Pool.Query(ctx, fmt.Sprintf(`-- vis:system
INSERT INTO %[1]s (ref_kind, ref_id, connection_id, chunk_id, embedding)
SELECT DISTINCT ON (c.id) 'chunk', c.id, c.connection_id, c.id, v.embedding
FROM chunks c
JOIN chunks o ON o.text_hash = c.text_hash AND o.id <> c.id
JOIN %[1]s v ON v.ref_kind = 'chunk' AND v.ref_id = o.id
WHERE c.id = ANY($1) AND c.text_hash IS NOT NULL
ORDER BY c.id, o.id
ON CONFLICT (ref_kind, ref_id) DO NOTHING
RETURNING ref_id`, tbl), ids)
	if err != nil {
		return 0, err
	}
	copied, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	done := map[int64]bool{}
	for _, id := range copied {
		done[id] = true
	}
	var texts []string
	at := map[string]int{}
	var refs []int64
	var slots []int
	for _, c := range batch {
		if done[c.id] {
			continue
		}
		t := embedText(c.text)
		k, ok := at[t]
		if !ok {
			k = len(texts)
			at[t] = k
			texts = append(texts, t)
		}
		refs = append(refs, c.id)
		slots = append(slots, k)
	}
	if len(texts) == 0 {
		return len(copied), nil
	}
	res, err := e.Models.Embed(ctx, texts, "chunks")
	if err != nil {
		return 0, err
	}
	for _, v := range res.Vectors {
		if len(v) != int(space.Dim) {
			return 0, fmt.Errorf("content: the embed model returned %d dimensions; the space has %d", len(v), space.Dim)
		}
	}
	vecs := make([]string, len(refs))
	for i, k := range slots {
		vecs[i] = models.Vector(res.Vectors[k])
	}
	// A chunk can be gone after the read; the insert then adds nothing.
	tag, err := e.Pool.Exec(ctx, fmt.Sprintf(`-- vis:system
INSERT INTO %s (ref_kind, ref_id, connection_id, chunk_id, embedding)
SELECT 'chunk', c.id, c.connection_id, c.id, r.v::vector
FROM unnest($1::bigint[], $2::text[]) AS r (id, v) JOIN chunks c ON c.id = r.id
ON CONFLICT (ref_kind, ref_id) DO NOTHING`, tbl), refs, vecs)
	if err != nil {
		return 0, err
	}
	return len(copied) + int(tag.RowsAffected()), nil
}

// profiles embeds the entity profiles that have no vector in the space. A
// profile that changes loses its vector, so it is embedded again.
func (e *Embedder) profiles(ctx context.Context, space *models.Space) error {
	tbl := space.Table()
	pending := fmt.Sprintf(`-- vis:system
SELECT p.entity_id, p.connections[1], p.text FROM entity_profiles p
WHERE NOT EXISTS (SELECT 1 FROM %s v WHERE v.ref_kind = 'profile' AND v.ref_id = p.entity_id)
ORDER BY p.entity_id LIMIT %d`, tbl, EmbedBatch)
	for {
		rows, err := e.Pool.Query(ctx, pending)
		if err != nil {
			return err
		}
		type profile struct {
			id, conn int64
			text     string
		}
		batch, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (profile, error) {
			var p profile
			return p, r.Scan(&p.id, &p.conn, &p.text)
		})
		if err != nil || len(batch) == 0 {
			return err
		}
		texts := make([]string, len(batch))
		for i, p := range batch {
			texts[i] = p.text
		}
		res, err := e.Models.Embed(ctx, texts, "profiles")
		if err != nil {
			return err
		}
		err = pgx.BeginFunc(ctx, e.Pool, func(tx pgx.Tx) error {
			for i, p := range batch {
				if len(res.Vectors[i]) != int(space.Dim) {
					return fmt.Errorf("content: the embed model returned %d dimensions; the space has %d", len(res.Vectors[i]), space.Dim)
				}
				if _, err := tx.Exec(ctx, fmt.Sprintf(`-- vis:system
INSERT INTO %s (ref_kind, ref_id, connection_id, embedding)
SELECT 'profile', p.entity_id, $2, $3::vector FROM entity_profiles p WHERE p.entity_id = $1
ON CONFLICT (ref_kind, ref_id) DO UPDATE SET embedding = EXCLUDED.embedding`, tbl), p.id, p.conn, models.Vector(res.Vectors[i])); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil || len(batch) < EmbedBatch {
			return err
		}
	}
}

// stop ends a run without an error when the function is off or its budget
// is used up. Search then uses full-text and trigram only.
func (e *Embedder) stop(err error) error {
	if errors.Is(err, models.ErrDisabled) || errors.Is(err, models.ErrBudgetExceeded) {
		e.Log.Warn("embedding paused", "reason", err.Error())
		return nil
	}
	return err
}

// recountDue counts done and total exactly when the last exact count is
// older than recountEvery. Range jobs add to done between counts.
func (e *Embedder) recountDue(ctx context.Context, s *models.Space) error {
	if s.CountedAt != nil && time.Since(*s.CountedAt) < recountEvery {
		return nil
	}
	return e.recount(ctx, s)
}

// recount sets done and total of a space to exact counts.
func (e *Embedder) recount(ctx context.Context, s *models.Space) error {
	var done, total int
	err := e.Pool.QueryRow(ctx, fmt.Sprintf(`-- vis:system
SELECT (SELECT count(*) FROM %s WHERE ref_kind = 'chunk'), (SELECT count(*) FROM chunks)`, s.Table())).Scan(&done, &total)
	if err != nil {
		return err
	}
	return e.Models.SetSpaceCount(ctx, s.ID, done, total)
}

// EmbedQueue is the River queue of the embed plan and range jobs.
const EmbedQueue = "embed"

// unfinished are the states of an unfinished job.
var unfinished = []rivertype.JobState{rivertype.JobStateAvailable, rivertype.JobStatePending,
	rivertype.JobStateRetryable, rivertype.JobStateRunning, rivertype.JobStateScheduled}

// EmbedPlanArgs is the job that splits the pending chunks into range jobs.
// Sync inserts it after it stores items, and it runs every minute.
type EmbedPlanArgs struct{}

// Kind is the River job kind.
func (EmbedPlanArgs) Kind() string { return "embed_plan" }

// InsertOpts keeps one unfinished plan job, so that plans never overlap.
func (EmbedPlanArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: EmbedQueue, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: unfinished}}
}

// EmbedRangeArgs is the job that embeds the pending chunks from First to
// Last of a space.
type EmbedRangeArgs struct {
	Space int64 `json:"space" river:"unique"`
	First int64 `json:"first" river:"unique"`
	Last  int64 `json:"last"`
}

// Kind is the River job kind.
func (EmbedRangeArgs) Kind() string { return "embed_range" }

// InsertOpts keeps one unfinished job per space and first chunk, so that a
// second plan adds no duplicate work.
func (EmbedRangeArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: EmbedQueue, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: unfinished}}
}

// EmbedPlanWorker works the plan jobs.
type EmbedPlanWorker struct {
	river.WorkerDefaults[EmbedPlanArgs]
	E *Embedder
}

// Timeout bounds one plan, which also embeds the pending profiles.
func (w *EmbedPlanWorker) Timeout(*river.Job[EmbedPlanArgs]) time.Duration { return time.Hour }

// Work plans the range jobs with the client of the worker.
func (w *EmbedPlanWorker) Work(ctx context.Context, _ *river.Job[EmbedPlanArgs]) error {
	return w.E.Plan(ctx, river.ClientFromContext[pgx.Tx](ctx))
}

// EmbedRangeWorker works the range jobs.
type EmbedRangeWorker struct {
	river.WorkerDefaults[EmbedRangeArgs]
	E *Embedder
}

// Timeout bounds one range of at most EmbedBatch chunks.
func (w *EmbedRangeWorker) Timeout(*river.Job[EmbedRangeArgs]) time.Duration { return 15 * time.Minute }

// Work embeds the range. When the embed budget is used up, the range waits
// an hour and keeps its place, so the plan adds no second job for its
// chunks. When the embed function is off, the range ends.
func (w *EmbedRangeWorker) Work(ctx context.Context, job *river.Job[EmbedRangeArgs]) error {
	err := w.E.Range(ctx, job.Args)
	if errors.Is(err, models.ErrBudgetExceeded) {
		w.E.Log.Warn("embedding paused", "reason", err.Error())
		return river.JobSnooze(time.Hour)
	}
	return w.E.stop(err)
}

// PeriodicJobs returns the plan job, once a minute.
func (e *Embedder) PeriodicJobs() []*river.PeriodicJob {
	return []*river.PeriodicJob{river.NewPeriodicJob(river.PeriodicInterval(time.Minute), func() (river.JobArgs, *river.InsertOpts) {
		return EmbedPlanArgs{}, nil
	}, &river.PeriodicJobOpts{RunOnStart: true, ID: "embed_plan"})}
}

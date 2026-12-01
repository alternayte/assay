package app

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"github.com/alternayte/assay/internal/agents"
	"github.com/alternayte/assay/internal/ask"
	"github.com/alternayte/assay/internal/audit"
	"github.com/alternayte/assay/internal/content"
	"github.com/alternayte/assay/internal/design"
	"github.com/alternayte/assay/internal/extract"
	"github.com/alternayte/assay/internal/models"
	"github.com/alternayte/assay/internal/resolve"
	"github.com/alternayte/assay/internal/settings"
	"github.com/alternayte/assay/internal/sso"
	syncer "github.com/alternayte/assay/internal/sync"
)

// RetentionConfig is the retention setting, in days per record kind.
type RetentionConfig struct {
	QuestionsDays  int `json:"questionsDays" minimum:"1"`
	SyncRunsDays   int `json:"syncRunsDays" minimum:"1"`
	ModelUsageDays int `json:"modelUsageDays" minimum:"1"`
	AuditDays      int `json:"auditDays" minimum:"1"`
}

// Retention is the definition of the retention setting.
var Retention = settings.Define("retention", "Days to keep each kind of record. A daily job deletes older records.",
	RetentionConfig{QuestionsDays: 90, SyncRunsDays: 30, ModelUsageDays: 400, AuditDays: 365},
	func(c RetentionConfig) error {
		if c.QuestionsDays < 1 || c.SyncRunsDays < 1 || c.ModelUsageDays < 1 || c.AuditDays < 1 {
			return errors.New("each value must be 1 day or more")
		}
		return nil
	})

// RetentionArgs is the daily retention job.
type RetentionArgs struct{}

// Kind is the River job kind.
func (RetentionArgs) Kind() string { return "retention" }

// RetentionWorker deletes records older than the retention setting.
type RetentionWorker struct {
	river.WorkerDefaults[RetentionArgs]
	pool *pgxpool.Pool
	log  *slog.Logger
	now  func() time.Time
}

// Work runs one retention pass.
func (w *RetentionWorker) Work(ctx context.Context, _ *river.Job[RetentionArgs]) error {
	cfg, err := settings.Read[RetentionConfig](ctx, w.pool, Retention)
	if err != nil {
		return err
	}
	now := w.now()
	return pgx.BeginFunc(ctx, w.pool, func(tx pgx.Tx) error {
		auditN, err := audit.New(tx).DeleteBefore(ctx, now.AddDate(0, 0, -cfg.AuditDays))
		if err != nil {
			return err
		}
		usageN, err := models.New(tx).DeleteUsageBefore(ctx, now.AddDate(0, 0, -cfg.ModelUsageDays))
		if err != nil {
			return err
		}
		if _, err := models.New(tx).DeleteRefusalsBefore(ctx, now.AddDate(0, 0, -cfg.ModelUsageDays)); err != nil {
			return err
		}
		runsN, err := syncer.New(tx).DeleteRunsBefore(ctx, now.AddDate(0, 0, -cfg.SyncRunsDays))
		if err != nil {
			return err
		}
		questionsN, err := ask.New(tx).DeleteQuestionsBefore(ctx, now.AddDate(0, 0, -cfg.QuestionsDays))
		if err != nil {
			return err
		}
		w.log.Info("retention applied", "audit_deleted", auditN, "model_usage_deleted", usageN, "sync_runs_deleted", runsN,
			"questions_deleted", questionsN)
		return nil
	})
}

// newRiver builds the job client. The worker role works jobs and runs the
// periodic jobs. The web role only inserts jobs.
func (s *Server) newRiver() (*river.Client[pgx.Tx], error) {
	workers := river.NewWorkers()
	river.AddWorker(workers, &RetentionWorker{pool: s.pool, log: s.log, now: s.now})
	river.AddWorker(workers, &sso.Worker{S: s.sso})
	river.AddWorker(workers, &agents.KeyWorker{S: s.agents})
	s.sync.Workers(workers)
	river.AddWorker(workers, &content.EmbedPlanWorker{E: s.embedder})
	river.AddWorker(workers, &content.EmbedRangeWorker{E: s.embedder})
	river.AddWorker(workers, &content.ChunkHashWorker{Pool: s.pool})
	river.AddWorker(workers, &extract.Worker{S: s.extract})
	river.AddWorker(workers, &extract.ConnectionWorker{S: s.extract})
	river.AddWorker(workers, &resolve.Worker{S: s.resolve})
	river.AddWorker(workers, &resolve.TermWorker{S: s.resolve})
	s.design.Workers(workers)
	if s.opts.workers != nil {
		s.opts.workers(workers)
	}
	cfg := &river.Config{
		Workers: workers,
		Logger:  s.log.With("component", "river"),
		// A job is stuck only after the longest worker timeout, the six
		// hours of a sync part. The default of one hour starts a long sync
		// again while it still runs.
		RescueStuckJobsAfter: 7 * time.Hour,
	}
	if s.cfg.Role != RoleWeb {
		// Syncs, embedding, extraction and design have their own queues, so
		// that the bulk of one never holds the others back. The sync
		// workers work part jobs: more processes run more parts. The
		// schedule, the splits and the webhook reads have their own sync
		// queue, so that long parts never hold them back. The embed
		// workers work the range jobs of the plan: more processes embed
		// more ranges at once.
		cfg.Queues = map[string]river.QueueConfig{
			river.QueueDefault:  {MaxWorkers: orDefault(s.cfg.JobWorkers, 10)},
			syncer.Queue:        {MaxWorkers: orDefault(s.cfg.SyncWorkers, 4)},
			syncer.ControlQueue: {MaxWorkers: 4},
			content.EmbedQueue:  {MaxWorkers: orDefault(s.cfg.EmbedWorkers, 4)},
			extract.Queue:       {MaxWorkers: orDefault(s.cfg.ExtractWorkers, 4)},
			design.Queue:        {MaxWorkers: orDefault(s.cfg.DesignWorkers, 2)},
			// Resolve matches descriptions across connections. Two at once
			// would make duplicate unnamed entities.
			resolve.Queue: {MaxWorkers: 1},
		}
		cfg.PeriodicJobs = []*river.PeriodicJob{
			river.NewPeriodicJob(river.PeriodicInterval(24*time.Hour), func() (river.JobArgs, *river.InsertOpts) {
				return RetentionArgs{}, &river.InsertOpts{UniqueOpts: river.UniqueOpts{ByPeriod: 24 * time.Hour}}
			}, &river.PeriodicJobOpts{RunOnStart: true, ID: "retention"}),
		}
		cfg.PeriodicJobs = append(cfg.PeriodicJobs, s.sync.PeriodicJobs()...)
		cfg.PeriodicJobs = append(cfg.PeriodicJobs, s.embedder.PeriodicJobs()...)
		cfg.PeriodicJobs = append(cfg.PeriodicJobs, content.ChunkHashJobs()...)
		cfg.PeriodicJobs = append(cfg.PeriodicJobs, s.resolve.PeriodicJobs()...)
		cfg.PeriodicJobs = append(cfg.PeriodicJobs, s.sso.PeriodicJobs()...)
		cfg.PeriodicJobs = append(cfg.PeriodicJobs, s.agents.PeriodicJobs()...)
	}
	return river.NewClient(riverpgxv5.New(s.pool), cfg)
}

// ApplyRetention runs one retention pass now.
func (s *Server) ApplyRetention(ctx context.Context) error {
	return (&RetentionWorker{pool: s.pool, log: s.log, now: s.now}).Work(ctx, nil)
}

// orDefault is n, or def when n is not set.
func orDefault(n, def int) int {
	if n < 1 {
		return def
	}
	return n
}

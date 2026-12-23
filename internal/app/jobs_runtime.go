package app

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// jobsRuntime holds what Start needs to run the job engine (GYST-200 J2).
type jobsRuntime struct {
	repo    *repository.Repository
	service *services.Service
	dataDir string
	loc     *time.Location
	fresh   bool
	hevy    bool
	logger  *slog.Logger
	// gate is the integration gate (GYST-201 K4): kinds that name an integration
	// are checked against it, and a revoke ends their jobs through the engine.
	gate *services.Integrations
	// calendar is the calendar sync (GYST-270); nil when data/sync.db did not open.
	calendar *services.CalendarSyncer
	// mail is the Zoho mail sync (GYST-308); nil when data/sync.db did not open.
	mail *services.ZohoMailSyncer

	mu     sync.Mutex
	runner *services.JobRunner
	lock   *services.RunLock
	engine *services.JobEngine
}

// databaseIsEmpty is true when the database file has no table yet.
func databaseIsEmpty(d *sql.DB) bool {
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM sqlite_master`).Scan(&n); err != nil {
		return false // unknown is not fresh: the safe answer closes sends
	}
	return n == 0
}

// Engine returns the engine once Start has run (nil before), for the admin page.
func (a *App) Engine() *services.JobEngine {
	a.jobs.mu.Lock()
	defer a.jobs.mu.Unlock()
	return a.jobs.engine
}

// Start runs the start check for jobs.mark and then starts the lanes. The
// server calls it after net.Listen, before Serve: a port that is already in
// use never starts a lane (a second process would otherwise send beside the
// first). It takes the run lock that `lifeops jobs adopt` respects; without it
// no lane starts. It never returns an error for a closed gate: sends stay
// closed, DB-only work runs, and the page and one log line say why.
func (a *App) Start(ctx context.Context) error {
	j := a.jobs
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.runner != nil {
		return nil
	}
	lk, err := services.TryRunLock(j.dataDir)
	if err != nil {
		j.logger.Warn("job lanes not started: another server holds the run lock", "event", "jobs.not_started")
		return nil
	}
	c := clock.System()
	mark := services.NewMark(j.dataDir)
	e := services.NewJobEngine(j.repo, mark, c.Now, 30*time.Second)
	if j.gate != nil {
		e.SetIntegrations(j.gate)
		end := e.EndJobsOfIntegration
		if cal, mail := j.calendar, j.mail; cal != nil || mail != nil {
			// ADR 0017 :392-394: a revoke deletes the grant's sync.db rows after its
			// key files and its jobs, and stays pending if that fails. Without a
			// runner this hook is never set; the start sweep and the tick cover it.
			// Calendar and mail each remove only their own integration's rows.
			end = func(ctx context.Context, integration string) error {
				if err := e.EndJobsOfIntegration(ctx, integration); err != nil {
					return err
				}
				var err error
				if cal != nil {
					err = cal.PurgeIntegration(ctx, integration)
				}
				if mail != nil {
					err = errors.Join(err, mail.PurgeIntegration(ctx, integration))
				}
				return err
			}
		}
		j.gate.SetEndJobs(end)
	}
	var training services.TrainingSyncer
	if j.hevy {
		training = j.service
	}
	if err := services.RegisterReconcileKinds(e, training, j.loc); err != nil {
		lk.Close()
		return err
	}
	if j.calendar != nil {
		if err := services.RegisterCalendarKind(e, j.calendar); err != nil {
			lk.Close()
			return err
		}
	}
	if j.mail != nil {
		if err := services.RegisterMailKind(e, j.mail); err != nil {
			lk.Close()
			return err
		}
	}
	gate, err := services.StartCheck(ctx, j.repo, mark, c.Now(), j.fresh)
	if err != nil {
		lk.Close()
		return err
	}
	e.SetGate(gate)
	switch {
	case gate.Open && gate.Held:
		j.logger.Warn("jobs: restore found, open effect jobs held", "event", "jobs.held")
	case gate.Open:
		j.logger.Info("jobs: sends open", "event", "jobs.sends_open")
	default:
		j.logger.Warn("jobs: sends closed", "event", "jobs.sends_closed", "reason", gate.Reason)
	}
	r := services.NewJobRunner(e, nil)
	r.Loc = j.loc
	r.Start(ctx)
	j.runner, j.lock, j.engine = r, lk, e
	return nil
}

// close stops the lanes within five seconds and releases the run lock.
func (j *jobsRuntime) close() {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.runner != nil {
		if !j.runner.Close(5 * time.Second) {
			j.logger.Warn("job lanes did not stop in 5 s", "event", "jobs.close_timeout")
		}
	}
	if j.lock != nil {
		j.lock.Close()
		j.lock = nil
	}
}

// Gate is the page's view of the start check: closed with "not_started" until
// Start has run.
func (j *jobsRuntime) Gate() services.SendsGate {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.engine == nil {
		return services.SendsGate{Reason: "not_started"}
	}
	return j.engine.Gate()
}

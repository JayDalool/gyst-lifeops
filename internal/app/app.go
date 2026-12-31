package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/config"
	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/handlers"
	"lifeops-tracker/internal/healthcoach"
	"lifeops-tracker/internal/providers/hevy"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/sealbox"
	"lifeops-tracker/internal/services"
	"lifeops-tracker/internal/spendmeter"
	"lifeops-tracker/internal/tzdb"
)

// Config is the single configuration struct, built by config.Load. The alias
// keeps existing callers and tests compiling unchanged.
type Config = config.Config

type App struct {
	DB *sql.DB
	// syncDB is data/sync.db (GYST-270); nil when it could not be opened and the
	// calendar is off.
	syncDB  *sql.DB
	Handler http.Handler
	cancel  context.CancelFunc
	service *services.Service
	// background counts the goroutines New started; Close waits for them so
	// none is still using the database when it is closed.
	background *sync.WaitGroup
	// unlock releases the shared serving lock (GYST-201): while it is held,
	// `lifeops credentials rotate` refuses to run.
	unlock func()

	// The job engine (GYST-200). Built by New, started only by Start, which the
	// server calls after its listener is bound: no lane runs in a subcommand or
	// before the port is ours.
	jobs *jobsRuntime
}

func (a *App) Close() error {
	if a.cancel != nil {
		a.cancel()
	}
	a.jobs.close()
	if a.background != nil {
		a.background.Wait()
	}
	if a.unlock != nil {
		a.unlock()
	}
	if a.syncDB != nil {
		a.syncDB.Close()
	}
	return a.DB.Close()
}

func New(cfg Config) (*App, error) {
	// First of all (GYST-339): a production build with the dev switch set must
	// stop before the database file is created, a lock is taken or a loop runs.
	if err := refuseDevScripted(cfg); err != nil {
		return nil, err
	}
	// Resolve the timezone first: an invalid explicit GYST_TIMEZONE must stop
	// startup before the database is opened, created or migrated.
	location, err := clock.Load(cfg.Timezone)
	if err != nil {
		return nil, err
	}

	database, err := db.Open(cfg.DBPath)
	if err != nil {
		return nil, err
	}

	// Only a database this very start creates may begin without data/jobs.mark
	// (GYST-200 C3): a filled one copied or restored without it could have
	// sent already, so it waits for `lifeops jobs adopt`.
	freshDatabase := databaseIsEmpty(database)

	if err := db.Migrate(database, cfg.MigrationsDir); err != nil {
		database.Close()
		return nil, err
	}

	if cfg.LoadSeed {
		if err := db.SeedIfEmpty(database, cfg.SeedPath); err != nil {
			database.Close()
			return nil, err
		}
	}

	// The AI spend meter (GYST-199): every AI send reserves and settles one
	// ledger row here. Stale reservations are expired once at startup; a
	// failure is logged and never stops the app.
	spendClock := clock.System()
	spendClock.Loc = location
	spendLedger := spendmeter.NewLedger(database, spendClock)
	if err := spendLedger.ExpireStale(context.Background()); err != nil {
		// Fixed text only: the driver error can name tables and files.
		log.Printf("spend ledger: expire stale reservations at startup failed")
	}
	// Routes is nil in the plain build, which means the three real provider
	// routes; only a -tags browsercheck build returns loopback routes (GYST-305).
	spendMeter := &spendmeter.Meter{Ledger: spendLedger, Routes: spendmeter.BrowsercheckRoutes()}

	repo := repository.New(database)
	// Group projects that have no roadmap into the dashboard roadmap once, here,
	// so GET requests never have to (GYST-VN-028). Idempotent.
	if err := repo.AdoptOrphanProjects(); err != nil {
		database.Close()
		return nil, fmt.Errorf("adopt orphan projects: %w", err)
	}
	service := services.New(repo)
	// Set before any goroutine reads the clock.
	service.Loc = location
	service.Push = cfg.Push
	service.ProviderCreds = cfg.Providers
	service.BackupStatusPath = filepath.Join(filepath.Dir(cfg.DBPath), "backups", "last_run.json")
	log.Printf("Application timezone: %s (tzdb %s)", location, tzdb.Version())
	// Before any goroutine, handler or listener: a changed GYST_PASSWORD_HASH
	// must end every old session, and a failure here stops startup rather
	// than serve sessions the new password never approved.
	if revoked, changed, err := service.RevokeSessionsOnPasswordChange(cfg.PasswordHash); err != nil {
		database.Close()
		return nil, fmt.Errorf("revoke sessions on password change: %w", err)
	} else if changed {
		log.Printf("SECURITY: GYST_PASSWORD_HASH changed; session.revoked_all, %d sessions", revoked)
		if err := service.RecordAudit(context.Background(), repository.AuditEvent{
			ActorType: services.AuditActorSystem, ActorRef: "system:startup",
			Ingress: services.AuditIngressInternal, Action: services.AuditActionSessionRevokeAll,
			TargetRef: "account:owner", Outcome: services.AuditOutcomeSuccess,
			Detail: "credential-changed",
		}); err != nil {
			log.Printf("audit write failed: session.revoked_all")
		}
	}
	// The integration gate (GYST-201 K2): markers and gate rows are read before
	// any loop starts, so a restored older database can't bring a revoked
	// integration back. A failure stops startup rather than run ungated.
	credDir := filepath.Join(filepath.Dir(cfg.DBPath), "credentials")
	// A shared lock for the life of the server: a credential rotation takes the
	// same lock exclusively, so the two can never overlap (plan review C5).
	unlock, lerr := sealbox.LockFile(filepath.Join(filepath.Dir(cfg.DBPath), "lifeops.serving.lock"), false)
	if lerr != nil {
		database.Close()
		return nil, fmt.Errorf("serving lock: %w", lerr)
	}
	credStore := &services.CredentialStore{Repo: repo, Dir: credDir, Now: service.Now}
	gate, err := services.NewIntegrations(repo, credStore, services.GatedIntegrations...)
	if err != nil {
		database.Close()
		return nil, fmt.Errorf("integration gate: %w", err)
	}
	gate.Now = service.Now
	gate.Actor = repository.AuditEvent{ActorType: services.AuditActorHuman, ActorRef: "owner", Ingress: services.AuditIngressInternal}
	if _, err := gate.Start(context.Background()); err != nil {
		database.Close()
		return nil, fmt.Errorf("integration gate start: %w", err)
	}
	service.Gate = gate
	// Every AI send passes the meter, so the gate sits there, before 199's
	// reservation (GYST-201 K2b).
	spendMeter.Gate = gate
	// K5: a key saved by an older binary moves into the store before any loop
	// can ask for it. A failure leaves the old columns as they were.
	if err := service.MoveAIKey(context.Background()); err != nil {
		slog.Warn("ai key move did not finish", slog.String("code", "ai_key_move"))
	}
	pushContext, cancelPush := context.WithCancel(context.Background())
	// pushContext is cancelled by Close and drives every background loop.
	var background sync.WaitGroup
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	jobs := &jobsRuntime{repo: repo, service: service, dataDir: filepath.Dir(cfg.DBPath), loc: location, fresh: freshDatabase, hevy: cfg.HevyAPIKey != "", logger: logger, gate: gate}
	spawn := func(name string, run func(context.Context)) {
		if onSpawn != nil {
			onSpawn(name)
		}
		startLoop(pushContext, &background, logger, name, run)
	}
	spawn("push", service.RunPushScheduler)
	// An unfinished revoke (marker, key files or the end of its jobs) is tried
	// again every 5 s (GYST-201 K2, K4).
	spawn("integrations", gate.RunRetry)
	// Synchronous, before the loop: it cannot race Close.
	service.SweepSessionsAtStart()
	spawn("sessions", service.RunSessionSweeper)
	// GYST-202 R0: the counter ticks before the first prune reads it, and once
	// more as the app stops (the loop's last act, before Close closes the database).
	service.RunClock = repo.NewRunClock(nil)
	service.RunClockAtStart(pushContext)
	spawn("run-clock", service.RunRunClockLoop)
	service.PruneAuditAtStart(pushContext)
	spawn("audit", service.RunAuditPruneLoop)
	if cfg.HevyAPIKey != "" {
		hevyKey := cfg.HevyAPIKey
		hevyHTTP, herr := services.NewScopedClient(gate, services.HevyProfile(), func(context.Context) (sealbox.Secret, error) {
			return sealbox.NewSecret([]byte(hevyKey)), nil
		}, nil)
		if herr != nil {
			cancelPush()
			database.Close()
			return nil, fmt.Errorf("hevy client: %w", herr)
		}
		hevyHTTP.Timeout = 20 * time.Second
		service.Training = &services.TrainingSync{Provider: hevy.NewScoped(hevyHTTP)}
		spawn("training", service.RunTrainingSync)
	}
	// GYST-291: the registry is validated at every start, with or without a base
	// URL; without one, Connect is refused and the card shows no button. The
	// connector is built before handlers.New (GYST-325): the Zoho send transport
	// sits on it, and the approvals engine registers the mail kind only if
	// MailSender is set by then.
	oauth, oerr := services.NewOAuthConnector(service, cfg.OAuthBaseURL, cfg.ZohoRegion)
	if oerr != nil {
		cancelPush()
		database.Close()
		return nil, fmt.Errorf("oauth registry: %w", oerr)
	}
	oauth.Logger = logger
	// The send engine (GYST-322, GYST-325): the process start and the key file for
	// the new-address cap are set before handlers.New builds the approvals engine.
	// The transport is the Zoho Mail API on the company mailbox's saved sign-in
	// (Next stays nil: Go's verified TLS with the system roots). The gate stays
	// closed until Settings sets "Ask every time" on the company account.
	service.MailProcessStart = service.Now()
	service.MailMACKeyPath = filepath.Join(filepath.Dir(cfg.DBPath), "mail_send_mac.key")
	zohoSend := services.NewZohoMailSender(oauth)
	service.MailSender, service.MailGate = zohoSend, zohoSend.Allowed
	webHandler := handlers.New(service, cfg.TemplateDir)
	if service.MailSender != nil {
		spawn("mail-send", service.RunMailWorker)
	}
	webHandler.OAuth = oauth
	// GYST-270: the Secretary's calendar copy lives in data/sync.db (ADR 0002). A
	// file that will not open never stops the start: the calendar stays off.
	syncDB, calendar, mail := openSync(cfg, oauth, logger)
	if mail != nil {
		jobs.mail = mail
		webHandler.Mail = mail
		// The same start sweep as the calendar's: a revoked grant's count or an
		// account that is gone is removed before any request.
		if err := mail.Sweep(context.Background()); err != nil {
			logger.Warn("zoho mail sweep failed", "code", "sweep")
		}
		// GYST-323: the scripted build has no account, so the real tick would only
		// sweep the fixture rows (a ref with no account row) away every 3 minutes.
		if !cfg.DevScriptedOn() {
			spawn("zoho_mail", mail.RunTick)
		}
	}
	if calendar != nil {
		jobs.calendar = calendar
		webHandler.Calendar = calendar
		// Before any request: rows of a revoked grant or of an account that is gone
		// (a restore, a purge that failed) are removed now, with or without a job
		// runner, then on every tick.
		if err := calendar.Sweep(context.Background()); err != nil {
			logger.Warn("calendar sweep failed", "code", "sweep")
		}
		spawn("calendar", calendar.RunTick)
	}
	webHandler.AllowPublicFeeds = cfg.AllowPublicFeeds
	webHandler.Jobs = jobs // the admin page reads the gate; before Start it says the runner has not started
	webHandler.HealthSyncToken = cfg.HealthSyncToken
	webHandler.N8NEventToken = cfg.N8NEventToken
	webHandler.N8NWorkflows = cfg.N8NWorkflows
	webHandler.N8NURL = cfg.N8NURL
	webHandler.Auth = services.AuthConfig{PasswordHash: cfg.PasswordHash}
	webHandler.AuthDisabled = cfg.AuthDisabled
	webHandler.RecoveryHosts = cfg.RecoveryHosts()
	webHandler.LabVoice = cfg.LabVoice
	webHandler.Meter = spendMeter
	webHandler.Ledger = spendLedger
	webHandler.AIEnvChatModel, webHandler.AIEnvPhotoModel = cfg.HealthAI.Model, cfg.HealthAI.VisionModel
	webHandler.Coach = healthCoachProvider(cfg.HealthAI, spendMeter)
	// GYST-339: in a -tags devscripted build with the switch on, the Secretary
	// gets the scripted meter and the shared one refuses every send. A no-op in
	// a plain build.
	if err := wireDevScripted(cfg, webHandler, spendMeter, spendLedger, gate, syncDB); err != nil {
		cancelPush()
		unlock()
		database.Close()
		return nil, err
	}
	// The Secretary's key while the environment manages AI (GYST-256 R5): the
	// Anthropic key only, never the OpenAI one, whichever provider Coach uses.
	webHandler.AIEnvAnthropicKey = cfg.HealthAI.AnthropicKey
	// The 365-day prune of the Secretary's chat (c7).
	// The first look only sets the mark; it runs here, not in the goroutine, so it
	// cannot race a caller that swaps the service clock right after New (GYST-256).
	webHandler.Assistant.Prune()
	spawn("assistant-prune", webHandler.Assistant.RunPrune)
	// The environment wins over Settings (GYST-169): when it names a provider
	// or holds a provider key, saved settings are ignored and the form is off.
	webHandler.AIEnvManaged = cfg.HealthAI.EnvManaged()
	service.AIKeyPath = filepath.Join(filepath.Dir(cfg.DBPath), "ai_settings.key")
	webHandler.Logger = logger
	webHandler.LogAutomationConfig()

	if cfg.AuthDisabled {
		log.Println("=======================================================")
		log.Println("SECURITY: GYST_AUTH_DISABLED is set.")
		log.Println("Pages are answered only on the recovery address (" + cfg.RecoveryAddr + "); there, anyone who can reach it can read and change all data.")
		log.Println("The normal address refuses everything but the health, automation and calendar-feed routes.")
		log.Println("Unset it as soon as you can sign in again.")
		log.Println("=======================================================")
	} else if cfg.PasswordHash == "" {
		log.Println("SECURITY: GYST_PASSWORD_HASH is not set; nobody can sign in.")
		log.Println("Generate one with: go run ./cmd/passwordhash")
	}

	mux := http.NewServeMux()
	// GYST-171: a file whose ?v= is the pin its pages link may be kept by a
	// browser; every other /static answer is unchanged (static_cache.go).
	pins, perr := loadAssetPins(cfg.StaticDir)
	if perr != nil {
		// An unreadable ledger only costs the long header: every file keeps today's.
		slog.Warn("asset pins did not load", slog.String("code", "asset_pins"))
		pins = &assetPins{linked: map[string]string{}}
	}
	mux.Handle("/static/", pins.wrap(http.StripPrefix("/static/", http.FileServer(http.Dir(cfg.StaticDir)))))
	// The VX-1 lab's files (GYST-293) live outside the /static/ file root
	// (web/lab_static), so no spelling of a /static/ path can reach them. Only
	// this handler serves them: 404 unless GYST_LAB_VOICE=1, then no-store so the
	// HTTP cache and the service worker (which skips no-store) never hold 47 MB.
	// vosk keeps its own copy of the model in IndexedDB.
	mux.Handle("/static/lab/", labStatic(cfg.LabVoice, filepath.Join(filepath.Dir(cfg.StaticDir), "lab_static")))
	mux.HandleFunc("/manifest.webmanifest", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/manifest+json")
		http.ServeFile(w, r, filepath.Join(cfg.StaticDir, "manifest.webmanifest"))
	})
	mux.HandleFunc("/service-worker.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFile(w, r, filepath.Join(cfg.StaticDir, "service-worker.js"))
	})
	// Browsers auto-request /favicon.ico at the root; serve the themed SVG mark
	// there so it resolves (and isn't swallowed by the "/" web handler as a 404).
	faviconPath := filepath.Join(cfg.StaticDir, "favicon.svg")
	mux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		http.ServeFile(w, r, faviconPath)
	})
	// Liveness probe: unauthenticated by design, exact path only. Other
	// spellings (/healthz/, /HEALTHZ) fall through to the session middleware.
	mux.Handle("/healthz", healthzHandler(database))
	// Everything the mux has not already claimed goes through session
	// enforcement. Static assets, the manifest, the service worker and the
	// favicon are matched above and so stay reachable while signed out.
	mux.Handle("/", handlers.RequestLog(logger, webHandler.Authenticated()))

	return &App{DB: database, Handler: handlers.SecurityHeaders(handlers.PrivateResponses(panicGuard(logger, mux))), cancel: cancelPush, service: service, background: &background, unlock: unlock, jobs: jobs, syncDB: syncDB}, nil
}

// openSync opens data/sync.db once and builds the calendar sync (GYST-270) and
// the Zoho mail sync (GYST-308) on it, with the one account hook that fans out to
// both, so a Disconnect or reconnect purges each one's rows. It returns nil
// syncers (calendar and mail off) when the file cannot be opened even after the
// move-aside of a broken one; the one log line holds no path or error text.
func openSync(cfg Config, oauth *services.OAuthConnector, logger *slog.Logger) (*sql.DB, *services.CalendarSyncer, *services.ZohoMailSyncer) {
	migrations := cfg.SyncMigrationsDir
	if migrations == "" {
		migrations = filepath.Join(filepath.Dir(cfg.MigrationsDir), "migrations_sync")
	}
	syncDB, err := db.OpenSync(filepath.Join(filepath.Dir(cfg.DBPath), "sync.db"), migrations)
	if err != nil {
		logger.Warn("calendar store unavailable; calendar is off", "event", "calendar.store_unavailable")
		return nil, nil, nil
	}
	calendar := services.NewCalendarSyncer(oauth, repository.NewCalendarStore(syncDB))
	mail := services.NewZohoMailSyncer(oauth, repository.NewMailStore(syncDB))
	// One hook slot on the connector, so the two syncers share it. Each ignores a
	// grant that is not its own; both run, and the errors are joined, so a failed
	// calendar purge never skips the mail purge.
	oauth.SetAccountHook(func(ctx context.Context, grant, ref, event string) error {
		return errors.Join(calendar.OnAccount(ctx, grant, ref, event), mail.OnAccount(ctx, grant, ref, event))
	})
	return syncDB, calendar, mail
}

// labStatic serves /static/lab/* from labDir when the lab is on, and is a plain
// 404 when it is off.
func labStatic(on bool, labDir string) http.Handler {
	files := http.StripPrefix("/static/lab/", http.FileServer(http.Dir(labDir)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !on {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		files.ServeHTTP(w, r)
	})
}

// panicGuard is the outer panic guard of every route (GYST-218). It is a variable only so the tests can
// build the same chain without it and compare the bytes of normal answers.
var panicGuard = handlers.PanicGuard

// onSpawn is a test seam (GYST-323): it records each background loop New starts,
// so a test can prove a plain build still starts the real mail sync loop and a
// scripted one does not. Nil in production.
var onSpawn func(name string)

// HealthAIConfig is the Health Coach part of Config.
type HealthAIConfig = config.HealthAI

// healthCoachProvider returns nil (Coach disabled) unless a supported provider
// and its key are both set. Each provider only ever uses its own key.
func healthCoachProvider(c HealthAIConfig, meter http.RoundTripper) healthcoach.Provider {
	switch strings.ToLower(strings.TrimSpace(c.Provider)) {
	case "anthropic":
		if c.AnthropicKey != "" {
			log.Printf("Health Coach: provider anthropic enabled")
			return healthcoach.NewAnthropic(c.AnthropicKey, c.Model, meter).WithPhotoModel(c.VisionModel)
		}
		log.Printf("Health Coach: disabled (ANTHROPIC_API_KEY not set)")
	case "openai":
		if c.OpenAIKey != "" {
			log.Printf("Health Coach: provider openai enabled")
			return healthcoach.NewOpenAI(c.OpenAIKey, c.Model, meter).WithVisionModel(c.VisionModel)
		}
		log.Printf("Health Coach: disabled (OPENAI_API_KEY not set)")
	case "":
	default:
		log.Printf("Health Coach: disabled (unknown HEALTH_AI_PROVIDER)")
	}
	return nil
}

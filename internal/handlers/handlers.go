package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"lifeops-tracker/internal/approvals"
	"lifeops-tracker/internal/assistant"
	"lifeops-tracker/internal/authlimit"
	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/healthcoach"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
	"lifeops-tracker/internal/services/providers"
	"lifeops-tracker/internal/spendmeter"
	"lifeops-tracker/internal/xp"
)

// MailSource is the stored mail the Secretary and the Settings mail card use.
// *services.ZohoMailSyncer is the real one. It is an interface only so the
// dev-only scripted build (-tags devscripted, GYST-323) can stand a synthetic
// source in its place for a user check with no sign-in; a normal build never
// has any other implementation.
type MailSource interface {
	Connected(ctx context.Context) bool
	MailSwitch(ctx context.Context) bool
	SetMailSwitch(ctx context.Context, on bool) error
	Stored(ctx context.Context) (repository.MailCount, bool, error)
	StoredHeaders(ctx context.Context, limit int, unreadOnly bool) ([]repository.MailHeader, time.Time, bool, error)
}

type Handler struct {
	Service *services.Service
	// pictures are the optional photo readers behind the food tile (GYST-242).
	pictures pictureSources
	// OAuth is the Google and Zoho connect flow (GYST-291). Nil in tests that
	// don't use it and when GYST_OAUTH_BASE_URL is unset: Connect is then off.
	OAuth *services.OAuthConnector
	// Calendar is the stored copy of the primary Google calendar (GYST-270). Nil
	// when data/sync.db is not open: the Secretary then says "not connected".
	Calendar *services.CalendarSyncer
	// Mail is the stored unread count of the company Zoho mailbox (GYST-308). Nil
	// when data/sync.db is not open: the brief then says mail is not connected.
	Mail        MailSource
	TemplateDir string
	// AllowPublicFeeds gates the plain .ics feed routes (session required). Off by
	// default (production-safe); the tokenized /calendar/feed/{token} routes are
	// unaffected. Enable in local/dev via ALLOW_PUBLIC_CALENDAR_FEEDS=true.
	AllowPublicFeeds bool
	HealthSyncToken  string // Server-only Health API secret; never rendered.
	// N8NEventToken is the bearer for POST /api/automation/events (GYST-VN-110);
	// never rendered or logged. N8NWorkflows is the registered id:name list.
	// N8NURL is the n8n address, carried for later display; unused here.
	N8NEventToken string
	N8NWorkflows  string
	N8NURL        string
	// automationLimit caps accepted events per minute.
	automationLimit automationLimiter
	// Jobs reports whether external sends are open (GYST-200 J5). Nil means the
	// job runner has not started; the page says so.
	Jobs JobsGate
	// Auth holds the password hash used to sign in. Never rendered or logged.
	Auth services.AuthConfig
	// AuthDisabled is an emergency escape hatch for a lockout. It serves pages
	// unauthenticated only on the recovery listener (GYST-230) and logs loudly
	// on each request; never leave it on.
	AuthDisabled bool
	// RecoveryHosts are extra Host names the recovery listener accepts besides
	// the loopback names (the Tailscale address). Never read from a header.
	RecoveryHosts []string
	// LabVoice turns the VX-1 lab page /lab/voice on (GYST_LAB_VOICE=1, GYST-293).
	// Off, the route is a 404 like any unknown path.
	LabVoice bool
	// loginLimiter throttles failed sign-ins (GYST-VN-006). It is built in New.
	// A nil limiter makes POST /login fail closed rather than run unthrottled.
	loginLimiter *authlimit.Limiter
	// throttleAudit limits throttled-refusal audit rows (GYST-VN-007).
	throttleAudit *throttleAuditGate
	// Logger receives auth events (GYST-VN-015). Nil means slog.Default().
	Logger *slog.Logger
	// Coach answers Health questions (Issue #64). Nil means no AI provider is
	// configured: the Coach page shows that state and the rest of Health works.
	Coach healthcoach.Provider
	// Meter is the spend-guarded transport every dynamic AI provider sends
	// through (GYST-199). Nil means spendmeter.Unwired, which refuses every call.
	Meter http.RoundTripper
	// Ledger is the spend ledger the Settings card and the Coach warning read
	// (GYST-199). Nil hides the card.
	Ledger *spendmeter.Ledger
	// AIEnvChatModel and AIEnvPhotoModel are the models the environment names,
	// so Settings can say when Opus is on and from where.
	AIEnvChatModel, AIEnvPhotoModel string
	// AIEnvManaged is true when the server environment configures the AI
	// provider (HEALTH_AI_PROVIDER or a provider key). The environment then
	// takes precedence: the Settings form is disabled and saved settings are
	// ignored (GYST-169).
	AIEnvManaged bool
	coachLimit   coachLimiter
	// photoLimit guards photo analysis separately from the Coach (#217).
	photoLimit coachLimiter
	// camera holds the one-time nonces of photo reviews (#211).
	camera     cameraStore
	coachMu    sync.Mutex
	coachCfg   services.AIConfig
	coachBuilt healthcoach.Provider
	// appRegistry loads the Apps registry (GYST-101). Nil means the embedded
	// registry; tests inject fixtures.
	appRegistry func() ([]services.App, error)
	// Assistant runs the Secretary's questions (GYST-256). New builds it on the
	// repository, so every Handler has one; app.go runs its prune loop.
	Assistant *assistant.Service
	// Approvals is the Confirm step for what the Secretary proposes (GYST-269).
	Approvals *approvals.Service
	// AIEnvAnthropicKey is ANTHROPIC_API_KEY, used by the Secretary only while the
	// environment manages AI (R5). Never rendered or logged.
	AIEnvAnthropicKey string
	// SecretaryProvider replaces the built provider; tests inject a fake behind
	// the real meter here, as Coach does.
	SecretaryProvider assistant.Provider
	secretaryMu       sync.Mutex
	secretaryKey      string
	secretaryBuilt    assistant.Provider
}

type TodayData struct {
	ChecklistOnly  bool
	Now            services.NowSet
	Greeting       string
	HealthSnapshot TodayHealthSnapshot
	Page           string
	Today          string
	Progress       int
	ShipStats      models.ShipStats
	Mission        models.DailyMissionData
	Pending        []models.TaskOccurrence
	Completed      []models.TaskOccurrence
	Skipped        []models.TaskOccurrence
	OverdueTasks   []models.OverdueTask
	RemindersToday []models.ReminderView
	Learning       models.TodayLearning
	Prayer         PrayerTodayData
}

type PrayerTodayData struct {
	Schedule    models.PrayerSchedule
	Next        models.NextPrayer
	NextAt      string
	CurrentName string
	Config      models.PrayerConfig
}

type TaskListData struct {
	Page  string
	Today string
	Tasks []models.Task
	// OccurrenceDates is the date each task's Complete and Skip post: the
	// current occurrence for a repeating task (GYST-133).
	OccurrenceDates map[int64]string
	// StatusFilter is the ?status= view filter: pending | completed | skipped |
	// overdue | all. Presentation-only; "overdue" means a pending one-time task
	// with a past due date. Repeating tasks are never overdue.
	StatusFilter string
}

type TaskFormData struct {
	Page   string
	Today  string
	Title  string
	Action string
	Task   models.Task
}

type TaskDetailData struct {
	Page string
	Task models.Task
	// OccurrenceDate is the date Complete and Skip post (GYST-133).
	OccurrenceDate string
	Checklist      []models.TaskChecklistItem
	ShipStats      models.ShipStats
	ExternalLinks  []models.ExternalLink
}

type PlanImportData struct {
	Page        string
	Markdown    string
	Template    string
	Plan        models.AIPlan
	Preview     bool
	Destination string
	TargetID    int64
	Projects    []models.ProjectWithProgress
	Tasks       []models.Task
}

type MonthlyData struct {
	Page      string
	MonthName string
	Progress  int
	Chart     models.ChartData
	Items     []models.TaskOccurrence
}

type ProjectListData struct {
	Page              string
	ShipStats         models.ShipStats
	ShipRoute         models.RocketRoute
	Tree              models.ProjectTree
	Unlocked          bool
	Roadmaps          []models.Roadmap
	SelectedRoadmapID int64
	SelectedRoadmap   models.Roadmap
	RoadmapNames      map[int64]string
	StatusFilter      string
	// All-roadmaps view: projects grouped into a section per roadmap.
	Grouped       bool
	Groups        []RoadmapGroup
	AnyProjects   bool
	OpenAllGroups bool
}

// RoadmapGroup is one roadmap's section on the all-roadmaps Projects view: its
// metadata plus its own (top-level-only, subprojects-nested) project tree.
type RoadmapGroup struct {
	Roadmap models.Roadmap
	Tree    models.ProjectTree
	Count   int // top-level trips (Main + Upcoming)
}

// sortRoadmapGroups orders sections: featured first, then priority DESC, then
// most-recently-updated, then name ASC.
func sortRoadmapGroups(groups []RoadmapGroup) {
	sort.SliceStable(groups, func(i, j int) bool {
		a, b := groups[i].Roadmap, groups[j].Roadmap
		if a.Featured != b.Featured {
			return a.Featured
		}
		if a.Priority != b.Priority {
			return a.Priority > b.Priority
		}
		if a.UpdatedAt != b.UpdatedAt {
			return a.UpdatedAt > b.UpdatedAt
		}
		return a.Name < b.Name
	})
}

// projectsRoute builds the rocket-route nodes (trips) from main projects.
func projectsRoute(title string, mains []models.ProjectWithProgress) models.RocketRoute {
	nodes := make([]models.RouteNode, 0, len(mains))
	for _, project := range mains {
		nodes = append(nodes, models.RouteNode{
			Name:  project.Project.Name,
			URL:   fmt.Sprintf("/projects/%d", project.Project.ID),
			State: models.RouteState(project.Project.Status, project.Progress),
		})
	}
	return services.BuildRocketRoute("deck", title, "galaxy", nodes)
}

type ProjectFormData struct {
	Page     string
	Today    string
	Title    string
	Action   string
	Project  models.Project
	Projects []models.ProjectWithProgress
	Roadmaps []models.Roadmap
	// Error is a fixed-text banner for a refused save; ExcludeParents holds the
	// project's own sub-projects, which the Parent picker must not offer.
	Error          *UIBanner
	ExcludeParents map[int64]bool
	// Linked* hold the project's current parent, dependency and roadmap when
	// they are archived (so absent from the lists above): the form offers them
	// as the selected option, so saving does not silently clear the link.
	LinkedParent    *models.Project
	LinkedDependsOn *models.Project
	LinkedRoadmap   *models.Roadmap
	// DefaultRoadmap is the active dashboard roadmap that an unassigned project
	// is saved into (GYST-076); nil when none exists. SelectedRoadmapID is the
	// one option the form preselects: the project's roadmap when it is offered,
	// else the default, else 0 (Unassigned).
	DefaultRoadmap    *models.Roadmap
	SelectedRoadmapID int64
}

type ProjectDetailData struct {
	Page             string
	Project          models.ProjectWithProgress
	Items            []models.ProjectItem
	Stops            []models.ProjectWithProgress
	Route            models.RocketRoute
	Roadmap          models.Roadmap
	HasRoadmap       bool
	Parent           models.Project
	HasParent        bool
	NextDestinations []models.Project
	ExternalLinks    []models.ExternalLink
	ItemLinks        map[int64][]models.ExternalLink
}

type GoalListData struct {
	Page      string
	Goals     []models.GoalWithProgress
	Completed []models.GoalWithProgress
	Chart     models.ChartData
}

type GoalFormData struct {
	Page   string
	Today  string
	Title  string
	Action string
	Goal   models.Goal
	IsEdit bool
	Error  string
}

type GoalDetailData struct {
	Page          string
	Today         string
	Goal          models.GoalWithProgress
	Entries       []models.GoalProgressEntry
	HistoryLabels []string
	HistoryValues []int
}

type RemindersData struct {
	Page             string
	Today            string
	RemindersToday   []models.ReminderView
	OverdueReminders []models.ReminderView
}

type AnalyticsData struct {
	Page      string
	Dashboard models.DashboardData
}

type HealthData struct {
	Page        string
	HealthGoals []models.GoalWithProgress
	HealthTasks []models.Task
	Mission     models.DailyMissionData
	BodyRhythm  models.ChartData
	// Today carries real observations. Absent metrics render as "No data";
	// nothing here is projected or synthesized.
	Today HealthTodayView
	// Health v3 (#53).
	HealthTab string
	Weight    healthWeightView
	Checklist []healthChecklistRow
	// Today redesign (#70).
	ChecklistDone int
	Nudge         *HealthNudge
	// Water (#60).
	Water healthWaterView
}

type ArchiveData struct {
	Page     string
	Tasks    []models.Task
	Projects []models.ProjectWithProgress
	Goals    []models.GoalWithProgress
}

type SettingsData struct {
	Page          string
	CalendarToken string
	BaseURL       string
	Prayer        models.PrayerConfig
	AI            aiSettingsData
	Backup        backupView
	Spend         spendView
	Secretary     secretaryCard
	Integrations  integrationsCard
	Jobs          jobsRow
	RunClock      runClockRow
}

// runClockRow is the Data card's running-time line (GYST-202 B12). The audit
// prune deletes by this counter, so a counter that stands still or can't be
// read must show here: otherwise deletion only fails late and silently.
type runClockRow struct {
	Known   bool
	Counted string // e.g. "12 days, 3 hours"
	Moved   string // local date and time it last grew; empty if not since this start
	Stuck   bool   // no growth for a day of running time
}

func (h *Handler) runClockRow() runClockRow {
	if h.Service == nil {
		return runClockRow{}
	}
	st := h.Service.RunClock.Status()
	if !st.Known {
		return runClockRow{}
	}
	v := runClockRow{Known: true, Counted: countedText(st.Seconds), Stuck: st.Stuck}
	if st.Moved {
		v.Moved = h.appClock().InLocal(h.Service.Now().Add(-st.SinceMove)).Format("Jan 2, 2006, 3:04 PM")
	}
	return v
}

// countedText gives the two largest units, so the line stays short.
func countedText(sec int64) string {
	unit := func(n int64, word string) string {
		if n == 1 {
			return "1 " + word
		}
		return strconv.FormatInt(n, 10) + " " + word + "s"
	}
	days, hours, minutes := sec/86400, sec%86400/3600, sec%3600/60
	switch {
	case days > 0:
		return unit(days, "day") + ", " + unit(hours, "hour")
	case hours > 0:
		return unit(hours, "hour") + ", " + unit(minutes, "minute")
	default:
		return unit(minutes, "minute")
	}
}

// backupView is the Data card's backup line (GYST-184). It holds fixed words
// and a local time only: no path, file name, size or raw error.
type backupView struct {
	Known  bool
	When   string // local date and time of the last run; empty when unknown
	Result string // "OK", "Failed" or "Unknown"
	Late   bool
}

// backupView reads the status file through the same reader and limits as
// Attention. Any read problem is Unknown, never healthy, and its error text is
// dropped here so it cannot reach the page or a log.
func (h *Handler) backupView() backupView {
	if h.Service == nil {
		return backupView{Result: "Unknown"}
	}
	st, err := h.Service.ReadBackupStatus(h.Service.Now())
	if err != nil {
		return backupView{Result: "Unknown"}
	}
	v := backupView{
		Known: true,
		When:  h.appClock().InLocal(st.FinishedAt).Format("Jan 2, 2006, 3:04 PM"),
		Late:  st.Age != services.BackupAgeFresh,
	}
	if st.Result == services.BackupResultOK {
		v.Result = "OK"
	} else {
		v.Result = "Failed"
	}
	return v
}

type RoadmapFormData struct {
	Page    string
	Title   string
	Action  string
	Roadmap models.Roadmap
	IsEdit  bool
}

func New(service *services.Service, templateDir string) *Handler {
	appr := newApprovals(service)
	asst := assistant.New(service.Repo, func() time.Time { return service.Now() })
	asst.Approvals = appr
	return &Handler{
		Service:       service,
		TemplateDir:   templateDir,
		loginLimiter:  authlimit.New(clock.System().Now, authlimit.DefaultPolicy),
		throttleAudit: newThrottleAuditGate(throttleAuditMaxKeys),
		Assistant:     asst,
		Approvals:     appr,
	}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.Trim(r.URL.Path, "/")
	if path == "" {
		h.today(w, r)
		return
	}

	segments := strings.Split(path, "/")
	switch segments[0] {
	case "dashboard":
		http.Redirect(w, r, "/today", http.StatusPermanentRedirect)
	case "checklist":
		if len(segments) != 1 {
			notFound(w, r)
			return
		}
		h.today(w, r)
	case "integrations":
		// GET /integrations/{google|zoho}/callback: the provider's return
		// (GYST-291). Behind the session guard like every route but the exempt list.
		if len(segments) == 3 && segments[2] == "callback" && (segments[1] == "google" || segments[1] == "zoho") {
			h.oauthCallback(w, r, segments[1])
			return
		}
		notFound(w, r)
	case "today":
		h.today(w, r)
	case "galaxy":
		if len(segments) == 2 && segments[1] == "data" {
			h.galaxyData(w, r)
		} else {
			h.galaxy(w, r)
		}
	case "lab":
		h.lab(w, r)
	case "more":
		h.more(w, r)
	case "apps":
		h.apps(w, r)
	case "monthly":
		h.monthly(w, r)
	case "tasks":
		h.tasks(w, r, segments)
	case "projects":
		h.projects(w, r, segments)
	case "goals":
		h.goals(w, r, segments)
	case "reminders":
		h.reminders(w, r)
	case "analytics":
		h.analytics(w, r)
	case "login":
		h.login(w, r)
	case "logout":
		h.logout(w, r)
	case "health":
		if len(segments) == 1 {
			h.health(w, r)
		} else if len(segments) == 2 && segments[1] == "progress" {
			h.healthProgress(w, r)
		} else if len(segments) == 2 && segments[1] == "water" {
			h.healthWater(w, r)
		} else if len(segments) == 3 && segments[1] == "water" && segments[2] == "undo" {
			h.healthWaterUndo(w, r)
		} else if len(segments) == 2 && segments[1] == "weight" {
			h.healthWeight(w, r)
		} else if len(segments) == 4 && segments[1] == "weight" && segments[3] == "undo" {
			h.healthWeightUndo(w, r, segments[2])
		} else if len(segments) == 3 && segments[1] == "training" && segments[2] == "sync" {
			h.trainingSync(w, r)
		} else if len(segments) == 2 && segments[1] == "training" {
			h.training(w, r)
		} else if len(segments) == 4 && segments[1] == "nutrition" && segments[2] == "photo" && segments[3] == "analyze" {
			h.healthFoodPhotoAnalyze(w, r)
		} else if len(segments) == 4 && segments[1] == "nutrition" && segments[2] == "photo" && segments[3] == "confirm" {
			h.healthFoodPhotoConfirm(w, r)
		} else if len(segments) == 4 && segments[1] == "nutrition" && segments[2] == "photo" && segments[3] == "foods" {
			h.healthFoodPhotoFoods(w, r)
		} else if len(segments) == 2 && segments[1] == "nutrition" {
			h.nutrition(w, r)
		} else if len(segments) >= 3 && len(segments) <= 5 && segments[1] == "nutrition" && segments[2] == "items" {
			h.nutritionItems(w, r, segments[3:])
		} else if len(segments) == 2 && segments[1] == "plan" {
			h.healthPlan(w, r)
		} else if len(segments) == 3 && segments[1] == "plan" && segments[2] == "reference" {
			h.healthReferenceAdd(w, r)
		} else if len(segments) == 5 && segments[1] == "plan" && segments[2] == "reference" && segments[4] == "archive" {
			h.healthReferenceArchive(w, r, segments[3])
		} else if len(segments) == 2 && segments[1] == "more" {
			h.healthMore(w, r)
		} else if len(segments) == 2 && segments[1] == "checklist" {
			h.healthChecklist(w, r)
		} else if len(segments) == 4 && segments[1] == "checklist" {
			h.healthChecklistItemAction(w, r, segments[2], segments[3])
		} else if len(segments) == 2 && segments[1] == "coach" {
			h.healthCoach(w, r)
		} else if len(segments) == 3 && segments[1] == "coach" && segments[2] == "clear" {
			h.healthCoachClear(w, r)
		} else if len(segments) == 2 && segments[1] == "profile" {
			h.healthProfile(w, r)
		} else if len(segments) == 2 && segments[1] == "foods" {
			h.healthFoods(w, r)
		} else if len(segments) == 3 && segments[1] == "foods" {
			h.healthFood(w, r, segments[2])
		} else if len(segments) == 4 && segments[1] == "foods" && segments[2] == "saved" {
			h.healthSavedFood(w, r, segments[3])
		} else {
			notFound(w, r)
		}
	case "roadmap":
		h.roadmap(w, r, segments)
	case "roadmaps":
		h.roadmaps(w, r, segments)
	case "courses":
		h.courses(w, r, segments)
	case "learn":
		// Alias of the course list (GYST-073); /courses stays valid.
		if len(segments) != 1 {
			notFound(w, r)
			return
		}
		h.courseList(w, r)
	case "calendar.ics":
		h.allCalendarICS(w, r)
	case "calendar":
		h.calendarFeed(w, r, segments)
	case "archive":
		h.archive(w, r)
	case "assistant":
		if len(segments) == 1 {
			h.assistantPage(w, r)
		} else if len(segments) == 2 && segments[1] == "clear" {
			h.assistantClear(w, r)
		} else {
			notFound(w, r)
		}
	case "approvals":
		h.approvalAction(w, r, segments)
	case "settings":
		h.settings(w, r, segments)
	case "trackers":
		h.trackers(w, r, segments)
	case "external-links":
		h.externalLinks(w, r, segments)
	case "plan-import":
		h.planImport(w, r)
	case "api":
		if len(segments) >= 2 && segments[1] == "health" {
			h.healthAPI(w, r, segments)
		} else if len(segments) >= 2 && segments[1] == "automation" {
			h.automationAPI(w, r, segments)
		} else if len(segments) == 2 && segments[1] == "search" {
			h.searchAPI(w, r)
		} else {
			h.pushAPI(w, r, segments)
		}
	default:
		notFound(w, r)
	}
}

func (h *Handler) pushAPI(w http.ResponseWriter, r *http.Request, segments []string) {
	if len(segments) != 3 || segments[1] != "push" {
		notFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	switch segments[2] {
	case "vapid-key":
		if r.Method != http.MethodGet {
			methodNotAllowed(w)
			return
		}
		key := h.Service.PushPublicKey()
		if key == "" {
			http.Error(w, `{"error":"push is not configured"}`, http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"publicKey": key})
	case "subscribe":
		if r.Method != http.MethodPost && r.Method != http.MethodDelete {
			methodNotAllowed(w)
			return
		}
		var input struct {
			Endpoint string `json:"endpoint"`
			Keys     struct {
				P256DH string `json:"p256dh"`
				Auth   string `json:"auth"`
			} `json:"keys"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&input); err != nil {
			http.Error(w, `{"error":"invalid subscription"}`, http.StatusBadRequest)
			return
		}
		if !strings.HasPrefix(input.Endpoint, "https://") || len(input.Endpoint) > 4096 {
			http.Error(w, `{"error":"invalid endpoint"}`, http.StatusBadRequest)
			return
		}
		if r.Method == http.MethodDelete {
			if err := h.Service.Repo.DeletePushSubscription(input.Endpoint); err != nil {
				serverError(w, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if input.Keys.P256DH == "" || input.Keys.Auth == "" {
			http.Error(w, `{"error":"subscription keys required"}`, http.StatusBadRequest)
			return
		}
		if err := h.Service.Repo.UpsertPushSubscription(models.PushSubscription{Endpoint: input.Endpoint, P256DH: input.Keys.P256DH, Auth: input.Keys.Auth, UserAgent: r.UserAgent()}); err != nil {
			serverError(w, err)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"ok":true}`))
	default:
		notFound(w, r)
	}
}

func (h *Handler) galaxy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	h.render(w, "galaxy.html", struct{ Page string }{Page: "galaxy"})
}

func (h *Handler) galaxyData(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	planets, err := h.Service.GalaxyData()
	if err != nil {
		serverError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(planets); err != nil {
		serverError(w, err)
	}
}

func (h *Handler) today(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	items, err := h.Service.TaskOccurrencesOn(h.Service.Today())
	if err != nil {
		serverError(w, err)
		return
	}
	overdueTasks, err := h.Service.OverdueTasks()
	if err != nil {
		serverError(w, err)
		return
	}
	remindersToday, _, err := h.Service.ReminderViews(h.Service.Today())
	if err != nil {
		serverError(w, err)
		return
	}
	mission, err := h.Service.TodayMission()
	if err != nil {
		serverError(w, err)
		return
	}
	pending, completed, skipped := services.SplitOccurrences(items)
	stats, err := h.Service.ShipStats()
	if err != nil {
		serverError(w, err)
		return
	}
	learning, err := h.Service.TodayLearning()
	if err != nil {
		serverError(w, err)
		return
	}
	// One instant for the prayer, greeting and next-reminder decisions below,
	// read in the application timezone.
	now := h.Service.Now().In(h.Service.Location())
	schedule, err := h.Service.PrayerTimes(now)
	if err != nil {
		serverError(w, err)
		return
	}
	prayerConfig, err := h.Service.PrayerConfig()
	if err != nil {
		serverError(w, err)
		return
	}
	// The Now block (GYST-078) owns the next prayer, so Today has one source.
	nowSet, err := h.Service.TodayNow()
	if err != nil {
		serverError(w, err)
		return
	}
	nextPrayer := nowSet.Prayer
	// Between midnight and Dhuhr the Isha row is last evening's Isha (GYST-210):
	// the row, the sheet and the Current marker all use that time.
	if carry, ok, err := h.Service.IshaCarry(now); err != nil {
		serverError(w, err)
		return
	} else if ok {
		schedule.Times = append([]models.PrayerTime(nil), schedule.Times...)
		schedule.Times[len(schedule.Times)-1] = carry.Isha
	}
	// Current is the latest time already passed; with a carried Isha it can
	// sit last in the list yet be earlier than Fajr.
	currentName := ""
	var currentAt time.Time
	for _, prayer := range schedule.Times {
		if !prayer.At.After(now) && (currentName == "" || prayer.At.After(currentAt)) {
			currentName, currentAt = prayer.Name, prayer.At
		}
	}
	checklistOnly := strings.Trim(r.URL.Path, "/") == "checklist"
	var healthSnapshot TodayHealthSnapshot
	if !checklistOnly {
		health, healthErr := h.Service.HealthToday()
		healthSnapshot = buildTodayHealthSnapshot(buildHealthTodayView(health, now), healthErr)
	}
	greeting := greetingFor(now.Hour())
	page := "today.html"
	if checklistOnly {
		page = "checklist.html"
	}
	h.render(w, page, TodayData{
		ChecklistOnly:  checklistOnly,
		Greeting:       greeting,
		Now:            nowSet,
		HealthSnapshot: healthSnapshot,
		Page:           "today",
		Today:          h.Service.TodayString(),
		Progress:       services.CompletionPercentage(items),
		ShipStats:      stats,
		Mission:        mission,
		Pending:        pending,
		Completed:      completed,
		Skipped:        skipped,
		OverdueTasks:   overdueTasks,
		RemindersToday: standaloneReminders(remindersToday),
		Learning:       learning,
		Prayer: PrayerTodayData{
			Schedule: schedule, Next: nextPrayer,
			NextAt: nextPrayer.Prayer.At.Format(time.RFC3339), CurrentName: currentName, Config: prayerConfig,
		},
	})
}

func (h *Handler) monthly(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	today := h.Service.Today()
	start := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, today.Location())
	end := start.AddDate(0, 1, -1)
	items, err := h.Service.TaskOccurrencesBetween(start, end)
	if err != nil {
		serverError(w, err)
		return
	}
	chart, err := h.Service.MonthlyCompletionChart(today.Year(), today.Month())
	if err != nil {
		serverError(w, err)
		return
	}
	h.render(w, "monthly.html", MonthlyData{
		Page:      "monthly",
		MonthName: today.Format("January 2006"),
		Progress:  services.CompletionPercentage(items),
		Chart:     chart,
		Items:     items,
	})
}

func (h *Handler) tasks(w http.ResponseWriter, r *http.Request, segments []string) {
	if len(segments) == 1 {
		if r.Method != http.MethodGet {
			methodNotAllowed(w)
			return
		}
		tasks, err := h.Service.Repo.ListTasks(false)
		if err != nil {
			serverError(w, err)
			return
		}
		today := h.Service.TodayString()
		filter := r.URL.Query().Get("status")
		switch filter {
		case "pending", "completed", "skipped", "overdue":
			filtered := make([]models.Task, 0, len(tasks))
			for _, task := range tasks {
				switch filter {
				case "overdue":
					if task.Status == "pending" && task.RepeatType == "none" && task.DueDate != "" && task.DueDate < today {
						filtered = append(filtered, task)
					}
				default:
					if task.Status == filter {
						filtered = append(filtered, task)
					}
				}
			}
			tasks = filtered
		default:
			filter = "all"
		}
		dates := make(map[int64]string, len(tasks))
		for _, task := range tasks {
			dates[task.ID] = h.Service.TaskActionDate(task)
		}
		h.render(w, "tasks_list.html", TaskListData{Page: "tasks", Today: today, Tasks: tasks, OccurrenceDates: dates, StatusFilter: filter})
		return
	}

	if len(segments) == 2 && segments[1] == "new" {
		h.newTask(w, r)
		return
	}
	if len(segments) == 2 && segments[1] == "quick" {
		h.quickTask(w, r)
		return
	}

	id, ok := parseID(segmentAt(segments, 1))
	if !ok {
		notFound(w, r)
		return
	}

	if len(segments) == 2 {
		if r.Method != http.MethodGet {
			methodNotAllowed(w)
			return
		}
		task, err := h.Service.Repo.TaskByID(id)
		if err != nil {
			notFoundOrError(w, err)
			return
		}
		stats, err := h.Service.ShipStats()
		if err != nil {
			serverError(w, err)
			return
		}
		links, err := h.Service.Repo.ExternalLinks("task", id)
		if err != nil {
			serverError(w, err)
			return
		}
		checklist, err := h.Service.Repo.TaskChecklist(id)
		if err != nil {
			serverError(w, err)
			return
		}
		h.render(w, "task_detail.html", TaskDetailData{Page: "tasks", Task: task, OccurrenceDate: h.Service.TaskActionDate(task), Checklist: checklist, ShipStats: stats, ExternalLinks: links})
		return
	}

	switch segments[2] {
	case "edit":
		h.editTask(w, r, id)
	case "complete":
		h.setTaskStatus(w, r, id, "completed")
	case "skip":
		h.setTaskStatus(w, r, id, "skipped")
	case "undo":
		h.undoTaskCompletion(w, r, id)
	case "archive":
		h.archiveTask(w, r, id)
	case "do-today":
		h.doTaskToday(w, r, id)
	case "checklist":
		h.taskChecklist(w, r, id, segments)
	default:
		notFound(w, r)
	}
}

func (h *Handler) taskChecklist(w http.ResponseWriter, r *http.Request, taskID int64, segments []string) {
	if r.Method != http.MethodPost || len(segments) != 4 {
		methodNotAllowed(w)
		return
	}
	itemID, ok := parseID(segments[3])
	if !ok {
		notFound(w, r)
		return
	}
	status := "pending"
	if r.FormValue("completed") != "" {
		status = "completed"
	}
	if err := h.Service.Repo.SetTaskChecklistStatus(taskID, itemID, status); err != nil {
		notFoundOrError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/tasks/%d", taskID), http.StatusSeeOther)
}

func (h *Handler) planImport(w http.ResponseWriter, r *http.Request) {
	projects, err := h.Service.Repo.ListProjects(false)
	if err != nil {
		serverError(w, err)
		return
	}
	tasks, err := h.Service.Repo.ListTasks(false)
	if err != nil {
		serverError(w, err)
		return
	}
	data := PlanImportData{Page: "plan-import", Template: services.AIPlanPromptTemplate, Projects: projects, Tasks: tasks, Destination: "new"}
	if r.Method == http.MethodGet {
		h.render(w, "plan_import.html", data)
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if err := r.ParseForm(); err != nil {
		serverError(w, err)
		return
	}
	data.Markdown = strings.TrimSpace(r.FormValue("markdown"))
	data.Destination = r.FormValue("destination")
	data.TargetID, _ = parseID(r.FormValue("target_id"))
	if data.Markdown == "" {
		http.Error(w, "paste a Markdown plan first", http.StatusBadRequest)
		return
	}
	data.Plan = services.ParseAIPlanMarkdown(data.Markdown, h.Service.Today())
	if r.FormValue("action") != "import" {
		data.Preview = true
		h.render(w, "plan_import.html", data)
		return
	}
	redirect, err := h.Service.ImportAIPlanContext(r.Context(), data.Plan, data.Destination, data.TargetID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// A missing project or task target: fixed text, not the SQL error.
			noteError(w, err)
			http.Error(w, "That project or task no longer exists.", http.StatusBadRequest)
			return
		}
		userError(w, err, http.StatusBadRequest, "The plan could not be imported.")
		return
	}
	http.Redirect(w, r, redirect, http.StatusSeeOther)
}

func (h *Handler) quickTask(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	task, err := taskFromRequest(r)
	if err != nil {
		serverError(w, err)
		return
	}
	if strings.TrimSpace(task.Title) == "" {
		http.Error(w, "task title is required", http.StatusBadRequest)
		return
	}
	if !validDueDate(task.DueDate) {
		invalidDate(w, "due_date")
		return
	}
	// GYST-248 c22: the launcher may have been opened before midnight, so its
	// date field can hold yesterday's "today". A relative choice is resolved
	// here, from one clock reading; an explicit date arrives without it.
	switch r.FormValue("due_relative") {
	case "today":
		task.DueDate = h.Service.Today().Format(clock.DateLayout)
	case "tomorrow":
		task.DueDate = h.Service.Today().AddDate(0, 0, 1).Format(clock.DateLayout)
	}
	if task.DueDate == "" {
		task.DueDate = h.Service.TodayString()
	}
	if err := h.Service.Repo.CreateTask(&task); err != nil {
		serverError(w, err)
		return
	}
	redirectAfter(w, r, "/today")
}

func (h *Handler) newTask(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		h.render(w, "task_form.html", TaskFormData{
			Page:   "tasks",
			Today:  h.Service.TodayString(),
			Title:  "New Task",
			Action: "/tasks/new",
			Task: models.Task{
				Category:    "personal",
				Priority:    "medium",
				Status:      "pending",
				DueDate:     h.Service.TodayString(),
				RepeatType:  "none",
				StarsReward: xp.TaskReward("medium"),
				ProofType:   "none",
			},
		})
	case http.MethodPost:
		task, err := taskFromRequest(r)
		if err != nil {
			serverError(w, err)
			return
		}
		if !validDueDate(task.DueDate) {
			invalidDate(w, "due_date")
			return
		}
		if err := h.Service.Repo.CreateTask(&task); err != nil {
			serverError(w, err)
			return
		}
		http.Redirect(w, r, fmt.Sprintf("/tasks/%d", task.ID), http.StatusSeeOther)
	default:
		methodNotAllowed(w)
	}
}

func (h *Handler) editTask(w http.ResponseWriter, r *http.Request, id int64) {
	switch r.Method {
	case http.MethodGet:
		task, err := h.Service.Repo.TaskByID(id)
		if err != nil {
			notFoundOrError(w, err)
			return
		}
		h.render(w, "task_form.html", TaskFormData{
			Page:   "tasks",
			Today:  h.Service.TodayString(),
			Title:  "Edit Task",
			Action: fmt.Sprintf("/tasks/%d/edit", id),
			Task:   task,
		})
	case http.MethodPost:
		task, err := taskFromRequest(r)
		if err != nil {
			serverError(w, err)
			return
		}
		if !validDueDate(task.DueDate) {
			invalidDate(w, "due_date")
			return
		}
		task.ID = id
		if err := h.Service.Repo.UpdateTask(&task); err != nil {
			serverError(w, err)
			return
		}
		http.Redirect(w, r, fmt.Sprintf("/tasks/%d", id), http.StatusSeeOther)
	default:
		methodNotAllowed(w)
	}
}

// taskOccurrenceDate loads the task and resolves the date a complete, skip or
// undo books. A malformed date is 400. For a repeating task an empty date means
// the current occurrence; with validate set, a well-formed date the series does
// not repeat on is 400. On failure it has answered and the caller must stop;
// nothing is written here (GYST-133).
func (h *Handler) taskOccurrenceDate(w http.ResponseWriter, r *http.Request, id int64, validate bool) (models.Task, string, bool) {
	raw := strings.TrimSpace(r.FormValue("occurrence_date"))
	if raw != "" {
		if _, err := clock.ParseLocalDate(raw); err != nil {
			invalidDate(w, "occurrence_date")
			return models.Task{}, "", false
		}
	}
	task, err := h.Service.Repo.TaskByID(id)
	if err != nil {
		notFoundOrError(w, err)
		return models.Task{}, "", false
	}
	if raw == "" {
		if task.RepeatType != "none" && task.RepeatType != "" {
			return task, h.Service.TaskActionDate(task), true
		}
		return task, h.Service.TodayString(), true
	}
	if validate && !h.Service.IsTaskOccurrence(task, raw) {
		http.Error(w, "occurrence_date is not a day this task repeats on", http.StatusBadRequest)
		return models.Task{}, "", false
	}
	return task, raw, true
}

func (h *Handler) setTaskStatus(w http.ResponseWriter, r *http.Request, id int64, status string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if err := r.ParseForm(); err != nil {
		serverError(w, err)
		return
	}
	task, date, ok := h.taskOccurrenceDate(w, r, id, true)
	if !ok {
		return
	}
	// Current-day views carry a dated occurrence from when they were
	// rendered. Use the referring view to distinguish those forms from an
	// explicitly dated action whose return_to only names a destination.
	if r.PostForm.Get("occurrence_date") != "" {
		// The launcher form says where it came from, so a stale dated Complete is
		// refused from any page, not only Today.
		if r.PostForm.Get("from_launcher") == "1" && date != h.Service.TodayString() {
			redirectToToday(w, r)
			return
		}
		ref, _ := url.Parse(sameHostReferer(r, ""))
		if ref != nil && ref.Path != "" {
			switch strings.TrimRight(ref.Path, "/") {
			case "", "/today", "/checklist":
				if date != h.Service.TodayString() {
					redirectToToday(w, r)
					return
				}
			case "/tasks":
				if date != h.Service.TaskActionDate(task) {
					redirectToToday(w, r)
					return
				}
			}
		}
	}
	var before models.PlayerStats
	var haveBefore bool
	if status == "completed" {
		before, haveBefore = h.statsSnapshot()
	}
	if err := h.Service.SetTaskOccurrenceStatus(id, date, status); err != nil {
		if refuseCompletion(w, r, err, fmt.Sprintf("/today#task-%d", id)) {
			return
		}
		serverError(w, err)
		return
	}
	if status == "completed" {
		gained, level := h.rewardDelta(before, haveBefore)
		redirectWithCelebration(w, r, fmt.Sprintf("/today#task-%d", id), celebration{
			Kind: "task", Title: task.Title, XP: gained, Level: level,
			Undo: fmt.Sprintf("/tasks/%d/undo", id), Date: date,
		})
		return
	}
	redirectAfter(w, r, fmt.Sprintf("/today#task-%d", id))
}

// undoTaskCompletion reverses a completion made from the toast. POST only; the
// CSRF guard in Authenticated() applies. A second call changes nothing.
func (h *Handler) undoTaskCompletion(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if err := r.ParseForm(); err != nil {
		serverError(w, err)
		return
	}
	_, date, ok := h.taskOccurrenceDate(w, r, id, false)
	if !ok {
		return
	}
	if _, err := h.Service.Repo.UndoTaskCompletion(id, date); err != nil {
		notFoundOrError(w, err)
		return
	}
	redirectAfter(w, r, fmt.Sprintf("/today#task-%d", id))
}

func (h *Handler) archiveTask(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if err := h.Service.Repo.ArchiveTask(id); err != nil {
		serverError(w, err)
		return
	}
	http.Redirect(w, r, "/tasks", http.StatusSeeOther)
}

// doTaskToday moves an overdue task to the server's local today. It reads no
// date from the request; a task that is not overdue is left unchanged.
func (h *Handler) doTaskToday(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if _, err := h.Service.Repo.TaskByID(id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			notFound(w, r)
			return
		}
		serverError(w, err)
		return
	}
	if _, err := h.Service.MoveTaskToToday(id); err != nil {
		serverError(w, err)
		return
	}
	redirectAfter(w, r, "/today#checklist")
}

func (h *Handler) projects(w http.ResponseWriter, r *http.Request, segments []string) {
	if len(segments) == 1 {
		if r.Method != http.MethodGet {
			methodNotAllowed(w)
			return
		}
		roadmaps, err := h.Service.Repo.ListRoadmaps(false)
		if err != nil {
			serverError(w, err)
			return
		}
		roadmapNames := make(map[int64]string, len(roadmaps))
		for _, roadmap := range roadmaps {
			roadmapNames[roadmap.ID] = roadmap.Name
		}
		stats, err := h.Service.ShipStats()
		if err != nil {
			serverError(w, err)
			return
		}
		statusFilter := projectFilter(r.URL.Query().Get("status"))
		unlocked := r.URL.Query().Get("unlocked") == "1"

		// A specific roadmap is selected → single filtered deck (radio tabs).
		if id, ok := parseID(r.URL.Query().Get("roadmap")); ok {
			selectedRoadmap, _ := h.Service.Repo.GetRoadmap(id)
			tree, err := h.Service.Repo.ProjectTreeByRoadmap(id)
			if err != nil {
				serverError(w, err)
				return
			}
			h.render(w, "projects_list.html", ProjectListData{
				Page:              "projects",
				ShipStats:         stats,
				ShipRoute:         projectsRoute(selectedRoadmap.Name, tree.Main),
				Tree:              tree,
				Unlocked:          unlocked,
				Roadmaps:          roadmaps,
				SelectedRoadmapID: id,
				SelectedRoadmap:   selectedRoadmap,
				RoadmapNames:      roadmapNames,
				StatusFilter:      statusFilter,
			})
			return
		}

		// All roadmaps. The overview route shows every top-level destination.
		allTree, err := h.Service.Repo.ProjectTree()
		if err != nil {
			serverError(w, err)
			return
		}

		// With no roadmaps at all (e.g. all archived), fall back to one ungrouped
		// deck so orphan trips still appear.
		if len(roadmaps) == 0 {
			h.render(w, "projects_list.html", ProjectListData{
				Page:         "projects",
				ShipStats:    stats,
				ShipRoute:    projectsRoute("Navigation Deck", allTree.Main),
				Tree:         allTree,
				Unlocked:     unlocked,
				Roadmaps:     roadmaps,
				RoadmapNames: roadmapNames,
				StatusFilter: statusFilter,
			})
			return
		}

		groups := make([]RoadmapGroup, 0, len(roadmaps))
		anyProjects := false
		for _, roadmap := range roadmaps {
			tree, err := h.Service.Repo.ProjectTreeByRoadmap(roadmap.ID)
			if err != nil {
				serverError(w, err)
				return
			}
			count := len(tree.Main) + len(tree.Upcoming)
			if count > 0 {
				anyProjects = true
			}
			groups = append(groups, RoadmapGroup{Roadmap: roadmap, Tree: tree, Count: count})
		}
		sortRoadmapGroups(groups)

		h.render(w, "projects_list.html", ProjectListData{
			Page:          "projects",
			ShipStats:     stats,
			ShipRoute:     projectsRoute("Navigation Deck", allTree.Main),
			Unlocked:      unlocked,
			Roadmaps:      roadmaps,
			RoadmapNames:  roadmapNames,
			StatusFilter:  statusFilter,
			Grouped:       true,
			Groups:        groups,
			AnyProjects:   anyProjects,
			OpenAllGroups: len(groups) <= 2,
		})
		return
	}

	if len(segments) == 2 && segments[1] == "new" {
		h.newProject(w, r)
		return
	}

	// /projects/calendar.ics must be matched before the segment is parsed as an
	// ID (otherwise "calendar.ics" fails parseID and 404s).
	if len(segments) == 2 && segments[1] == "calendar.ics" {
		h.projectsCalendarICS(w, r)
		return
	}

	id, ok := parseID(segmentAt(segments, 1))
	if !ok {
		notFound(w, r)
		return
	}

	if len(segments) == 2 {
		h.projectDetail(w, r, id)
		return
	}

	switch segments[2] {
	case "edit":
		h.editProject(w, r, id)
	case "archive":
		h.archiveProject(w, r, id)
	case "status":
		h.projectStatus(w, r, id)
	case "items":
		h.projectItems(w, r, id, segments)
	default:
		notFound(w, r)
	}
}

func (h *Handler) newProject(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		newProject := models.Project{
			Category:    "other",
			Color:       "cyan",
			ProjectKind: "main",
			Status:      "active",
			StartDate:   h.Service.TodayString(),
			AutoUnlock:  true,
		}
		if id, ok := parseID(r.URL.Query().Get("roadmap")); ok {
			newProject.RoadmapID = id
		}
		h.renderNewProject(w, newProject, nil, http.StatusOK)
	case http.MethodPost:
		project, err := projectFromRequest(r)
		if err != nil {
			serverError(w, err)
			return
		}
		if !formDatesOK(w, r, "start_date", "target_date") {
			return
		}
		activeRoadmaps, err := h.Service.Repo.ListRoadmaps(false)
		if err != nil {
			serverError(w, err)
			return
		}
		refused, err := h.checkProjectLinks(&project, nil, activeRoadmaps)
		if err != nil {
			serverError(w, err)
			return
		}
		if len(refused) > 0 {
			h.renderNewProject(w, project, linksRefusedBanner(refused), http.StatusUnprocessableEntity)
			return
		}
		if err := h.Service.Repo.CreateProject(&project); err != nil {
			serverError(w, err)
			return
		}
		http.Redirect(w, r, fmt.Sprintf("/projects/%d", project.ID), http.StatusSeeOther)
	default:
		methodNotAllowed(w)
	}
}

// renderNewProject renders the new-project form for GET and for a refused
// POST alike, so both show the same form (GYST-223).
func (h *Handler) renderNewProject(w http.ResponseWriter, newProject models.Project, banner *UIBanner, status int) {
	projects, err := h.Service.Repo.ListProjects(false)
	if err != nil {
		serverError(w, err)
		return
	}
	roadmaps, err := h.Service.Repo.ListRoadmaps(false)
	if err != nil {
		serverError(w, err)
		return
	}
	defRoadmap, err := h.defaultRoadmap(roadmaps)
	if err != nil {
		serverError(w, err)
		return
	}
	if status != http.StatusOK {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
	}
	h.render(w, "project_form.html", ProjectFormData{
		Page:           "projects",
		Today:          h.Service.TodayString(),
		Title:          "New Project",
		Action:         "/projects/new",
		Project:        newProject,
		Projects:       projects,
		Roadmaps:       roadmaps,
		Error:          banner,
		DefaultRoadmap: defRoadmap,
		// A prefilled ?roadmap= that is not offered (archived) must not
		// leave nothing selected, or the browser posts the first option.
		SelectedRoadmapID: selectedRoadmapID(newProject.RoadmapID, roadmaps, nil, defRoadmap),
	})
}

// checkProjectLinks refuses a roadmap, parent or dependency that would fail
// the foreign key (a hand-made POST, or a roadmap archived in another tab),
// so the save answers a clear 422 and not a 500 (GYST-223). Refused fields are
// reset on project: to the saved value on edit, else to none. saved is nil on
// create. Archived roadmaps are refused on create; on edit only the project's
// own roadmap stays accepted. An existing archived parent or dependency still
// saves, as before. It returns the form labels of the refused fields.
func (h *Handler) checkProjectLinks(project, saved *models.Project, activeRoadmaps []models.Roadmap) ([]string, error) {
	var refused []string
	var savedRoadmap, savedParent, savedDep int64
	if saved != nil {
		savedRoadmap, savedParent, savedDep = saved.RoadmapID, saved.ParentProjectID, saved.DependsOnProjectID
	}
	if id := project.RoadmapID; id != 0 && !roadmapListed(activeRoadmaps, id) && id != savedRoadmap {
		refused = append(refused, "Roadmap")
		project.RoadmapID = savedRoadmap
	}
	for _, link := range []struct {
		label string
		id    *int64
		saved int64
	}{
		{"Parent project", &project.ParentProjectID, savedParent},
		{"Depends on", &project.DependsOnProjectID, savedDep},
	} {
		if *link.id == 0 {
			continue
		}
		if _, err := h.Service.Repo.ProjectByID(*link.id); errors.Is(err, sql.ErrNoRows) {
			refused = append(refused, link.label)
			*link.id = link.saved
		} else if err != nil {
			return nil, err
		}
	}
	return refused, nil
}

// linksRefusedBanner names only the field labels, never an id or a name, so a
// refusal cannot reveal a project or roadmap the form does not offer.
func linksRefusedBanner(labels []string) *UIBanner {
	return &UIBanner{
		State:   UIState{Kind: "warn", Word: "Not saved"},
		Message: "A choice on this form is no longer available: " + strings.Join(labels, ", ") + ". Pick again and save.",
	}
}

func (h *Handler) projectDetail(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	project, err := h.Service.Repo.ProjectWithProgress(id)
	if err != nil {
		notFoundOrError(w, err)
		return
	}
	project.Momentum = services.TrendChart(project.Progress)
	items, err := h.Service.Repo.ProjectItems(id)
	if err != nil {
		serverError(w, err)
		return
	}
	externalLinks, err := h.Service.Repo.ExternalLinks("project", id)
	if err != nil {
		serverError(w, err)
		return
	}
	itemLinks := make(map[int64][]models.ExternalLink, len(items))
	for _, item := range items {
		links, linkErr := h.Service.Repo.ExternalLinks("project_item", item.ID)
		if linkErr != nil {
			serverError(w, linkErr)
			return
		}
		itemLinks[item.ID] = links
	}
	// Stops = subprojects of this trip (any status), derived from the project
	// hierarchy. No schema change: we filter the existing project list.
	allProjects, err := h.Service.Repo.ListProjects(false)
	if err != nil {
		serverError(w, err)
		return
	}
	var stops []models.ProjectWithProgress
	var parent models.Project
	hasParent := false
	var nextDestinations []models.Project
	for _, candidate := range allProjects {
		if candidate.Project.ParentProjectID == id {
			stops = append(stops, candidate)
		}
		if project.Project.ParentProjectID != 0 && candidate.Project.ID == project.Project.ParentProjectID {
			parent = candidate.Project
			hasParent = true
		}
		if candidate.Project.DependsOnProjectID == id {
			nextDestinations = append(nextDestinations, candidate.Project)
		}
	}
	var roadmap models.Roadmap
	hasRoadmap := false
	if project.Project.RoadmapID != 0 {
		if found, rmErr := h.Service.Repo.GetRoadmap(project.Project.RoadmapID); rmErr == nil {
			roadmap = found
			hasRoadmap = true
		}
	}
	route, err := h.Service.RocketRouteForProject(id)
	if err != nil {
		serverError(w, err)
		return
	}
	h.render(w, "project_detail.html", ProjectDetailData{
		Page:             "projects",
		Project:          project,
		Items:            items,
		Stops:            stops,
		Route:            route,
		Roadmap:          roadmap,
		HasRoadmap:       hasRoadmap,
		Parent:           parent,
		HasParent:        hasParent,
		NextDestinations: nextDestinations,
		ExternalLinks:    externalLinks,
		ItemLinks:        itemLinks,
	})
}

func (h *Handler) externalLinks(w http.ResponseWriter, r *http.Request, segments []string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	redirectTarget := safeReturnTo(r)
	if redirectTarget == "" {
		redirectTarget = "/"
	}
	if len(segments) == 1 {
		entityID, err := strconv.ParseInt(r.FormValue("entity_id"), 10, 64)
		if err != nil {
			http.Error(w, "invalid link target", http.StatusBadRequest)
			return
		}
		link, err := h.Service.BuildExternalLink(r.FormValue("entity_type"), entityID, r.FormValue("url"), r.FormValue("summary"))
		if err != nil {
			if _, ok := services.UserMessage(err); ok {
				userError(w, err, http.StatusBadRequest, "")
			} else {
				serverError(w, err)
			}
			return
		}
		if err := h.Service.Repo.CreateExternalLink(&link); err != nil {
			serverError(w, err)
			return
		}
		http.Redirect(w, r, redirectTarget, http.StatusSeeOther)
		return
	}
	id, ok := parseID(segmentAt(segments, 1))
	if !ok || len(segments) != 3 {
		notFound(w, r)
		return
	}
	switch segments[2] {
	case "edit":
		if _, err := h.Service.Repo.ExternalLinkByID(id); err != nil {
			notFoundOrError(w, err)
			return
		}
		if err := h.Service.Repo.UpdateExternalLinkSummary(id, strings.TrimSpace(r.FormValue("summary"))); err != nil {
			serverError(w, err)
			return
		}
	case "delete":
		if err := h.Service.Repo.DeleteExternalLink(id); err != nil {
			notFoundOrError(w, err)
			return
		}
	case "sync":
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		if err := h.Service.SyncExternalLink(ctx, id); err != nil {
			switch {
			case errors.Is(err, sql.ErrNoRows):
				recordNotFound(w)
			case errors.Is(err, providers.ErrNotConfigured):
				http.Error(w, "That provider is not configured, so the link can't be refreshed.", http.StatusBadGateway)
			default:
				if _, ok := services.UserMessage(err); !ok && !errors.Is(err, providers.ErrHostNotAllowed) {
					// (a refused host is already logged by the service.) A provider failure: the text can carry upstream detail,
					// so it goes to the log only.
					h.log().LogAttrs(r.Context(), slog.LevelWarn, "provider failure",
						slog.String("event", "provider.failed"),
						slog.String("provider", "external-link"),
						slog.String("request_id", requestIDFrom(r.Context())),
						slog.String("error", cappedError(err)))
				}
				userError(w, err, http.StatusBadGateway, "Couldn't refresh this link right now.")
			}
			return
		}
	default:
		notFound(w, r)
		return
	}
	http.Redirect(w, r, redirectTarget, http.StatusSeeOther)
}

func (h *Handler) editProject(w http.ResponseWriter, r *http.Request, id int64) {
	switch r.Method {
	case http.MethodGet:
		project, err := h.Service.Repo.ProjectByID(id)
		if err != nil {
			notFoundOrError(w, err)
			return
		}
		h.renderEditProject(w, id, project, badStoredDateBanner(
			dateField{"start date", project.StartDate},
			dateField{"target date", project.TargetDate},
		), http.StatusOK)
	case http.MethodPost:
		project, err := projectFromRequest(r)
		if err != nil {
			serverError(w, err)
			return
		}
		if !formDatesOK(w, r, "start_date", "target_date") {
			return
		}
		saved, err := h.Service.Repo.ProjectByID(id)
		if err != nil {
			notFoundOrError(w, err)
			return
		}
		activeRoadmaps, err := h.Service.Repo.ListRoadmaps(false)
		if err != nil {
			serverError(w, err)
			return
		}
		refused, err := h.checkProjectLinks(&project, &saved, activeRoadmaps)
		if err != nil {
			serverError(w, err)
			return
		}
		project.ID = id
		if len(refused) > 0 {
			h.refuseEditProject(w, id, project, saved, linksRefusedBanner(refused))
			return
		}
		if err := h.Service.Repo.UpdateProjectContext(r.Context(), &project); err != nil {
			if errors.Is(err, repository.ErrProjectParentCycle) {
				h.refuseEditProject(w, id, project, saved, &UIBanner{
					State:   UIState{Kind: "warn", Word: "Not saved"},
					Message: "A project can't sit inside its own sub-project. Choose another parent, or None.",
				})
				return
			}
			serverError(w, err)
			return
		}
		http.Redirect(w, r, fmt.Sprintf("/projects/%d", id), http.StatusSeeOther)
	default:
		methodNotAllowed(w)
	}
}

// refuseEditProject re-renders the edit form with 422. A posted parent,
// dependency or roadmap that the form never offered (not active, not the saved
// link) goes back to the saved link first: renderEditProject would otherwise
// add it as a "(archived)" option and name it (GYST-223).
func (h *Handler) refuseEditProject(w http.ResponseWriter, id int64, project, saved models.Project, banner *UIBanner) {
	projects, err := h.Service.Repo.ListProjects(false)
	if err != nil {
		serverError(w, err)
		return
	}
	roadmaps, err := h.Service.Repo.ListRoadmaps(false)
	if err != nil {
		serverError(w, err)
		return
	}
	offered := func(link, savedLink int64) int64 {
		if link == 0 || link == savedLink {
			return link
		}
		for _, p := range projects {
			if p.Project.ID == link {
				return link
			}
		}
		return savedLink
	}
	project.ParentProjectID = offered(project.ParentProjectID, saved.ParentProjectID)
	project.DependsOnProjectID = offered(project.DependsOnProjectID, saved.DependsOnProjectID)
	if project.RoadmapID != 0 && project.RoadmapID != saved.RoadmapID && !roadmapListed(roadmaps, project.RoadmapID) {
		project.RoadmapID = saved.RoadmapID
	}
	h.renderEditProject(w, id, project, banner, http.StatusUnprocessableEntity)
}

// renderEditProject shows the edit form for project (the saved row, or the
// posted values after a refused save) without offering its sub-projects as
// its parent.
func (h *Handler) renderEditProject(w http.ResponseWriter, id int64, project models.Project, banner *UIBanner, status int) {
	projects, err := h.Service.Repo.ListProjects(false)
	if err != nil {
		serverError(w, err)
		return
	}
	roadmaps, err := h.Service.Repo.ListRoadmaps(false)
	if err != nil {
		serverError(w, err)
		return
	}
	exclude, err := h.Service.Repo.ProjectDescendantIDs(id)
	if err != nil {
		serverError(w, err)
		return
	}
	linkedParent, err := h.linkedArchivedProject(project.ParentProjectID, id, projects)
	if err != nil {
		serverError(w, err)
		return
	}
	linkedDependsOn, err := h.linkedArchivedProject(project.DependsOnProjectID, id, projects)
	if err != nil {
		serverError(w, err)
		return
	}
	var linkedRoadmap *models.Roadmap
	if project.RoadmapID != 0 && !roadmapListed(roadmaps, project.RoadmapID) {
		rm, err := h.Service.Repo.GetRoadmap(project.RoadmapID)
		if err == nil {
			linkedRoadmap = &rm
		} else if !errors.Is(err, sql.ErrNoRows) {
			serverError(w, err)
			return
		}
	}
	defRoadmap, err := h.defaultRoadmap(roadmaps)
	if err != nil {
		serverError(w, err)
		return
	}
	if status != http.StatusOK {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
	}
	h.render(w, "project_form.html", ProjectFormData{
		Page:           "projects",
		Today:          h.Service.TodayString(),
		Title:          "Edit Project",
		Action:         fmt.Sprintf("/projects/%d/edit", id),
		Project:        project,
		Projects:       projects,
		Roadmaps:       roadmaps,
		Error:          banner,
		ExcludeParents: exclude,

		LinkedParent:    linkedParent,
		LinkedDependsOn: linkedDependsOn,
		LinkedRoadmap:   linkedRoadmap,

		DefaultRoadmap:    defRoadmap,
		SelectedRoadmapID: selectedRoadmapID(project.RoadmapID, roadmaps, linkedRoadmap, defRoadmap),
	})
}

// defaultRoadmap returns the active dashboard roadmap the form offers as
// "<name> (default)" and posts by ID, so what is saved is what was shown even
// if the default changes in another tab (GYST-076 review). Nil when none, or
// when it is not among the roadmaps rendered as options (one created or
// archived since they were listed), so the selected value is always an option.
func (h *Handler) defaultRoadmap(options []models.Roadmap) (*models.Roadmap, error) {
	rm, err := h.Service.Repo.GetDashboardRoadmap()
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !roadmapListed(options, rm.ID) {
		return nil, nil
	}
	return &rm, nil
}

// selectedRoadmapID picks the single preselected Roadmap option: current when
// the form offers it, else the default, else 0 (Unassigned).
func selectedRoadmapID(current int64, roadmaps []models.Roadmap, linked, def *models.Roadmap) int64 {
	if current != 0 && (roadmapListed(roadmaps, current) || (linked != nil && linked.ID == current)) {
		return current
	}
	if def != nil {
		return def.ID
	}
	return 0
}

// linkedArchivedProject returns the project linkID points at when it is not in
// the active list (it is archived), so the edit form can keep offering it.
// It returns nil for no link, a self link, a listed project or a missing row.
func (h *Handler) linkedArchivedProject(linkID, selfID int64, active []models.ProjectWithProgress) (*models.Project, error) {
	if linkID == 0 || linkID == selfID {
		return nil, nil
	}
	for _, p := range active {
		if p.Project.ID == linkID {
			return nil, nil
		}
	}
	p, err := h.Service.Repo.ProjectByID(linkID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func roadmapListed(roadmaps []models.Roadmap, id int64) bool {
	for _, r := range roadmaps {
		if r.ID == id {
			return true
		}
	}
	return false
}

func (h *Handler) archiveProject(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if err := h.Service.Repo.ArchiveProject(id); err != nil {
		serverError(w, err)
		return
	}
	http.Redirect(w, r, "/projects", http.StatusSeeOther)
}

func (h *Handler) projectStatus(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if err := r.ParseForm(); err != nil {
		serverError(w, err)
		return
	}
	status := r.FormValue("status")
	before, _ := h.Service.Repo.ProjectByID(id)
	// Detect whether marking this trip done will unlock a planned route, so the
	// Navigation Deck can play the "New Destination Unlocked" cue once.
	willUnlock := 0
	if cleanForm(status, "") == "done" {
		willUnlock, _ = h.Service.Repo.CountUnlockableDependents(id)
	}
	statsBefore, haveStats := h.statsSnapshot()
	if err := h.Service.SetProjectStatus(id, status); err != nil {
		serverError(w, err)
		return
	}
	if cleanForm(status, "") == "done" {
		gained, level := h.rewardDelta(statsBefore, haveStats)
		redirectWithCelebration(w, r, "/projects", celebration{Kind: "project", Title: before.Name, XP: gained, Level: level})
		return
	}
	if willUnlock > 0 {
		http.Redirect(w, r, "/projects?unlocked=1", http.StatusSeeOther)
		return
	}
	redirectAfter(w, r, "/projects")
}

func (h *Handler) projectItems(w http.ResponseWriter, r *http.Request, projectID int64, segments []string) {
	if len(segments) == 3 {
		if r.Method != http.MethodPost {
			methodNotAllowed(w)
			return
		}
		item, err := projectItemFromRequest(r)
		if err != nil {
			serverError(w, err)
			return
		}
		if !formDatesOK(w, r, "due_date") {
			return
		}
		item.ProjectID = projectID
		if err := h.Service.Repo.CreateProjectItem(&item); err != nil {
			serverError(w, err)
			return
		}
		http.Redirect(w, r, fmt.Sprintf("/projects/%d", projectID), http.StatusSeeOther)
		return
	}

	if len(segments) != 5 {
		notFound(w, r)
		return
	}
	itemID, ok := parseID(segments[3])
	if !ok || r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}

	projectBefore, _ := h.Service.Repo.ProjectByID(projectID)
	itemTitle := "Mission complete"
	if items, err := h.Service.Repo.ProjectItems(projectID); err == nil {
		for _, item := range items {
			if item.ID == itemID {
				itemTitle = item.Title
				break
			}
		}
	}
	action := segments[4]
	var statsBefore models.PlayerStats
	var haveStats bool
	if action == "complete" {
		statsBefore, haveStats = h.statsSnapshot()
	}
	switch action {
	case "undo":
		if _, err := h.Service.Repo.UndoProjectItemCompletion(projectID, itemID); err != nil {
			serverError(w, err)
			return
		}
	case "complete":
		if err := h.Service.CompleteMission(projectID, itemID); err != nil {
			if refuseCompletion(w, r, err, fmt.Sprintf("/projects/%d", projectID)) {
				return
			}
			serverError(w, err)
			return
		}
	case "reopen":
		if err := h.Service.ReopenMission(projectID, itemID); err != nil {
			serverError(w, err)
			return
		}
	case "proof":
		if err := r.ParseForm(); err != nil {
			serverError(w, err)
			return
		}
		if err := h.Service.Repo.UpdateProjectItemProof(
			projectID,
			itemID,
			cleanForm(r.FormValue("proof_type"), "none"),
			strings.TrimSpace(r.FormValue("proof_url")),
			strings.TrimSpace(r.FormValue("proof_path")),
		); err != nil {
			serverError(w, err)
			return
		}
	case "delete":
		if err := h.Service.Repo.DeleteProjectItem(projectID, itemID); err != nil {
			serverError(w, err)
			return
		}
	default:
		notFound(w, r)
		return
	}
	if action == "complete" {
		gained, level := h.rewardDelta(statsBefore, haveStats)
		projectAfter, err := h.Service.Repo.ProjectByID(projectID)
		if err == nil && projectBefore.Status != "done" && projectBefore.Status != "completed" && (projectAfter.Status == "done" || projectAfter.Status == "completed") {
			// Finishing a project unlocks dependents and adds a bonus that cannot be
			// reversed safely, so this toast carries no Undo.
			redirectWithCelebration(w, r, fmt.Sprintf("/projects/%d", projectID), celebration{Kind: "project", Title: projectAfter.Name, XP: gained, Level: level})
			return
		}
		redirectWithCelebration(w, r, fmt.Sprintf("/projects/%d#mission-%d", projectID, itemID), celebration{
			Kind: "task", Title: itemTitle, XP: gained, Level: level,
			Undo: fmt.Sprintf("/projects/%d/items/%d/undo", projectID, itemID),
		})
		return
	}
	// Stay on the project detail at the acted-on mission instead of jumping to
	// the top of a generic list.
	redirectAfter(w, r, fmt.Sprintf("/projects/%d#mission-%d", projectID, itemID))
}

func (h *Handler) goals(w http.ResponseWriter, r *http.Request, segments []string) {
	if len(segments) == 1 {
		if r.Method != http.MethodGet {
			methodNotAllowed(w)
			return
		}
		goals, err := h.Service.Repo.ListGoals(false)
		if err != nil {
			serverError(w, err)
			return
		}
		today := h.Service.TodayString()
		chart := models.ChartData{}
		var active, completed []models.GoalWithProgress
		for index := range goals {
			goals[index].Momentum = services.TrendChart(goals[index].Progress)
			goals[index].Pace, goals[index].HasPace = services.GoalPace(goals[index].Goal, today)
			chart.Labels = append(chart.Labels, goals[index].Goal.Title)
			chart.Values = append(chart.Values, goals[index].Progress)
			if goals[index].Goal.Status == "completed" {
				completed = append(completed, goals[index])
			} else {
				active = append(active, goals[index])
			}
		}
		h.render(w, "goals_list.html", GoalListData{Page: "goals", Goals: active, Completed: completed, Chart: chart})
		return
	}

	if len(segments) == 2 && segments[1] == "new" {
		h.newGoal(w, r)
		return
	}

	id, ok := parseID(segmentAt(segments, 1))
	if !ok {
		notFound(w, r)
		return
	}

	if len(segments) == 2 {
		h.goalDetail(w, r, id)
		return
	}

	switch segments[2] {
	case "edit":
		h.editGoal(w, r, id)
	case "progress":
		h.addGoalProgress(w, r, id)
	case "archive":
		h.archiveGoal(w, r, id)
	default:
		notFound(w, r)
	}
}

func (h *Handler) newGoal(w http.ResponseWriter, r *http.Request) {
	today := h.Service.Today()
	switch r.Method {
	case http.MethodGet:
		h.render(w, "goal_form.html", GoalFormData{
			Page:   "goals",
			Today:  h.Service.TodayString(),
			Title:  "New Goal",
			Action: "/goals/new",
			Goal: models.Goal{
				Type:      "yearly",
				Category:  "health",
				Unit:      "sessions",
				StartDate: h.Service.TodayString(),
				EndDate:   time.Date(today.Year(), time.December, 31, 0, 0, 0, 0, today.Location()).Format("2006-01-02"),
				Status:    "active",
			},
		})
	case http.MethodPost:
		goal, err := goalFromRequest(r)
		if err != nil {
			serverError(w, err)
			return
		}
		if !validDueDate(goal.StartDate) {
			invalidDate(w, "start_date")
			return
		}
		if !validDueDate(goal.EndDate) {
			invalidDate(w, "end_date")
			return
		}
		if goal.StartDate != "" && goal.EndDate != "" && goal.EndDate < goal.StartDate {
			http.Error(w, "end_date must not be before start_date", http.StatusBadRequest)
			return
		}
		if err := h.Service.Repo.CreateGoal(&goal, h.Service.TodayString()); err != nil {
			serverError(w, err)
			return
		}
		http.Redirect(w, r, fmt.Sprintf("/goals/%d", goal.ID), http.StatusSeeOther)
	default:
		methodNotAllowed(w)
	}
}

func (h *Handler) editGoal(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	existing, err := h.Service.Repo.GoalByID(id)
	if err == nil && (existing.ArchivedAt != "" || existing.Status == "archived") {
		err = sql.ErrNoRows
	}
	if err != nil {
		notFoundOrError(w, err)
		return
	}
	form := func(goal models.Goal, status int, message string) {
		h.renderStatus(w, status, "goal_form.html", GoalFormData{
			Page:   "goals",
			Today:  h.Service.TodayString(),
			Title:  "Edit goal",
			Action: fmt.Sprintf("/goals/%d/edit", id),
			Goal:   goal,
			IsEdit: true,
			Error:  message,
		})
	}
	if r.Method == http.MethodGet {
		form(existing, http.StatusOK, "")
		return
	}
	goal, err := goalEditFromRequest(r)
	if err != nil {
		var invalid goalInvalid
		if errors.As(err, &invalid) {
			// Keep what was typed; current progress is never editable here.
			goal.ID, goal.CurrentValue = id, existing.CurrentValue
			form(goal, http.StatusBadRequest, invalid.Error())
			return
		}
		serverError(w, err)
		return
	}
	goal.ID = id
	if err := h.Service.Repo.UpdateGoal(&goal); err != nil {
		notFoundOrError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/goals/%d", id), http.StatusSeeOther)
}

func (h *Handler) goalDetail(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	goal, err := h.Service.Repo.GoalWithProgress(id)
	if err != nil {
		notFoundOrError(w, err)
		return
	}
	entries, err := h.Service.Repo.GoalProgressEntries(id)
	if err != nil {
		serverError(w, err)
		return
	}
	labels := make([]string, 0, len(entries))
	values := make([]int, 0, len(entries))
	for _, entry := range entries {
		labels = append(labels, entry.EntryDate)
		values = append(values, int(math.Round(entry.Value)))
	}
	h.render(w, "goal_detail.html", GoalDetailData{
		Page:          "goals",
		Today:         h.Service.TodayString(),
		Goal:          goal,
		Entries:       entries,
		HistoryLabels: labels,
		HistoryValues: values,
	})
}

func (h *Handler) addGoalProgress(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if err := r.ParseForm(); err != nil {
		serverError(w, err)
		return
	}
	value, err := parseGoalProgressValue(r.FormValue("value"))
	if err != nil {
		userError(w, err, http.StatusBadRequest, "")
		return
	}
	entryDate, err := h.formLocalDate(r.FormValue("entry_date"))
	if err != nil {
		invalidDate(w, "entry_date")
		return
	}
	// GYST-150: a future-dated entry would pin the goal's current value until
	// that day, so goal progress cannot be dated after the local today.
	today := h.Service.TodayString()
	if entryDate > today {
		userError(w, &services.UserError{Message: "Progress can't be dated after today."}, http.StatusBadRequest, "")
		return
	}
	notes := strings.TrimSpace(r.FormValue("notes"))
	if err := h.Service.Repo.AddGoalProgressContext(r.Context(), id, entryDate, value, notes); err != nil {
		serverError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/goals/%d", id), http.StatusSeeOther)
}

func (h *Handler) archiveGoal(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if err := h.Service.Repo.ArchiveGoal(id); err != nil {
		serverError(w, err)
		return
	}
	http.Redirect(w, r, "/goals", http.StatusSeeOther)
}

func (h *Handler) reminders(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	remindersToday, overdueReminders, err := h.Service.ReminderViews(h.Service.Today())
	if err != nil {
		serverError(w, err)
		return
	}
	h.render(w, "reminders.html", RemindersData{
		Page:             "reminders",
		Today:            h.Service.TodayString(),
		RemindersToday:   remindersToday,
		OverdueReminders: overdueReminders,
	})
}

func (h *Handler) analytics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	data, err := h.Service.Dashboard()
	if err != nil {
		serverError(w, err)
		return
	}
	data.Page = "analytics"
	h.render(w, "analytics.html", AnalyticsData{Page: "analytics", Dashboard: data})
}

func (h *Handler) health(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	data, ok := h.healthBase(w)
	if !ok {
		return
	}
	data.HealthTab = "summary"
	fromML, notice, errText := waterQuery(r.URL.Query())
	data.Water.animateFrom(fromML)
	data.Water.Notice, data.Water.Error = notice, errText
	h.render(w, "health.html", data)
}

// healthBase loads everything the Health landing page and More show.
func (h *Handler) healthBase(w http.ResponseWriter) (HealthData, bool) {
	fail := func(err error) (HealthData, bool) { serverError(w, err); return HealthData{}, false }
	goals, err := h.Service.Repo.ListGoals(false)
	if err != nil {
		return fail(err)
	}
	tasks, err := h.Service.Repo.ListTasks(false)
	if err != nil {
		return fail(err)
	}
	healthGoals := make([]models.GoalWithProgress, 0)
	for _, goal := range goals {
		goal.Momentum = services.TrendChart(goal.Progress)
		if goal.Goal.Category == "health" {
			healthGoals = append(healthGoals, goal)
		}
	}
	healthTasks := make([]models.Task, 0)
	for _, task := range tasks {
		if task.Category == "health" {
			healthTasks = append(healthTasks, task)
		}
	}
	mission, err := h.Service.DailyMission()
	if err != nil {
		return fail(err)
	}
	bodyRhythm, err := h.Service.BodyRhythmChart()
	if err != nil {
		return fail(err)
	}
	// Read through the service rather than this app's own HTTP API: an internal
	// round-trip would buy nothing and add a second error and auth path.
	today, err := h.Service.HealthToday()
	if err != nil {
		return fail(err)
	}
	weights, err := h.Service.ListHealthWeightEntries()
	if err != nil {
		return fail(err)
	}
	view := buildHealthTodayView(today, h.Service.Now())
	items, err := h.Service.Repo.ListHealthChecklistItems(today.Date)
	if err != nil {
		return fail(err)
	}
	cycleStart := ""
	if today.HealthCycle != nil {
		cycleStart = today.HealthCycle.StartDate
	}
	// The nudge is optional: if the Hevy cache can't be read, Today, More and
	// Coach still render, just without a nudge (we can't tell whether a
	// workout happened, so suggesting more movement could be wrong).
	training, trainingErr := h.Service.Repo.TrainingCache("hevy")
	nudge := nudgeInput{
		Hour:        h.Service.Now().In(h.Service.Location()).Hour(),
		HasSnapshot: view.HasSnapshot,
		Stale:       view.LastSyncedStale,
		Workout:     todayWorkoutTitle(training.Entries, today.Date, h.Service.Location()),
	}
	if s := today.Snapshot; s != nil {
		nudge.Steps, nudge.Exercise = s.StepsWatch, s.ExerciseMinutes
		if nudge.Steps == nil {
			nudge.Steps = s.StepsPhone
		}
	}
	if c := today.HealthCycle; c != nil {
		nudge.StepTarget = c.StepTarget
	}
	waterTotal, waterTaps, err := h.Service.Repo.HealthWaterDay(today.Date)
	if err != nil {
		return fail(err)
	}
	water := buildHealthWater(today.HealthCycle, waterTotal, waterTaps, -1)
	waterName, err := h.Service.Repo.GetSetting(waterChecklistKey)
	if err != nil {
		return fail(err)
	}
	rows := buildChecklistRows(items, view)
	if waterName != "" {
		rows = append(rows, waterChecklistRow(waterName, water))
	}
	return HealthData{
		Page:          "health",
		HealthGoals:   healthGoals,
		HealthTasks:   healthTasks,
		Mission:       mission,
		BodyRhythm:    bodyRhythm,
		Today:         view,
		Weight:        buildHealthWeight(weights, cycleStart, h.Service.Now(), h.Service.Location()),
		Checklist:     rows,
		ChecklistDone: checklistDone(rows),
		Water:         water,
		Nudge:         nudgeUnlessErr(buildHealthNudge(nudge), trainingErr),
	}, true
}

func (h *Handler) archive(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	allTasks, err := h.Service.Repo.ListTasks(true)
	if err != nil {
		serverError(w, err)
		return
	}
	allProjects, err := h.Service.Repo.ListProjects(true)
	if err != nil {
		serverError(w, err)
		return
	}
	allGoals, err := h.Service.Repo.ListGoals(true)
	if err != nil {
		serverError(w, err)
		return
	}
	tasks := make([]models.Task, 0)
	for _, task := range allTasks {
		if task.ArchivedAt != "" {
			tasks = append(tasks, task)
		}
	}
	projects := make([]models.ProjectWithProgress, 0)
	for _, project := range allProjects {
		if project.Project.ArchivedAt != "" || project.Project.Status == "archived" {
			projects = append(projects, project)
		}
	}
	goals := make([]models.GoalWithProgress, 0)
	for _, goal := range allGoals {
		if goal.Goal.ArchivedAt != "" || goal.Goal.Status == "archived" {
			goals = append(goals, goal)
		}
	}
	h.render(w, "archive.html", ArchiveData{Page: "archive", Tasks: tasks, Projects: projects, Goals: goals})
}

func (h *Handler) settings(w http.ResponseWriter, r *http.Request, segments []string) {
	if len(segments) == 2 && segments[1] == "prayer" {
		if r.Method != http.MethodPost {
			methodNotAllowed(w)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "the prayer settings form could not be read", http.StatusBadRequest)
			return
		}
		if err := h.Service.SavePrayerConfig(r.Form); err != nil {
			if _, ok := services.UserMessage(err); ok {
				userError(w, err, http.StatusBadRequest, "")
			} else {
				serverError(w, err)
			}
			return
		}
		http.Redirect(w, r, "/settings#prayer", http.StatusSeeOther)
		return
	}
	// GET and HEAD /settings/jobs: the read-only job list (GYST-200 J5).
	if len(segments) == 2 && segments[1] == "jobs" {
		h.jobsPage(w, r)
		return
	}
	// POST /settings/ai: save or remove the AI provider settings and key
	// (GYST-169). Needs the password again.
	if len(segments) == 2 && segments[1] == "ai" {
		h.aiSettingsPost(w, r)
		return
	}
	// POST /settings/ai/correct: lower one held AI amount to what the Console
	// shows (GYST-199). Needs the password again.
	if len(segments) == 3 && segments[1] == "ai" && segments[2] == "correct" {
		h.aiSpendCorrectPost(w, r)
		return
	}
	// POST /settings/secretary: turn the Secretary on or off (GYST-256). Needs the
	// password again.
	if len(segments) == 2 && segments[1] == "secretary" {
		h.secretarySwitchPost(w, r)
		return
	}
	// POST /settings/secretary-mail: the mail switch, the owner's standing
	// authorization for mail headers (GYST-323). Needs the password again.
	if len(segments) == 2 && segments[1] == "secretary-mail" {
		h.secretaryMailPost(w, r)
		return
	}
	// POST /settings/integrations/revoke and /on: switch an integration off or
	// on again (GYST-201). Each needs the password on that request.
	if len(segments) == 3 && segments[1] == "integrations" && (segments[2] == "revoke" || segments[2] == "on") {
		h.integrationsPost(w, r, segments[2] == "on")
		return
	}
	// POST /settings/integrations/write: the company mailbox's send permission (GYST-325).
	if len(segments) == 3 && segments[1] == "integrations" && segments[2] == "write" {
		h.integrationsWritePost(w, r)
		return
	}
	// POST /settings/integrations/connect and /test: start an account's sign-in at
	// the provider, and one read-only connection test (GYST-291).
	if len(segments) == 3 && segments[1] == "integrations" && (segments[2] == "connect" || segments[2] == "test") {
		h.integrationsConnectPost(w, r, segments[2] == "test")
		return
	}
	// POST /settings/integrations/client and /client/remove: a grant's OAuth
	// client pair (GYST-290). Each needs the password on that request.
	if len(segments) >= 3 && len(segments) <= 4 && segments[1] == "integrations" && segments[2] == "client" &&
		(len(segments) == 3 || segments[3] == "remove") {
		h.integrationsClientPost(w, r, len(segments) == 4)
		return
	}
	// POST /settings/sessions/revoke-all: sign out every device, this one
	// included. Behind the session guard (not auth-exempt) and the
	// same-origin guard; GET is 405.
	if len(segments) == 3 && segments[1] == "sessions" && segments[2] == "revoke-all" {
		h.revokeAllSessions(w, r)
		return
	}
	// POST /settings/calendar-token — generate/rotate or revoke the feed token.
	if len(segments) == 2 && segments[1] == "calendar-token" {
		if r.Method != http.MethodPost {
			methodNotAllowed(w)
			return
		}
		if r.FormValue("action") == "revoke" {
			if err := h.Service.RevokeCalendarToken(); err != nil {
				serverError(w, err)
				return
			}
		} else if _, err := h.Service.GenerateCalendarToken(); err != nil {
			serverError(w, err)
			return
		}
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}

	if len(segments) != 1 {
		notFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	h.renderSettings(w, r, http.StatusOK, aiForm{Notice: aiNotice(r.URL.Query().Get("ai")), SpendNotice: spendNotice(r.URL.Query().Get("spend")), SecretaryNotice: secretaryNotice(r.URL.Query().Get("secretary")), IntegrationsNotice: integrationsNotice(r.URL.Query().Get("integrations"))})
}

// roadmaps handles the multiple-roadmaps entity: create, edit, set-as-dashboard.
func (h *Handler) roadmaps(w http.ResponseWriter, r *http.Request, segments []string) {
	if len(segments) == 2 && segments[1] == "new" {
		h.newRoadmap(w, r)
		return
	}

	id, ok := parseID(segmentAt(segments, 1))
	if !ok {
		notFound(w, r)
		return
	}
	if len(segments) == 3 {
		switch segments[2] {
		case "edit":
			h.editRoadmap(w, r, id)
			return
		case "feature":
			if r.Method != http.MethodPost {
				methodNotAllowed(w)
				return
			}
			if err := h.Service.Repo.SetFeaturedRoadmap(id); err != nil {
				serverError(w, err)
				return
			}
			redirectBack(w, r, "/")
			return
		case "archive":
			if r.Method != http.MethodPost {
				methodNotAllowed(w)
				return
			}
			if err := h.Service.Repo.ArchiveRoadmap(id); err != nil {
				serverError(w, err)
				return
			}
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
	}
	notFound(w, r)
}

func roadmapFromRequest(r *http.Request) (models.Roadmap, error) {
	if err := r.ParseForm(); err != nil {
		return models.Roadmap{}, err
	}
	return models.Roadmap{
		Name:        strings.TrimSpace(r.FormValue("name")),
		Description: strings.TrimSpace(r.FormValue("description")),
		Priority:    parseIntForm(r.FormValue("priority"), 0),
		Status:      cleanForm(r.FormValue("status"), "active"),
		Privacy:     cleanForm(r.FormValue("privacy"), "private"),
		Icon:        cleanForm(r.FormValue("icon"), "rocket"),
		Color:       cleanForm(r.FormValue("color"), "cyan"),
		Featured:    r.FormValue("featured") == "on",
	}, nil
}

func (h *Handler) newRoadmap(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		h.render(w, "roadmap_form.html", RoadmapFormData{
			Page:    "roadmap",
			Title:   "New Roadmap",
			Action:  "/roadmaps/new",
			Roadmap: models.Roadmap{Status: "active", Privacy: "private", Icon: "rocket", Color: "cyan", Priority: 5},
		})
	case http.MethodPost:
		roadmap, err := roadmapFromRequest(r)
		if err != nil {
			serverError(w, err)
			return
		}
		if roadmap.Name == "" {
			http.Redirect(w, r, "/roadmaps/new", http.StatusSeeOther)
			return
		}
		if err := h.Service.Repo.CreateRoadmap(&roadmap); err != nil {
			serverError(w, err)
			return
		}
		http.Redirect(w, r, "/roadmap?roadmap="+strconv.FormatInt(roadmap.ID, 10), http.StatusSeeOther)
	default:
		methodNotAllowed(w)
	}
}

func (h *Handler) editRoadmap(w http.ResponseWriter, r *http.Request, id int64) {
	switch r.Method {
	case http.MethodGet:
		roadmap, err := h.Service.Repo.GetRoadmap(id)
		if err != nil {
			notFoundOrError(w, err)
			return
		}
		h.render(w, "roadmap_form.html", RoadmapFormData{
			Page:    "roadmap",
			Title:   "Edit Roadmap",
			Action:  fmt.Sprintf("/roadmaps/%d/edit", id),
			Roadmap: roadmap,
			IsEdit:  true,
		})
	case http.MethodPost:
		roadmap, err := roadmapFromRequest(r)
		if err != nil {
			serverError(w, err)
			return
		}
		roadmap.ID = id
		if err := h.Service.Repo.UpdateRoadmap(&roadmap); err != nil {
			serverError(w, err)
			return
		}
		http.Redirect(w, r, "/roadmap?roadmap="+strconv.FormatInt(id, 10), http.StatusSeeOther)
	default:
		methodNotAllowed(w)
	}
}

func (h *Handler) roadmap(w http.ResponseWriter, r *http.Request, segments []string) {
	if len(segments) == 1 {
		if r.Method != http.MethodGet {
			methodNotAllowed(w)
			return
		}
		selectedRoadmapID, _ := parseID(r.URL.Query().Get("roadmap"))
		data, err := h.Service.Roadmap(selectedRoadmapID)
		if err != nil {
			serverError(w, err)
			return
		}
		h.render(w, "roadmap.html", data)
		return
	}

	switch segments[1] {
	case "import":
		h.importRoadmap(w, r)
	case "export":
		h.exportRoadmap(w, r, segments)
	case "weekly-review":
		h.createRoadmapWeeklyReview(w, r)
	case "projects":
		h.roadmapProjects(w, r, segments)
	case "milestones":
		h.roadmapMilestones(w, r, segments)
	default:
		notFound(w, r)
	}
}

func (h *Handler) importRoadmap(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if err := r.ParseForm(); err != nil {
		serverError(w, err)
		return
	}
	source := strings.TrimSpace(r.FormValue("markdown"))
	if source == "" {
		http.Redirect(w, r, "/roadmap", http.StatusSeeOther)
		return
	}
	if _, err := h.Service.ImportRoadmapMarkdown(source); err != nil {
		if _, ok := services.UserMessage(err); ok {
			userError(w, err, http.StatusUnprocessableEntity, "")
			return
		}
		serverError(w, err)
		return
	}
	http.Redirect(w, r, "/roadmap", http.StatusSeeOther)
}

func (h *Handler) exportRoadmap(w http.ResponseWriter, r *http.Request, segments []string) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	if len(segments) != 3 || (segments[2] != "public" && segments[2] != "private") {
		notFound(w, r)
		return
	}
	public := segments[2] == "public"
	body, err := h.Service.ExportRoadmap(public)
	if err != nil {
		serverError(w, err)
		return
	}
	filename := "ai-engineer-roadmap-private.md"
	if public {
		filename = "ai-engineer-portfolio-summary.md"
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	if _, err := w.Write([]byte(body)); err != nil {
		serverError(w, err)
	}
}

func (h *Handler) createRoadmapWeeklyReview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if err := r.ParseForm(); err != nil {
		serverError(w, err)
		return
	}
	if !formDatesOK(w, r, "week_start") {
		return
	}
	review := models.RoadmapWeeklyReview{
		WeekStart: strings.TrimSpace(r.FormValue("week_start")),
		Finished:  strings.TrimSpace(r.FormValue("finished")),
		Blocked:   strings.TrimSpace(r.FormValue("blocked")),
		NextSteps: strings.TrimSpace(r.FormValue("next_steps")),
	}
	if err := h.Service.CreateRoadmapWeeklyReview(review); err != nil {
		serverError(w, err)
		return
	}
	http.Redirect(w, r, "/roadmap", http.StatusSeeOther)
}

func (h *Handler) roadmapProjects(w http.ResponseWriter, r *http.Request, segments []string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if len(segments) < 4 {
		notFound(w, r)
		return
	}
	projectID, ok := parseID(segments[2])
	if !ok {
		notFound(w, r)
		return
	}

	if len(segments) == 4 && segments[3] == "meta" {
		meta, err := roadmapMetaFromRequest(r, projectID)
		if err != nil {
			serverError(w, err)
			return
		}
		if err := h.Service.Repo.SetRoadmapProjectMeta(meta); err != nil {
			serverError(w, err)
			return
		}
		http.Redirect(w, r, "/roadmap", http.StatusSeeOther)
		return
	}

	if len(segments) != 6 || segments[3] != "items" {
		notFound(w, r)
		return
	}
	itemID, ok := parseID(segments[4])
	if !ok {
		notFound(w, r)
		return
	}
	projectBefore, _ := h.Service.Repo.ProjectByID(projectID)
	itemTitle := "Mission complete"
	if items, err := h.Service.Repo.ProjectItems(projectID); err == nil {
		for _, item := range items {
			if item.ID == itemID {
				itemTitle = item.Title
				break
			}
		}
	}
	action := segments[5]
	var statsBefore models.PlayerStats
	var haveStats bool
	if action == "complete" {
		statsBefore, haveStats = h.statsSnapshot()
	}
	switch action {
	case "complete":
		if err := h.Service.CompleteMission(projectID, itemID); err != nil {
			if refuseCompletion(w, r, err, fmt.Sprintf("/projects/%d", projectID)) {
				return
			}
			serverError(w, err)
			return
		}
	case "reopen":
		if err := h.Service.ReopenMission(projectID, itemID); err != nil {
			serverError(w, err)
			return
		}
	default:
		notFound(w, r)
		return
	}
	if action == "complete" {
		gained, level := h.rewardDelta(statsBefore, haveStats)
		projectAfter, err := h.Service.Repo.ProjectByID(projectID)
		if err == nil && projectBefore.Status != "done" && projectBefore.Status != "completed" && (projectAfter.Status == "done" || projectAfter.Status == "completed") {
			redirectWithCelebration(w, r, "/roadmap", celebration{Kind: "project", Title: projectAfter.Name, XP: gained, Level: level})
			return
		}
		// The Undo route lives under /projects; the toast's return_to brings the
		// user back to /roadmap.
		redirectWithCelebration(w, r, "/roadmap", celebration{
			Kind: "task", Title: itemTitle, XP: gained, Level: level,
			Undo: fmt.Sprintf("/projects/%d/items/%d/undo", projectID, itemID),
		})
		return
	}
	redirectAfter(w, r, "/roadmap")
}

func (h *Handler) roadmapMilestones(w http.ResponseWriter, r *http.Request, segments []string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if len(segments) != 4 {
		notFound(w, r)
		return
	}
	milestoneID, ok := parseID(segments[2])
	if !ok {
		notFound(w, r)
		return
	}
	switch segments[3] {
	case "complete":
		if err := h.Service.Repo.SetRoadmapMilestoneStatus(milestoneID, "completed"); err != nil {
			serverError(w, err)
			return
		}
	case "reopen":
		if err := h.Service.Repo.SetRoadmapMilestoneStatus(milestoneID, "pending"); err != nil {
			serverError(w, err)
			return
		}
	default:
		notFound(w, r)
		return
	}
	redirectAfter(w, r, "/roadmap")
}

func (h *Handler) trackers(w http.ResponseWriter, r *http.Request, segments []string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if len(segments) != 3 || segments[2] != "toggle" {
		notFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		serverError(w, err)
		return
	}
	logDate, err := h.formLocalDate(r.FormValue("log_date"))
	if err != nil {
		invalidDate(w, "log_date")
		return
	}
	// The tracker on Today posts its rendered date. A separately dated
	// request can still log an earlier day.
	ref, _ := url.Parse(sameHostReferer(r, ""))
	// Trailing slashes are the same page: "/today/" and "/" are both Today.
	todayPage := ref != nil && ref.Path != "" && (strings.TrimRight(ref.Path, "/") == "" || strings.TrimRight(ref.Path, "/") == "/today")
	if todayPage && logDate != h.Service.TodayString() && !h.ishaCarryTick(segments[1], logDate) {
		refuseStaleDay(w, r, "/today")
		return
	}
	// GYST-248 c27: the Training gym strip saves a selected day of its displayed
	// week, so log_date cannot tell a fresh page from a stale one. The page
	// names the day it was rendered for; a missing marker is refused too, so an
	// old page or a hand-built post cannot slip past the day check.
	if segments[1] == "gym" && strings.TrimSpace(r.FormValue("render_day")) != h.Service.TodayString() {
		refuseStaleDay(w, r, "/health/training")
		return
	}
	next, err := h.Service.Repo.ToggleTrackerLogByKey(segments[1], logDate)
	if err != nil {
		serverError(w, err)
		return
	}

	if wantsJSON(r) {
		// The toggle write already succeeded, so status is authoritative and the
		// response must be 200 no matter what follows. The recomputed mission
		// scores are best-effort extras: if DailyMission() errors we still return
		// the new status so the client never reverts a persisted change.
		resp := trackerToggleResponse{Status: next}
		if mission, err := h.Service.DailyMission(); err == nil {
			resp.Prayer = &mission.PrayerCompletion
			resp.Athkar = &mission.AthkarCompletion
			resp.Deen = &mission.DeenCompletion
			resp.Gym = &mission.GymWeekCompletion
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if err := json.NewEncoder(w).Encode(resp); err != nil {
			serverError(w, err)
		}
		return
	}
	redirectBack(w, r, "/")
}

// refuseStaleDay answers a tracker write from a page rendered for an earlier
// day. Nothing has been written. A fetch gets 409 so the client can roll back
// and offer a refresh; a form post gets 303 back to the page with stale=day,
// which the destination turns into the same notice (GYST-248 c28).
func refuseStaleDay(w http.ResponseWriter, r *http.Request, fallback string) {
	if wantsJSON(r) {
		http.Error(w, "The app day has changed. Refresh and try again.", http.StatusConflict)
		return
	}
	dest, err := url.Parse(sameHostReferer(r, fallback))
	if err != nil {
		dest = &url.URL{Path: fallback}
	}
	query := dest.Query()
	query.Set("stale", "day")
	dest.RawQuery = query.Encode()
	http.Redirect(w, r, dest.String(), http.StatusSeeOther)
}

// ishaCarryTick is the one stale Today tick GYST-209 lets through (GYST-210):
// Isha for yesterday while yesterday's Isha is still after midnight, before
// Dhuhr. Any other prayer, another date or a winter Isha stays refused.
func (h *Handler) ishaCarryTick(key, logDate string) bool {
	if key != "prayer_isha" {
		return false
	}
	carry, ok, err := h.Service.IshaCarry(h.Service.Now())
	return err == nil && ok && logDate == carry.Date
}

type trackerToggleResponse struct {
	Status string `json:"status"`
	Prayer *int   `json:"prayer,omitempty"`
	Athkar *int   `json:"athkar,omitempty"`
	Deen   *int   `json:"deen,omitempty"`
	Gym    *int   `json:"gym,omitempty"`
}

func wantsJSON(r *http.Request) bool {
	if r.Header.Get("X-Requested-With") == "fetch" {
		return true
	}
	return strings.Contains(r.Header.Get("Accept"), "application/json")
}

// appClock is the application clock; without a service (render tests) it is
// the default system clock.
func (h *Handler) appClock() clock.Clock {
	if h.Service == nil {
		return clock.System()
	}
	return h.Service.Clock
}

func (h *Handler) render(w http.ResponseWriter, page string, data any) {
	h.renderStatus(w, http.StatusOK, page, data)
}

// renderStatus renders a page with an explicit status, for a form re-shown
// with its typed values and an error.
func (h *Handler) renderStatus(w http.ResponseWriter, status int, page string, data any) {
	tmpl, err := h.pageTemplate(page)
	if err != nil {
		serverError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if status != http.StatusOK {
		w.WriteHeader(status)
	}
	if err := tmpl.ExecuteTemplate(w, "layout", data); err != nil {
		serverError(w, err)
	}
}

// pageTemplate parses the shared layout files and one page. renderStatus and
// the lab page (lab_voice.go, which must hold its answer back until the render
// has worked) both start here.
func (h *Handler) pageTemplate(page string) (*template.Template, error) {
	files := []string{
		filepath.Join(h.TemplateDir, "layout.html"),
		filepath.Join(h.TemplateDir, "rocket_route.html"),
		filepath.Join(h.TemplateDir, "ui_icons.html"),
		filepath.Join(h.TemplateDir, "ui_components.html"),
		filepath.Join(h.TemplateDir, "ui_shell.html"),
		filepath.Join(h.TemplateDir, "today_components.html"),
		filepath.Join(h.TemplateDir, "project_components.html"),
		filepath.Join(h.TemplateDir, "health_components.html"),
		filepath.Join(h.TemplateDir, page),
	}
	return template.New("layout.html").Funcs(template.FuncMap{
		"primarySection": primarySection,
		"phoneTab":       phoneTab,
		"projectsArea":   projectsArea,
		"projectCard":    projectCard,
		"join":           strings.Join,
		"joinInts":       joinInts,
		"niceDate":       niceDate,
		"niceDateTime":   h.niceDateTime,
		"niceNumber":     niceNumber,
		"diaryGrams":     diaryGrams,
		"healthTab":      healthTab,
		"coachEnabled":   func() bool { return h.coach() != nil },
		"allPagesLabel":  func() string { return allPagesLabel },
		// deref reads an optional number; templates guard with {{if}} first.
		"deref": func(v *float64) float64 {
			if v == nil {
				return 0
			}
			return *v
		},
		"greeting": func() string {
			return greeting(h.appClock().Now().In(h.appClock().Location()).Hour())
		},
		// Quick capture's Today/Tomorrow chips use the server's local day. With
		// no service (render tests) they are empty and app.js falls back to the
		// browser date.
		"appToday": func() string {
			if h.Service == nil {
				return ""
			}
			return h.Service.TodayString()
		},
		// The application timezone's IANA name, so a page can tell when the
		// server's day has changed (#78).
		"appTimezone": func() string {
			if h.Service == nil {
				return ""
			}
			return h.Service.Location().String()
		},
		// The instant (UTC, RFC 3339) a page's local day ends, from GYST's
		// pinned zone data. app.js compares it with the device clock instead of
		// the device's own zone rules, which may be stale (#193).
		"appDayEnds": func(day string) string {
			if h.Service == nil {
				return ""
			}
			end, err := h.Service.DayEnd(day)
			if err != nil {
				return ""
			}
			return end.Format(time.RFC3339)
		},
		"appTomorrow": func() string {
			if h.Service == nil {
				return ""
			}
			return h.Service.Today().AddDate(0, 0, 1).Format(clock.DateLayout)
		},
		// Loaded-at time in app time for the offline banner (13 §17).
		"appClock": func() string {
			if h.Service == nil {
				return ""
			}
			return h.Service.Now().In(h.Service.Location()).Format("15:04")
		},
		"routeState": models.RouteState,
		"blockLabel": services.BlockTypeLabel,
		"routeDone": func(nodes []models.RouteNode) int {
			done := 0
			for _, node := range nodes {
				if node.State == "done" {
					done++
				}
			}
			return done
		},
		"routeNext": func(nodes []models.RouteNode) string {
			for _, node := range nodes {
				if node.State != "done" && !node.Current {
					return node.Name
				}
			}
			return ""
		},
		"progressWidth": func(value int) template.CSS {
			if value < 0 {
				value = 0
			}
			if value > 100 {
				value = 100
			}
			return template.CSS(strconv.Itoa(value) + "%")
		},
	}).ParseFiles(files...)
}

func taskFromRequest(r *http.Request) (models.Task, error) {
	if err := r.ParseForm(); err != nil {
		return models.Task{}, err
	}
	priority := cleanForm(r.FormValue("priority"), "medium")
	return models.Task{
		Title:         strings.TrimSpace(r.FormValue("title")),
		Description:   strings.TrimSpace(r.FormValue("description")),
		Category:      cleanForm(r.FormValue("category"), "personal"),
		Priority:      priority,
		Status:        cleanForm(r.FormValue("status"), "pending"),
		DueDate:       strings.TrimSpace(r.FormValue("due_date")),
		RepeatType:    cleanForm(r.FormValue("repeat_type"), "none"),
		ReminderTime:  strings.TrimSpace(r.FormValue("reminder_time")),
		StarsReward:   parseIntForm(r.FormValue("stars_reward"), xp.TaskReward(priority)),
		ProofRequired: r.FormValue("proof_required") == "on",
		ProofType:     cleanForm(r.FormValue("proof_type"), "none"),
		ProofURL:      strings.TrimSpace(r.FormValue("proof_url")),
		ProofPath:     strings.TrimSpace(r.FormValue("proof_path")),
	}, nil
}

func projectFromRequest(r *http.Request) (models.Project, error) {
	if err := r.ParseForm(); err != nil {
		return models.Project{}, err
	}
	return models.Project{
		ParentProjectID:    parseInt64Form(r.FormValue("parent_project_id")),
		Name:               strings.TrimSpace(r.FormValue("name")),
		Description:        strings.TrimSpace(r.FormValue("description")),
		Category:           cleanForm(r.FormValue("category"), "other"),
		Color:              cleanForm(r.FormValue("color"), "cyan"),
		ProjectKind:        cleanForm(r.FormValue("project_kind"), "main"),
		Status:             cleanForm(r.FormValue("status"), "active"),
		StartDate:          strings.TrimSpace(r.FormValue("start_date")),
		TargetDate:         strings.TrimSpace(r.FormValue("target_date")),
		Notes:              strings.TrimSpace(r.FormValue("notes")),
		UnlockNotes:        strings.TrimSpace(r.FormValue("unlock_notes")),
		DependsOnProjectID: parseInt64Form(r.FormValue("depends_on_project_id")),
		AutoUnlock:         r.FormValue("auto_unlock") == "on",
		RoadmapID:          parseInt64Form(r.FormValue("roadmap_id")),
	}, nil
}

func projectItemFromRequest(r *http.Request) (models.ProjectItem, error) {
	if err := r.ParseForm(); err != nil {
		return models.ProjectItem{}, err
	}
	sortOrder, _ := strconv.Atoi(r.FormValue("sort_order"))
	priority := cleanForm(r.FormValue("priority"), "medium")
	return models.ProjectItem{
		Title:         strings.TrimSpace(r.FormValue("title")),
		Description:   strings.TrimSpace(r.FormValue("description")),
		Priority:      priority,
		DueDate:       strings.TrimSpace(r.FormValue("due_date")),
		SortOrder:     sortOrder,
		StarsReward:   parseIntForm(r.FormValue("stars_reward"), xp.MissionReward(priority)),
		ProofRequired: r.FormValue("proof_required") == "on",
		ProofType:     cleanForm(r.FormValue("proof_type"), "none"),
		ProofURL:      strings.TrimSpace(r.FormValue("proof_url")),
		ProofPath:     strings.TrimSpace(r.FormValue("proof_path")),
	}, nil
}

func roadmapMetaFromRequest(r *http.Request, projectID int64) (models.RoadmapProjectMeta, error) {
	if err := r.ParseForm(); err != nil {
		return models.RoadmapProjectMeta{}, err
	}
	localOnly := r.FormValue("local_only") == "on"
	return models.RoadmapProjectMeta{
		ProjectID:     projectID,
		ProjectType:   cleanForm(r.FormValue("project_type"), "learning"),
		TagsText:      strings.TrimSpace(r.FormValue("tags")),
		IsPrivate:     r.FormValue("is_private") == "on" || localOnly,
		LocalOnly:     localOnly,
		CurrentFocus:  r.FormValue("current_focus") == "on",
		PublicSummary: strings.TrimSpace(r.FormValue("public_summary")),
	}, nil
}

func goalFromRequest(r *http.Request) (models.Goal, error) {
	if err := r.ParseForm(); err != nil {
		return models.Goal{}, err
	}
	target, _ := strconv.ParseFloat(r.FormValue("target_value"), 64)
	current, _ := strconv.ParseFloat(r.FormValue("current_value"), 64)
	return models.Goal{
		Title:        strings.TrimSpace(r.FormValue("title")),
		Description:  strings.TrimSpace(r.FormValue("description")),
		Type:         cleanForm(r.FormValue("type"), "yearly"),
		Category:     cleanForm(r.FormValue("category"), "personal"),
		TargetValue:  target,
		CurrentValue: current,
		Unit:         cleanForm(r.FormValue("unit"), "tasks"),
		StartDate:    strings.TrimSpace(r.FormValue("start_date")),
		EndDate:      strings.TrimSpace(r.FormValue("end_date")),
		Status:       cleanForm(r.FormValue("status"), "active"),
	}, nil
}

// goalInvalid is a field error from the goal edit form: shown on the form with
// a 400, nothing written.
type goalInvalid string

func (e goalInvalid) Error() string { return string(e) }

// validGoalDate checks one goal date on its own: empty, or a canonical
// YYYY-MM-DD. The start/end order rule (end may equal start, never precede it)
// lives in goalEditFromRequest and the create path, not here (GYST-138; wording
// corrected under GYST-230 from GYST-228, Jay's Q386).
func validGoalDate(value string) bool { return validDueDate(value) }

// goalEditFromRequest reads the editable goal fields. current_value is never
// read: only logged progress writes it. On a goalInvalid error the returned
// goal still holds the typed values.
func goalEditFromRequest(r *http.Request) (models.Goal, error) {
	if err := r.ParseForm(); err != nil {
		return models.Goal{}, err
	}
	goal := models.Goal{
		Title:       strings.TrimSpace(r.FormValue("title")),
		Description: strings.TrimSpace(r.FormValue("description")),
		Type:        cleanForm(r.FormValue("type"), "yearly"),
		Category:    cleanForm(r.FormValue("category"), "personal"),
		Unit:        cleanForm(r.FormValue("unit"), "tasks"),
		StartDate:   strings.TrimSpace(r.FormValue("start_date")),
		EndDate:     strings.TrimSpace(r.FormValue("end_date")),
		Status:      cleanForm(r.FormValue("status"), "active"),
	}
	if raw := strings.TrimSpace(r.FormValue("target_value")); raw != "" {
		parsed, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) || parsed < 0 {
			return goal, goalInvalid("Target must be a number of 0 or more.")
		}
		goal.TargetValue = parsed
	}
	switch {
	case goal.Title == "":
		return goal, goalInvalid("Title is required.")
	case goal.Type != "yearly" && goal.Type != "monthly" && goal.Type != "weekly":
		return goal, goalInvalid("Type must be yearly, monthly or weekly.")
	case !slices.Contains([]string{"health", "coding", "business", "finance", "personal", "other"}, goal.Category):
		return goal, goalInvalid("Category is not one of the listed choices.")
	case goal.Status != "active" && goal.Status != "completed":
		return goal, goalInvalid("Status must be active or completed.")
	case !validGoalDate(goal.StartDate):
		return goal, goalInvalid("Start date must be a valid YYYY-MM-DD date.")
	case !validGoalDate(goal.EndDate):
		return goal, goalInvalid("End date must be a valid YYYY-MM-DD date.")
	case goal.StartDate != "" && goal.EndDate != "" && goal.EndDate < goal.StartDate:
		return goal, goalInvalid("End date must not be before start date.")
	}
	return goal, nil
}

func parseID(value string) (int64, bool) {
	id, err := strconv.ParseInt(value, 10, 64)
	return id, err == nil && id > 0
}

func segmentAt(segments []string, index int) string {
	if index < 0 || index >= len(segments) {
		return ""
	}
	return segments[index]
}

// formLocalDate validates a browser-supplied calendar day (GYST-VN-003). An
// empty value becomes the application's local Today; anything else must be a
// canonical, valid YYYY-MM-DD date.
func (h *Handler) formLocalDate(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return h.Service.TodayString(), nil
	}
	return clock.ParseLocalDate(value)
}

// invalidDate answers a malformed date with 400; nothing has been written.
// parseGoalProgressValue validates a posted goal progress value. A blank or
// garbled value must never become 0 (RULES §3.2: NULL is not 0; GYST-152); a
// typed "0" is a real value and stays valid. The messages are fixed text and
// never echo the input.
func parseGoalProgressValue(raw string) (float64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, &services.UserError{Message: "Enter a progress value."}
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, &services.UserError{Message: "Progress value must be a number, for example 12.5."}
	}
	if value < 0 {
		return 0, &services.UserError{Message: "Progress value must be 0 or more."}
	}
	return value, nil
}

func invalidDate(w http.ResponseWriter, field string) {
	http.Error(w, field+" must be a valid YYYY-MM-DD date", http.StatusBadRequest)
}

// dateField is one stored date shown on an edit form: a label for the notice
// and the stored text.
type dateField struct{ Label, Value string }

// badStoredDateBanner builds the warn notice for stored dates that are not real
// days (GYST-213), or nil when every one is empty or valid. The stored text is
// only ever placed in the banner message, which html/template escapes.
func badStoredDateBanner(fields ...dateField) *UIBanner {
	var parts []string
	for _, f := range fields {
		if validDueDate(f.Value) {
			continue
		}
		parts = append(parts, fmt.Sprintf("The saved %s (%s) is not a real date. Pick a date, or leave it empty to clear it.", f.Label, f.Value))
	}
	if len(parts) == 0 {
		return nil
	}
	return &UIBanner{State: UIState{Kind: "warn", Word: "Check date"}, Message: strings.Join(parts, " ")}
}

// formDatesOK checks the RAW posted value of each named date field: it must be
// exactly empty or a real YYYY-MM-DD day. The check reads the value before any
// TrimSpace, so a padded or whitespace-only value is refused here instead of
// being trimmed into something that looks valid (GYST-213). The first bad field
// is answered with 400 naming it, and the caller returns before any write.
func formDatesOK(w http.ResponseWriter, r *http.Request, fields ...string) bool {
	for _, field := range fields {
		if !validDueDate(r.FormValue(field)) {
			invalidDate(w, field)
			return false
		}
	}
	return true
}

// validDueDate reports whether a task due date is empty or a canonical date.
func validDueDate(value string) bool {
	if value == "" {
		return true
	}
	_, err := clock.ParseLocalDate(value)
	return err == nil
}

func cleanForm(value, fallback string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	return value
}

func parseIntForm(value string, fallback int) int {
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return fallback
	}
	return parsed
}

func parseInt64Form(value string) int64 {
	parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || parsed < 0 {
		return 0
	}
	return parsed
}

func joinInts(values []int, sep string) string {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		parts = append(parts, strconv.Itoa(value))
	}
	return strings.Join(parts, sep)
}

func niceDate(value string) string {
	if value == "" {
		return "No date"
	}
	parsed, err := time.Parse("2006-01-02", value)
	if err != nil {
		return value
	}
	return parsed.Format("Jan 2, 2006")
}

func (h *Handler) niceDateTime(value string) string {
	// SQLite CURRENT_TIMESTAMP stores UTC with seconds and no zone suffix.
	const sqliteTimestamp = "2006-01-02 15:04:05"
	parsed, err := time.Parse(sqliteTimestamp, value)
	if err != nil {
		return value
	}
	// time.Parse also accepts fractional seconds here. Preserve the previous
	// display for those values, which are outside the stored format above.
	if parsed.Format(sqliteTimestamp) == value {
		parsed = parsed.In(h.appClock().Location())
	}
	return parsed.Format("Jan 2, 3:04 PM")
}

func niceNumber(value float64) string {
	if math.Abs(value-math.Round(value)) < 0.0001 {
		return fmt.Sprintf("%.0f", value)
	}
	return fmt.Sprintf("%.1f", value)
}

// greetingFor is the Today page greeting for a local hour.
func greetingFor(hour int) string {
	switch {
	case hour >= 18:
		return "Good evening"
	case hour >= 12:
		return "Good afternoon"
	default:
		return "Good morning"
	}
}

// greeting is the dashboard template's greeting for a local hour.
func greeting(hour int) string {
	switch {
	case hour < 12:
		return "Good Morning, Jay"
	case hour < 17:
		return "Good Afternoon, Jay"
	default:
		return "Good Evening, Jay"
	}
}

// redirectToToday is where every refused stale-day save goes (GYST-209 c8: the
// page reloads to today). return_to and Referer name the stale page, so
// honouring them would show the same out-of-date day again.
func redirectToToday(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/today", http.StatusSeeOther)
}

// redirectBack sends the user back to the page they came from, using only the
// path, query and fragment of a same-host Referer (see sameHostReferer). A
// missing, cross-host or non-local Referer goes to fallback instead.
func redirectBack(w http.ResponseWriter, r *http.Request, fallback string) {
	http.Redirect(w, r, sameHostReferer(r, fallback), http.StatusSeeOther)
}

// safeReturnTo returns the form's return_to value only when it is a same-origin
// path (starts with a single "/"), preventing open-redirects via protocol-
// relative ("//host") or absolute URLs. Returns "" when absent or unsafe.
func safeReturnTo(r *http.Request) string {
	rt := r.FormValue("return_to")
	if !isLocalPath(rt) {
		return ""
	}
	return rt
}

// redirectAfter sends the user back to the exact page+section they acted from.
// It prefers an explicit return_to (carries a #fragment so the browser lands on
// the item), then a same-host Referer, then the fallback — so the no-JS POST never
// dead-ends at the top of a generic list.
func redirectAfter(w http.ResponseWriter, r *http.Request, fallback string) {
	if rt := safeReturnTo(r); rt != "" {
		http.Redirect(w, r, rt, http.StatusSeeOther)
		return
	}
	redirectBack(w, r, fallback)
}

// celebration is what the completion toast is built from after a redirect.
// Kind is "task" or "project"; Undo is the same-origin POST path that reverses
// this completion (empty when no safe reversal exists); XP is the real stars
// gained and Level is the new level when this completion crossed one.
type celebration struct {
	Kind, Title, Undo, Date string
	XP, Level               int
}

const celebrationTitleRunes = 80

func redirectWithCelebration(w http.ResponseWriter, r *http.Request, fallback string, c celebration) {
	destination := safeReturnTo(r)
	if destination == "" {
		destination = fallback
	}
	parsed, err := url.Parse(destination)
	if err != nil {
		parsed, _ = url.Parse(fallback)
	}
	title := []rune(c.Title)
	if len(title) > celebrationTitleRunes {
		title = title[:celebrationTitleRunes]
	}
	query := parsed.Query()
	for _, key := range []string{"celebrate", "celebrate_title", "celebrate_xp", "celebrate_level", "celebrate_undo", "celebrate_date"} {
		query.Del(key)
	}
	query.Set("celebrate", c.Kind)
	query.Set("celebrate_title", string(title))
	query.Set("celebrate_xp", strconv.Itoa(c.XP))
	if c.Level > 0 {
		query.Set("celebrate_level", strconv.Itoa(c.Level))
	}
	if c.Undo != "" {
		query.Set("celebrate_undo", c.Undo)
	}
	if c.Date != "" {
		query.Set("celebrate_date", c.Date)
	}
	parsed.RawQuery = query.Encode()
	http.Redirect(w, r, parsed.String(), http.StatusSeeOther)
}

// statsSnapshot reads the player's totals before a write so the toast can show
// the stars the write really added. ok is false when the read fails; the write
// is still honoured and the toast simply shows no XP.
func (h *Handler) statsSnapshot() (models.PlayerStats, bool) {
	stats, err := h.Service.Repo.PlayerStats()
	return stats, err == nil
}

// rewardDelta returns the stars gained (never negative) and, when the level
// went up, the new level.
func (h *Handler) rewardDelta(before models.PlayerStats, ok bool) (xpGained, level int) {
	if !ok {
		return 0, 0
	}
	after, ok := h.statsSnapshot()
	if !ok {
		return 0, 0
	}
	xpGained = max(0, after.TotalStars-before.TotalStars)
	if after.CurrentLevel > before.CurrentLevel {
		level = after.CurrentLevel
	}
	return xpGained, level
}

func methodNotAllowed(w http.ResponseWriter) {
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
}

// serverError answers 500 with a generic message and the request reference.
// The error itself goes only to the log, through the RequestLog middleware.
//
// GYST-188: for a signed-in browser page view (flagged by markPageView) the answer is the styled
// page in state_pages.go; every other caller gets the plain text it always got.
func serverError(w http.ResponseWriter, err error) {
	noteError(w, err)
	if writeStatePage(w, http.StatusInternalServerError, false) {
		return
	}
	writeError(w, http.StatusInternalServerError, "Something went wrong.", err)
}

func notFoundOrError(w http.ResponseWriter, err error) {
	if errors.Is(err, sql.ErrNoRows) {
		recordNotFound(w)
		return
	}
	serverError(w, err)
}

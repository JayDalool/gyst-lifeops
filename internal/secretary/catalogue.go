package secretary

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/healthcoach"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/services"
)

// allowlist is every tool the Secretary may offer, in offer order. A tool that
// is not named here cannot be registered, however a builder is wired, so adding
// a tool is always a visible, reviewed change to this list and to the literal
// in TestRegistryEqualsAllowlist.
var allowlist = []string{
	"get_health_today", "get_health_plan", "get_weight_trend", "get_training_summary", "get_recent_workouts",
	"get_exercise_progress", "get_hevy_routines", "get_food_products", "get_daily_checklist",
	"get_day_brief", "list_tasks", "list_projects", "get_prayer_times", "get_courses",
	// Labels and one state word per connected account, nothing else (GYST-270).
	"get_connected_accounts",
	// Sender, subject, time and read state of the latest Inbox messages, under the
	// owner's standing authorization (GYST-323). Offered only when Deps.MailList is
	// set: the handler does that for a mail question while the mail switch is On.
	"list_mail",
	// The only two tools that can lead to a write, and only after Jay taps
	// Confirm (GYST-269). Offered only when Deps.Proposer is set.
	"propose_task", "propose_project",
	// A draft for Jay to confirm with his password (GYST-322). Offered only when
	// Deps.MailPropose is set, which is only when a mail transport is wired.
	"propose_mail",
}

// builders produce the specs. A later chunk adds its builder here (see doc.go).
var builders = []func(*Catalogue) []ToolSpec{healthBuilder, coreBuilder, accountsBuilder, mailListBuilder, proposeBuilder}

// hevyBacked are the Health tools that read the Hevy copy. On the Secretary's
// path (and only there) they declare SourceHevy, so a direct workout question
// gets the same freshness check as the brief, and they are wrapped to:
//   - say "unavailable" until a snapshot exists, instead of zeros and empty
//     lists that would read as observed (RULES 3.2);
//   - take as_of and stale from the snapshot that supplied the rows, not from
//     the turn's cached "do not retry" decision, which can predate a refresh
//     that finished late;
//   - clean and cap the workout, routine and exercise names (untrusted text).
//
// The Coach takes HealthTools instead, which has none of this and is unchanged.
var hevyBacked = map[string]bool{"get_training_summary": true, "get_recent_workouts": true, "get_exercise_progress": true, "get_hevy_routines": true}

var hevyValidators = map[string]func(json.RawMessage) error{
	"get_training_summary":  validateObject,
	"get_hevy_routines":     validateObject,
	"get_recent_workouts":   validateCount,
	"get_exercise_progress": validateWeeks,
}

func healthBuilder(c *Catalogue) []ToolSpec {
	specs := healthSpecs(c.deps.Health)
	for i := range specs {
		inner := specs[i].Run
		if !hevyBacked[specs[i].Name] {
			// Secretary only: a list item that holds a key or ID number is left
			// out, and a result with no hit is returned as it is (the Coach's
			// bytes). The wrap is on this copy of the spec, not the Coach's.
			specs[i].Run = func(ctx context.Context, input json.RawMessage) (any, error) {
				v, err := inner(ctx, input)
				if err != nil {
					return nil, err
				}
				return c.hideSensitive(v), nil
			}
			continue
		}
		specs[i].Sources = []string{SourceHevy}
		// Without a Validate, bad input would reach EnsureFresh and could start
		// a Hevy fetch (GYST-164). These set it on the Catalogue's copy only.
		specs[i].Validate = hevyValidators[specs[i].Name]
		specs[i].Run = func(ctx context.Context, input json.RawMessage) (any, error) {
			return c.hevyAnswer(ctx, input, inner)
		}
	}
	return specs
}

// hevyAnswer runs a Hevy-backed tool and decorates its result.
func (c *Catalogue) hevyAnswer(ctx context.Context, input json.RawMessage, inner func(context.Context, json.RawMessage) (any, error)) (any, error) {
	svc := c.deps.Service
	var cache models.TrainingCache
	var v any
	var err error
	// The rows and the timestamp must come from one snapshot: if a refresh
	// lands between reading the stamp and the rows, read again.
	for try := 0; try < 3; try++ {
		before, cerr := svc.Repo.TrainingCache("hevy")
		if cerr != nil {
			return nil, errUnavailable
		}
		if v, err = inner(ctx, input); err != nil {
			return nil, err
		}
		after, cerr := svc.Repo.TrainingCache("hevy")
		if cerr != nil {
			return nil, errUnavailable
		}
		if before.SyncedAt.Equal(after.SyncedAt) {
			cache = after
			break
		}
		cache = after
	}
	if cache.SyncedAt.IsZero() {
		return map[string]any{"available": false, "reason": "no_hevy_data", "as_of": nil, "stale": true}, nil
	}
	// Invalid UTF-8 in a reader's string is marked before marshalling repairs it.
	v, _ = markInvalid(v)
	m, err := asObject(v)
	if err != nil {
		return nil, errUnavailable
	}
	// Hide a hitting list item on the raw text, before cleanNames caps it: a
	// key that crosses the cap would be cut in two and no longer match.
	if pm, ok := c.hideSensitiveDoc(m, m).(map[string]any); ok {
		m = pm
	}
	m["as_of"] = cache.SyncedAt.In(svc.Location()).Format(minuteLayout)
	m["stale"] = svc.Now().Sub(cache.SyncedAt) >= freshLimit[SourceHevy]
	cleanNames(m)
	return m, nil
}

// asObject turns a reader's result into a fresh map[string]any by way of its
// JSON form, so cleaning works on what the model will see and not on the
// adapter's Go types (GYST-164 c5). Numbers stay byte-exact (UseNumber); the
// reader's own value is never changed. A result that is not a JSON object is an
// error: the answer needs as_of and stale, and raw text would skip the cleaning.
func asObject(v any) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	m, ok := out.(map[string]any)
	if !ok {
		return nil, errors.New("not an object")
	}
	return m, nil
}

// cleanNames cleans and caps the free-text names in a Hevy-backed result, at any
// depth and whatever Go type produced it: values under "title" (TitleCap), under
// "name" and "exercise" and the strings of an "exercises" list (NameCap). Every
// other string only loses its hidden characters, as a backstop for a field the
// key list does not know. Keys are not cleaned: result keys are fixed literals
// (doc.go Rules, GYST-170), so a data-keyed map would pass through uncleaned.
func cleanNames(m map[string]any) {
	for k, v := range m {
		m[k] = cleanValue(k, v)
	}
}

// noCap is "no cap" for Clean: no real string is this long.
const noCap = 1 << 30

func cleanValue(key string, v any) any {
	switch x := v.(type) {
	case string:
		switch key {
		case "title":
			t, _ := Clean(x, TitleCap)
			return t
		case "name", "exercise", "exercises":
			t, _ := Clean(x, NameCap)
			return t
		}
		t, _ := Clean(x, noCap)
		return t
	case map[string]any:
		for k, val := range x {
			x[k] = cleanValue(k, val)
		}
		return x
	case []any:
		for i, val := range x {
			x[i] = cleanValue(key, val) // a list keeps its key: "exercises": ["Squat", ...]
		}
		return x
	}
	return v
}

// Deps is what a Catalogue reads. Every field is read-only data access.
type Deps struct {
	Service *services.Service
	// Health is required: the Health tools and the brief's health section read it.
	Health HealthReader
	// Calendar reads the stored copy of the primary calendar (StoredCalendar); nil
	// means connected:false.
	Calendar CalendarReader
	// Mail reads the stored unread count of the company mailbox (GYST-308); nil
	// means the brief says unread: null.
	Mail MailSource
	// Accounts lists the connected accounts for get_connected_accounts. Nil means
	// every service is listed with no accounts and available:false.
	Accounts AccountLister
	// Syncers fills the freshness slots for sources beyond Hevy ("calendar",
	// "mail"). Empty slots report connected:false and never sync.
	Syncers map[string]Syncer
	// Budget is the freshness wait budget per Catalogue (one turn), shared by
	// every EnsureFresh call and counted as time actually spent blocked; 0 means
	// WebBudget.
	Budget time.Duration
	// Proposer stores a proposal for Jay to confirm (GYST-269). Nil means the
	// propose tools are not offered, so a Catalogue built for a GET or for
	// another agent stays read-only.
	Proposer Proposer
	// MailList reads the stored mail headers for list_mail (GYST-323); nil means the
	// tool is not offered. MailOn is checked again inside list_mail's Run, before
	// any read, so a switch turned Off during a turn reads nothing.
	MailList MailLister
	MailOn   func() bool
	// MailPropose offers propose_mail (GYST-322). False until a transport exists.
	MailPropose bool
}

// Catalogue is one turn's set of tools. Build one per turn: freshness is
// checked once per source per Catalogue.
type Catalogue struct {
	deps  Deps
	fresh *Freshener
	specs []ToolSpec
	// skipped counts what this Catalogue left out of its turn (GYST-256): list
	// rows, Health and Hevy rows, brief prunes and the gate stop. The package-wide
	// guard counter is a day total for the logs and cannot say what one turn lost.
	skippedMu sync.Mutex
	skipped   int
	// tainted is set once this turn has read text written by other people (S11):
	// a wrapped calendar title in the day brief, a get_day_brief call or any
	// result that holds an untrusted Envelope. It only ever goes false to true.
	tainted bool // guarded by skippedMu
}

// New builds a Catalogue and checks it against the allowlist.
func New(d Deps) (*Catalogue, error) {
	if d.Service == nil || d.Health == nil {
		return nil, errors.New("secretary: Service and Health are required")
	}
	slots := map[string]Syncer{SourceHevy: HevySyncer(d.Service)}
	for name, s := range d.Syncers {
		if !validSource(name) {
			return nil, fmt.Errorf("secretary: unknown freshness source %q", name)
		}
		slots[name] = s
	}
	c := &Catalogue{deps: d}
	rollGuardDay(d.Service.Clock.TodayString())
	c.fresh = NewFreshener(slots, d.Budget, d.Service.Now)
	var all []ToolSpec
	for _, build := range builders {
		all = append(all, build(c)...)
	}
	specs, err := register(allowlist, all)
	if err != nil {
		return nil, err
	}
	c.specs = specs
	return c, nil
}

// register checks every spec and returns them in allowlist order.
func register(allow []string, specs []ToolSpec) ([]ToolSpec, error) {
	seen := map[string]bool{}
	for _, s := range specs {
		switch {
		case !slices.Contains(allow, s.Name):
			return nil, fmt.Errorf("secretary: tool %q is not on the allowlist", s.Name)
		case seen[s.Name]:
			return nil, fmt.Errorf("secretary: tool %q registered twice", s.Name)
		case s.Description == "":
			return nil, fmt.Errorf("secretary: tool %q has no description", s.Name)
		case s.Run == nil:
			return nil, fmt.Errorf("secretary: tool %q has no Run", s.Name)
		}
		for _, src := range s.Sources {
			if !validSource(src) {
				return nil, fmt.Errorf("secretary: tool %q names unknown source %q", s.Name, src)
			}
		}
		// A tool with Sources is refreshed before it runs, so unchecked input
		// could start a sync (GYST-164). Every such tool must validate.
		if len(s.Sources) > 0 && s.Validate == nil {
			return nil, fmt.Errorf("secretary: tool %q has Sources but no Validate", s.Name)
		}
		seen[s.Name] = true
	}
	out := make([]ToolSpec, 0, len(specs))
	for _, name := range allow {
		for _, s := range specs {
			if s.Name == name {
				out = append(out, s)
			}
		}
	}
	return out, nil
}

// Tools are the tools for one turn, in allowlist order. Each one first checks
// the freshness of the sources it reads (which can start a sync), so Tools is
// for POST paths only: a GET must never call it (Issue #188). Errors the model
// sees are fixed strings.
func (c *Catalogue) Tools() []healthcoach.Tool {
	before := func(ctx context.Context, sources []string) { c.fresh.EnsureFresh(ctx, sources...) }
	out := make([]healthcoach.Tool, 0, len(c.specs))
	for _, s := range c.specs {
		out = append(out, c.gate(s.tool(before)))
	}
	return out
}

// Tainted reports whether this turn has read outside text (S11).
func (c *Catalogue) Tainted() bool {
	c.skippedMu.Lock()
	defer c.skippedMu.Unlock()
	return c.tainted
}

// MarkTainted records that this turn read outside text. The assistant also
// calls it when the history holds a reply whose own turn was tainted, or one with
// no stored flag (fail closed, GYST-337).
func (c *Catalogue) MarkTainted() {
	c.skippedMu.Lock()
	c.tainted = true
	c.skippedMu.Unlock()
}

// Skipped is how many items this Catalogue left out so far (GYST-256). It does
// not count history messages CheckRequest drops: those are not this turn's data.
func (c *Catalogue) Skipped() int {
	c.skippedMu.Lock()
	defer c.skippedMu.Unlock()
	return c.skipped
}

// Freshness is the turn's freshness checker; BuildDayBrief reads it with Peek.
func (c *Catalogue) Freshness() *Freshener { return c.fresh }

// Wait blocks until background syncs this Catalogue started have finished.
func (c *Catalogue) Wait() { c.fresh.Wait() }

// Names lists the registered tools, in offer order.
func (c *Catalogue) Names() []string {
	out := make([]string, 0, len(c.specs))
	for _, s := range c.specs {
		out = append(out, s.Name)
	}
	return out
}

// Clock is the application clock the Catalogue reads dates from.
func (c *Catalogue) Clock() clock.Clock { return c.deps.Service.Clock }

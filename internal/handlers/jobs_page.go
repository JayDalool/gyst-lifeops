package handlers

import (
	"context"
	"net/http"

	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// GET and HEAD /settings/jobs (GYST-200 J5, c6 and c7): a read-only list of the
// job engine. Fixed texts only. Nothing here comes from a row except a code
// word that is looked up in a table below, a count and a local time: no
// subject, id, key, path, address or provider text. No buttons: nothing here
// changes a row.

// JobsGate says whether external sends are open. The runner (J2) is the real
// one; a nil gate means the runner has not started.
type JobsGate interface {
	Gate() services.SendsGate
}

const jobsListLimit = 50

// Fixed text per state, code, kind and origin. An unknown word falls back to a
// neutral sentence, never to the stored word.
var jobStateText = map[string]string{
	repository.JobReady: "Waiting", repository.JobRunning: "Running", repository.JobDone: "Done",
	repository.JobFailed: "Failed", repository.JobUnknown: "Unknown", repository.JobHeld: "Held",
	repository.JobExpired: "Expired",
}

var jobCodeText = map[string]string{
	"":               "",
	"crash":          "The app stopped while it was sending. GYST does not know if it went out.",
	"restored":       "The data was restored while this was open. Open sends were held and are not sent again; any send that may have gone out before is listed under Needs a look.",
	"unknown_effect": "A send may or may not have gone out. It is never sent again by itself.",
	"lost":           "The job kept losing its worker and was stopped.",
	"panic":          "The job hit an internal error.",
	"error":          "The job reported an error and will try again.",
	"store":          "The job could not read or write the database and will try again.",
	"closed":         "Sends were closed, so nothing was sent.",
	"not_connected":  "The provider could not be reached. One more try is planned.",
	"not_sent":       "Nothing was sent.",
	"absent":         "The provider says it did not receive this. It was not sent again.",
	"resolved":       "The provider confirmed it was sent.",
	"mark":           "The send record could not be written, so nothing was sent.",
	"late":           "The time to send had passed, so nothing was sent.",
	"timeout":        "The provider did not answer in time.",
	"status":         "The provider answered with an error.",
	"slot_missed":    "A six-hour run was missed and caught up once.",
	"stale_jobs":     "Some jobs have waited too long.",
}

var jobKindText = map[string]string{
	repository.SlotKind: "Six-hour check",
	"recon.effects":     "Check unknown sends",
	"recon.training":    "Training sync",
	"recon.freshness":   "Stored data check",
	"jobs.prune":        "Clean up old job rows",
}

var jobOriginText = map[string]string{"schedule": "On time", "catch_up": "Caught up after downtime", "service": "Started by the app", "webhook": "Started by an event"}

// Why sends are closed, with the runbook step that opens them. The page names
// the step; it never shows a path.
var jobsClosedText = map[string]string{
	services.ClosedNoFile:      "Sends are closed: the send record file is missing. Jay runs the adopt step in the restore runbook, Part E.",
	services.ClosedOtherFolder: "Sends are closed: this data folder is not the one the send record was made for. Jay runs the adopt step in the restore runbook, Part E.",
	services.ClosedUnreadable:  "Sends are closed: the send record file could not be read. Jay checks it with the restore runbook, Part E.",
	services.ClosedLockBusy:    "Sends are closed: the send record is busy. GYST tries again at the next start; if it stays closed, see the restore runbook, Part E.",
	services.ClosedNoMarkID:    "Sends are closed: this database has no send record. Jay runs the adopt step in the restore runbook, Part E.",
	"not_started":              "Sends are closed: the job runner has not started.",
	"restored_clock":           "Sends are open. The data was restored; work dated before the restore stays held.",
}

type jobLine struct {
	Kind, State, Text, Origin, When, Done string
	Missed                                int
	Unknown, Absent                       int
	CatchUp                               bool
}

type jobsPageData struct {
	Page       string
	ReadError  bool
	SendsOpen  bool
	ClosedText string
	Held       bool
	Counts     repository.JobStateCounts
	NeedsLook  []jobLine
	Waiting    []jobLine
	SlotRuns   []jobLine
	Recent     []jobLine
}

func (h *Handler) jobsPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		methodNotAllowed(w)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	data := jobsPageData{Page: "settings"}
	var gate services.SendsGate
	started := false
	if h.Jobs != nil {
		gate, started = h.Jobs.Gate(), true
	}
	switch {
	case !started:
		data.ClosedText = jobsClosedText["not_started"]
	case !gate.Open:
		data.ClosedText = jobsClosedText[gate.Reason]
		if data.ClosedText == "" {
			data.ClosedText = "Sends are closed. See the restore runbook, Part E."
		}
	default:
		data.SendsOpen = true
		data.Held = gate.Held
	}
	if err := h.loadJobsPage(r.Context(), &data); err != nil {
		data = jobsPageData{Page: "settings", ReadError: true, ClosedText: data.ClosedText, SendsOpen: data.SendsOpen, Held: data.Held}
	}
	h.render(w, "settings_jobs.html", data)
}

func (h *Handler) loadJobsPage(ctx context.Context, d *jobsPageData) error {
	repo := h.Service.Repo
	var err error
	if d.Counts, err = repo.CountJobStates(ctx); err != nil {
		return err
	}
	loc := h.appClock().Location()
	line := func(rows []repository.JobRow, err error) ([]jobLine, error) {
		if err != nil {
			return nil, err
		}
		out := make([]jobLine, 0, len(rows))
		for _, j := range rows {
			l := jobLine{Kind: jobKindText[j.Kind], State: jobStateText[j.State], Text: jobCodeText[j.Code], Origin: jobOriginText[j.Origin],
				When: j.DueAt.In(loc).Format("Jan 2, 2006, 3:04 PM"), Missed: j.Missed, Unknown: j.UnknownEffects, Absent: j.AbsentEffects, CatchUp: j.Origin == "catch_up"}
			if l.Kind == "" {
				l.Kind = "Other job"
			}
			if l.State == "" {
				l.State = "Unknown"
			}
			if l.Text == "" && j.Code != "" {
				l.Text = "See the log for this job."
			}
			if !j.FinishedAt.IsZero() {
				l.Done = j.FinishedAt.In(loc).Format("Jan 2, 2006, 3:04 PM")
			}
			out = append(out, l)
		}
		return out, nil
	}
	if d.NeedsLook, err = line(repo.ListNeedsLook(ctx, jobsListLimit)); err != nil {
		return err
	}
	if d.Waiting, err = line(repo.ListWaiting(ctx, jobsListLimit)); err != nil {
		return err
	}
	if d.SlotRuns, err = line(repo.ListSlotRuns(ctx, 8)); err != nil {
		return err
	}
	d.Recent, err = line(repo.ListRecent(ctx, 10))
	return err
}

// jobsRow is the Settings Data card's link row: how many jobs need a look.
type jobsRow struct {
	Unknown int
	Read    bool // false when the count could not be read: the row then shows no number
}

func (h *Handler) jobsRowFor(ctx context.Context) jobsRow {
	c, err := h.Service.Repo.CountJobStates(ctx)
	if err != nil {
		return jobsRow{}
	}
	return jobsRow{Unknown: c.Unknown, Read: true}
}

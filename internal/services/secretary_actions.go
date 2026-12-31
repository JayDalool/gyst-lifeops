package services

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"lifeops-tracker/internal/approvals"
	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
)

// The two things the Secretary may propose today (GYST-269): one standalone
// task or one new project. Both only add. Nothing here edits, completes,
// archives or deletes (c1), and both are written only from approvals.Confirm,
// on its transaction (ADR 0015: services write, the model never does).

const (
	// KindTaskCreate and KindProjectCreate are the approval kinds.
	KindTaskCreate    = "task.create"
	KindProjectCreate = "project.create"

	secretaryAgent = "secretary"
	maxTitleRunes  = 200
	maxDescRunes   = 2000
)

var (
	errBadPayload = errors.New("invalid proposal payload")

	taskCategories    = map[string]bool{"health": true, "coding": true, "business": true, "finance": true, "personal": true, "other": true}
	projectCategories = map[string]bool{"coding": true, "sim rig": true, "car": true, "health": true, "business": true, "personal": true, "other": true}
	taskPriorities    = map[string]bool{"low": true, "medium": true, "high": true}
)

// SecretaryActions are the approval Actions this package owns, for
// approvals.Service.Register.
func (s *Service) SecretaryActions() []approvals.Action {
	acts := []approvals.Action{&taskCreate{s: s}, &projectCreate{s: s}}
	if s.MailSender != nil {
		// Only with a transport wired (GYST-322): without one a confirmed send could
		// never leave, so the kind does not exist.
		acts = append(acts, &mailSend{s: s})
	}
	return acts
}

// strictDecode reads exactly one JSON object with no unknown field and nothing
// after it.
func strictDecode(raw []byte, into any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return errBadPayload
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errBadPayload
	}
	return nil
}

// cleanText trims s and refuses invalid UTF-8 and control or format characters
// (zero-width, bidi), which would hide text from Jay on the card. multiline
// allows newline and tab. The rune range is checked after trimming.
func cleanText(s string, minRunes, maxRunes int, multiline bool) (string, error) {
	s = strings.TrimSpace(s)
	if !utf8.ValidString(s) {
		return "", errBadPayload
	}
	for _, r := range s {
		if multiline && (r == '\n' || r == '\t') {
			continue
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || !unicode.IsGraphic(r) && r != ' ' {
			return "", errBadPayload
		}
	}
	if n := utf8.RuneCountInString(s); n < minRunes || n > maxRunes {
		return "", errBadPayload
	}
	return s, nil
}

func cleanDate(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	if _, err := clock.ParseLocalDate(s); err != nil {
		return "", errBadPayload
	}
	return s, nil
}

// ---- task.create -------------------------------------------------------------

type taskPayload struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	Category    string `json:"category"`
	Priority    string `json:"priority"`
	DueDate     string `json:"due_date"`
}

type taskCreate struct{ s *Service }

func (*taskCreate) Kind() string                  { return KindTaskCreate }
func (*taskCreate) Agent() string                 { return secretaryAgent }
func (*taskCreate) AllowedWhenTainted() bool      { return true } // an addition, labelled on the card
func (*taskCreate) StepUp() approvals.StepUpLevel { return approvals.StepUpNone }
func (*taskCreate) RefURL(id int64) string        { return "/tasks/" + strconv.FormatInt(id, 10) }

func (*taskCreate) Validate(raw []byte) ([]byte, error) {
	var p taskPayload
	if err := strictDecode(raw, &p); err != nil {
		return nil, err
	}
	var err error
	if p.Title, err = cleanText(p.Title, 1, maxTitleRunes, false); err != nil {
		return nil, err
	}
	if p.Description, err = cleanText(p.Description, 0, maxDescRunes, true); err != nil {
		return nil, err
	}
	if p.Category == "" {
		p.Category = "personal"
	}
	if p.Priority == "" {
		p.Priority = "medium"
	}
	if !taskCategories[p.Category] || !taskPriorities[p.Priority] {
		return nil, errBadPayload
	}
	if p.DueDate, err = cleanDate(p.DueDate); err != nil {
		return nil, err
	}
	return json.Marshal(p)
}

func (*taskCreate) Card(canonical []byte) approvals.CardLines {
	var p taskPayload
	_ = json.Unmarshal(canonical, &p)
	lines := []approvals.CardLine{{Label: "Title", Value: p.Title}}
	if p.Description != "" {
		lines = append(lines, approvals.CardLine{Label: "Notes", Value: p.Description})
	}
	due := "No due date"
	if p.DueDate != "" {
		due = p.DueDate
	}
	lines = append(lines, approvals.CardLine{Label: "Due", Value: due},
		approvals.CardLine{Label: "Priority", Value: p.Priority}, approvals.CardLine{Label: "Category", Value: p.Category})
	return approvals.CardLines{Heading: "Add this task?", Lines: lines}
}

func (a *taskCreate) Apply(ctx context.Context, tx *sql.Tx, p approvals.Proposal) (approvals.Ref, error) {
	var in taskPayload
	if err := strictDecode(p.Payload, &in); err != nil {
		return approvals.Ref{}, err
	}
	task := models.Task{Title: in.Title, Description: in.Description, Category: in.Category, Priority: in.Priority, DueDate: in.DueDate}
	if err := a.s.Repo.CreateTaskTx(tx, &task); err != nil {
		return approvals.Ref{}, err
	}
	// The card's taint must outlive Clear and the history window, so it is kept on
	// the row; list_tasks reads it back (GYST-356). On the Confirm tx: a failed
	// flag write rolls the create back rather than leaving clean-looking card text.
	if p.Tainted {
		if err := a.s.Repo.MarkTaskSecretaryTaintedTx(tx, task.ID); err != nil {
			return approvals.Ref{}, err
		}
	}
	if err := a.s.recordCreate(ctx, tx, p, AuditActionSecretaryTask, "task", task.ID); err != nil {
		return approvals.Ref{}, err
	}
	return approvals.Ref{Type: "task", ID: task.ID, URL: a.RefURL(task.ID)}, nil
}

// ---- project.create ----------------------------------------------------------

type projectPayload struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Category    string `json:"category"`
	StartDate   string `json:"start_date"`
	TargetDate  string `json:"target_date"`
}

type projectCreate struct{ s *Service }

func (*projectCreate) Kind() string                  { return KindProjectCreate }
func (*projectCreate) Agent() string                 { return secretaryAgent }
func (*projectCreate) AllowedWhenTainted() bool      { return true }
func (*projectCreate) StepUp() approvals.StepUpLevel { return approvals.StepUpNone }
func (*projectCreate) RefURL(id int64) string        { return "/projects/" + strconv.FormatInt(id, 10) }

func (*projectCreate) Validate(raw []byte) ([]byte, error) {
	var p projectPayload
	if err := strictDecode(raw, &p); err != nil {
		return nil, err
	}
	var err error
	if p.Name, err = cleanText(p.Name, 1, maxTitleRunes, false); err != nil {
		return nil, err
	}
	if p.Description, err = cleanText(p.Description, 0, maxDescRunes, true); err != nil {
		return nil, err
	}
	if p.Category == "" {
		p.Category = "other"
	}
	if !projectCategories[p.Category] {
		return nil, errBadPayload
	}
	if p.StartDate, err = cleanDate(p.StartDate); err != nil {
		return nil, err
	}
	if p.TargetDate, err = cleanDate(p.TargetDate); err != nil {
		return nil, err
	}
	if p.StartDate != "" && p.TargetDate != "" && p.TargetDate < p.StartDate {
		return nil, errBadPayload
	}
	return json.Marshal(p)
}

func (*projectCreate) Card(canonical []byte) approvals.CardLines {
	var p projectPayload
	_ = json.Unmarshal(canonical, &p)
	lines := []approvals.CardLine{{Label: "Name", Value: p.Name}}
	if p.Description != "" {
		lines = append(lines, approvals.CardLine{Label: "Notes", Value: p.Description})
	}
	if p.StartDate != "" {
		lines = append(lines, approvals.CardLine{Label: "Start", Value: p.StartDate})
	}
	if p.TargetDate != "" {
		lines = append(lines, approvals.CardLine{Label: "Target", Value: p.TargetDate})
	}
	lines = append(lines, approvals.CardLine{Label: "Category", Value: p.Category})
	return approvals.CardLines{Heading: "Add this project?", Lines: lines}
}

func (a *projectCreate) Apply(ctx context.Context, tx *sql.Tx, p approvals.Proposal) (approvals.Ref, error) {
	var in projectPayload
	if err := strictDecode(p.Payload, &in); err != nil {
		return approvals.Ref{}, err
	}
	project := models.Project{Name: in.Name, Description: in.Description, Category: in.Category,
		Status: "active", ProjectKind: "main", StartDate: in.StartDate, TargetDate: in.TargetDate}
	if err := a.s.Repo.CreateProjectTx(tx, &project); err != nil {
		return approvals.Ref{}, err
	}
	// Same as taskCreate.Apply: kept on the row, rolled back with the create (GYST-356).
	if p.Tainted {
		if err := a.s.Repo.MarkProjectSecretaryTaintedTx(tx, project.ID); err != nil {
			return approvals.Ref{}, err
		}
	}
	if err := a.s.recordCreate(ctx, tx, p, AuditActionSecretaryProj, "project", project.ID); err != nil {
		return approvals.Ref{}, err
	}
	return approvals.Ref{Type: "project", ID: project.ID, URL: a.RefURL(project.ID)}, nil
}

// recordCreate writes the create row on the Confirm transaction. Detail is the
// taint flag only: never a title or a name.
func (s *Service) recordCreate(ctx context.Context, tx *sql.Tx, p approvals.Proposal, action, typ string, id int64) error {
	taint := "0"
	if p.Tainted {
		taint = "1"
	}
	ingress := p.Actor.Ingress
	switch ingress {
	case AuditIngressPublic, AuditIngressTailnet, AuditIngressInternal, AuditIngressJob:
	default:
		ingress = AuditIngressInternal
	}
	return s.RecordAuditTx(ctx, tx, repository.AuditEvent{
		ActorType: AuditActorHuman, ActorRef: p.Actor.Ref, Ingress: ingress, Action: action,
		TargetRef: fmt.Sprintf("%s:%d", typ, id), Outcome: AuditOutcomeSuccess,
		Detail: "tainted=" + taint, RequestID: p.Actor.RequestID,
	})
}

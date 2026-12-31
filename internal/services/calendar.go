package services

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"strings"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
)

// calendarFeedDigestKey is the app_settings key holding the hex SHA-256 of the
// private feed token. The token itself is never stored (GYST-220 c1, Jay's
// answer 378: hash it, show it once).
const calendarFeedDigestKey = "calendar_feed_sha256"

// legacyCalendarTokenKey is where builds before GYST-220 kept the token itself.
// Nothing reads it any more, so a row left there opens no feed (c3). Its
// removal from the file is the second GYST-220 PR's startup step and scrub.
const legacyCalendarTokenKey = "calendar_token"

// CalendarEvent is one exportable dated item, source-agnostic so courses,
// projects, and tasks all flow through the same ICS writer.
type CalendarEvent struct {
	UID         string
	Summary     string
	Description string
	URL         string
	Date        string // YYYY-MM-DD (required)
	StartTime   string // HH:MM (optional -> timed event); empty = all-day
	EndTime     string // HH:MM (optional)
}

// ICS line terminator. RFC 5545 requires CRLF; this repo defaults to LF, so it
// is set explicitly and never relies on the source file's newlines.
const icsCRLF = "\r\n"

// icsEscape escapes the characters RFC 5545 reserves in TEXT values.
func icsEscape(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, ";", "\\;")
	s = strings.ReplaceAll(s, ",", "\\,")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\n", "\\n")
	return s
}

func icsCompactDate(d string) string { return strings.ReplaceAll(d, "-", "") }

// nextDay returns the day after a YYYY-MM-DD date (all-day DTEND is exclusive).
func nextDay(d string) string {
	t, err := time.Parse("2006-01-02", d)
	if err != nil {
		return d
	}
	return t.AddDate(0, 0, 1).Format("2006-01-02")
}

// addHour returns HH:MM one hour later, clamped at 23:59, for a default DTEND.
func addHour(hm string) string {
	t, err := time.Parse("15:04", hm)
	if err != nil {
		return hm
	}
	end := t.Add(time.Hour)
	if end.Day() != t.Day() {
		return "23:59"
	}
	return end.Format("15:04")
}

// timesFormatOK is the format-only guard for every timed event: the start must
// be exact HH:MM and a given end too.
func timesFormatOK(start, end string) bool {
	if _, err := clock.ParseLocalClock(start); err != nil {
		return false
	}
	if end != "" {
		if _, err := clock.ParseLocalClock(end); err != nil {
			return false
		}
	}
	return true
}

// BuildICS renders a valid VCALENDAR from events. Timed events use floating
// local wall-clock (no TZID needed): for a single-user app the viewer's
// calendar renders them in the local zone, which is the application timezone
// named in X-WR-TIMEZONE. All-day items use VALUE=DATE. now is the DTSTAMP
// instant.
func BuildICS(events []CalendarEvent, baseURL string, now time.Time, timezone string) string {
	stamp := now.UTC().Format("20060102T150405Z")
	var b strings.Builder
	write := func(line string) { b.WriteString(line); b.WriteString(icsCRLF) }

	write("BEGIN:VCALENDAR")
	write("VERSION:2.0")
	write("PRODID:-//GYST LifeOps//Calendar Export//EN")
	write("CALSCALE:GREGORIAN")
	write("METHOD:PUBLISH")
	write("X-WR-CALNAME:GYST LifeOps")
	write("X-WR-TIMEZONE:" + timezone)

	for _, e := range events {
		if e.Date == "" {
			continue
		}
		// An event whose date is not a real day (or, all-day, whose exclusive
		// end day is not) is left out: it would emit a broken or injected line
		// (GYST-213). The stored value is untouched.
		if _, err := clock.ParseLocalDate(e.Date); err != nil {
			continue
		}
		if e.StartTime == "" {
			if _, err := clock.ParseLocalDate(nextDay(e.Date)); err != nil {
				continue
			}
		} else if !timesFormatOK(e.StartTime, e.EndTime) {
			// A stored time that is not exactly HH:MM would emit a broken or
			// injected line (GYST-254); leave the event out, change nothing.
			continue
		}
		write("BEGIN:VEVENT")
		write("UID:" + e.UID)
		write("DTSTAMP:" + stamp)
		if e.StartTime != "" {
			start := icsCompactDate(e.Date) + "T" + strings.ReplaceAll(e.StartTime, ":", "") + "00"
			end := e.EndTime
			if end == "" {
				end = addHour(e.StartTime)
			}
			endStamp := icsCompactDate(e.Date) + "T" + strings.ReplaceAll(end, ":", "") + "00"
			write("DTSTART:" + start)
			write("DTEND:" + endStamp)
		} else {
			write("DTSTART;VALUE=DATE:" + icsCompactDate(e.Date))
			write("DTEND;VALUE=DATE:" + icsCompactDate(nextDay(e.Date)))
		}
		write("SUMMARY:" + icsEscape(e.Summary))
		desc := e.Description
		if baseURL != "" && e.URL != "" {
			link := e.URL
			if strings.HasPrefix(link, "/") {
				link = strings.TrimRight(baseURL, "/") + link
			}
			if desc != "" {
				desc += "\n"
			}
			desc += link
		}
		if desc != "" {
			write("DESCRIPTION:" + icsEscape(desc))
		}
		if e.URL != "" && !strings.HasPrefix(e.URL, "/") {
			write("URL:" + icsEscape(e.URL))
		}
		write("END:VEVENT")
	}

	write("END:VCALENDAR")
	return b.String()
}

// --- event gathering -------------------------------------------------------

func courseBlockEvents(blocks []models.LearningBlock) []CalendarEvent {
	events := make([]CalendarEvent, 0, len(blocks))
	for _, b := range blocks {
		if b.DueDate == "" {
			continue
		}
		// The same rule as on save; the effective end is passed on so BuildICS
		// never computes a block's default end itself (GYST-254).
		end, err := clock.BlockEnd(b.StartTime, b.EndTime)
		if err != nil {
			continue
		}
		summary := b.Title
		if b.CourseName != "" {
			summary = b.CourseName + ": " + b.Title
		}
		label := BlockTypeLabel(b.BlockType)
		desc := label
		if b.IsCatchup {
			desc = "Catch-up · " + label
		}
		if b.Notes != "" {
			desc += "\n" + b.Notes
		}
		url := b.URL
		if url == "" {
			url = "/courses"
		}
		events = append(events, CalendarEvent{
			UID:         "block-" + b.UUID + "@gyst",
			Summary:     summary,
			Description: desc,
			URL:         url,
			Date:        b.DueDate,
			StartTime:   b.StartTime,
			EndTime:     end,
		})
	}
	return events
}

// CoursesICS exports course learning blocks. courseID == 0 covers all courses.
func (s *Service) CoursesICS(courseID int64, baseURL string) (string, error) {
	blocks, err := s.Repo.CalendarBlocks(courseID)
	if err != nil {
		return "", err
	}
	return BuildICS(courseBlockEvents(blocks), baseURL, s.Now(), s.Location().String()), nil
}

// projectTaskEvents gathers project target dates and one-time task due dates.
// Reminders are not emitted separately: a reminder is a task and would
// double-emit under the same item, so the task due-date covers it.
func (s *Service) projectTaskEvents() ([]CalendarEvent, error) {
	var events []CalendarEvent

	projects, err := s.Repo.ListProjects(false)
	if err != nil {
		return nil, err
	}
	tasks, err := s.Repo.ListTasks(false)
	if err != nil {
		return nil, err
	}
	items, err := s.Repo.ProjectItemDeadlines()
	if err != nil {
		return nil, err
	}
	milestones, err := s.Repo.MilestoneDeadlines()
	if err != nil {
		return nil, err
	}

	// Privacy is read AFTER the project, item and milestone reads it is applied
	// to, so a project made (or imported) private in between is still hidden.
	// A lookup failure fails the whole feed: no feed beats a leaky feed.
	if s.calendarAfterReads != nil {
		s.calendarAfterReads()
	}
	privacy, err := s.Repo.EffectiveProjectPrivacy()
	if err != nil {
		return nil, err
	}
	hidden := func(projectID int64) bool { return privacy[projectID].Hidden() }

	for _, p := range projects {
		pr := p.Project
		if pr.TargetDate == "" || pr.Status == "archived" || hidden(pr.ID) {
			continue
		}
		events = append(events, CalendarEvent{
			UID:         "project-" + pr.UUID + "@gyst",
			Summary:     "Target: " + pr.Name,
			Description: "Project target date",
			URL:         "/projects/" + itoa(pr.ID),
			Date:        pr.TargetDate,
		})
	}

	for _, t := range tasks {
		if t.DueDate == "" || t.RepeatType != "none" || t.Status != "pending" {
			continue
		}
		events = append(events, CalendarEvent{
			UID:         "task-" + t.UUID + "@gyst",
			Summary:     t.Title,
			Description: "Task due",
			URL:         "/tasks/" + itoa(t.ID),
			Date:        t.DueDate,
		})
	}

	// Project mission items with a due date.
	for _, it := range items {
		if hidden(it.ProjectID) {
			continue
		}
		events = append(events, CalendarEvent{
			UID:         "item-" + it.UUID + "@gyst",
			Summary:     it.Title,
			Description: "Mission · " + it.ProjectName,
			URL:         "/projects/" + itoa(it.ProjectID),
			Date:        it.DueDate,
		})
	}

	// Roadmap milestones with a due date.
	for _, m := range milestones {
		if hidden(m.ProjectID) {
			continue
		}
		events = append(events, CalendarEvent{
			UID:         "milestone-" + m.UUID + "@gyst",
			Summary:     m.Title,
			Description: "Milestone · " + m.ProjectName,
			URL:         "/projects/" + itoa(m.ProjectID),
			Date:        m.DueDate,
		})
	}

	// Standalone reminders (task-derived reminders are skipped — they duplicate
	// the source task already emitted above).
	reminders, err := s.Repo.ReminderDeadlines()
	if err != nil {
		return nil, err
	}
	for _, rm := range reminders {
		events = append(events, CalendarEvent{
			UID:         "reminder-" + rm.UUID + "@gyst",
			Summary:     rm.Title,
			Description: "Reminder",
			URL:         "/reminders",
			Date:        rm.DueDate,
			StartTime:   rm.Time,
		})
	}
	return events, nil
}

// --- private feed token ----------------------------------------------------

// calendarFeedDigest is the stored form of a feed token: lowercase hex SHA-256.
// The token is 32 random bytes, so a plain hash is enough; there is nothing to
// guess that a slow hash would protect.
func calendarFeedDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// CalendarFeedOn reports whether a feed digest is stored. Settings shows on or
// off from this; it has no token to show (GYST-220 c1).
func (s *Service) CalendarFeedOn() (bool, error) {
	digest, err := s.Repo.GetSetting(calendarFeedDigestKey)
	return digest != "", err
}

// ValidCalendarFeedToken hashes the token from the feed URL and compares the
// two digests in constant time. Empty, unset, unreadable or wrong-length
// digests never match (GYST-220 c6), and the legacy plaintext row is never read.
func (s *Service) ValidCalendarFeedToken(token string) bool {
	if token == "" {
		return false
	}
	stored, err := s.Repo.GetSetting(calendarFeedDigestKey)
	if err != nil || len(stored) != sha256.Size*2 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(stored), []byte(calendarFeedDigest(token))) == 1
}

// GenerateCalendarToken makes a new feed token and stores only its digest,
// with its create or replace audit row in the same transaction. The token is
// returned once, for the one page that shows the links, and is kept nowhere.
// who carries the actor, ingress, target and request id of the row; the action,
// outcome and detail are set here.
func (s *Service) GenerateCalendarToken(ctx context.Context, who repository.AuditEvent) (string, repository.CalendarFeedChange, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	token := hex.EncodeToString(buf)
	change, err := s.changeCalendarFeed(ctx, calendarFeedDigest(token), who, map[repository.CalendarFeedChange]string{
		repository.CalendarFeedCreated:  AuditActionCalendarFeedCreate,
		repository.CalendarFeedReplaced: AuditActionCalendarFeedReplace,
	})
	if err != nil {
		return "", "", err
	}
	return token, change, nil
}

// RevokeCalendarToken deletes the feed digest, so every old link 404s, with its
// revoke row in the same transaction. A revoke when the feed is already off
// changes nothing and writes one revoke row with detail "already off".
func (s *Service) RevokeCalendarToken(ctx context.Context, who repository.AuditEvent) (repository.CalendarFeedChange, error) {
	return s.changeCalendarFeed(ctx, "", who, map[repository.CalendarFeedChange]string{
		repository.CalendarFeedRevoked:    AuditActionCalendarFeedRevoke,
		repository.CalendarFeedAlreadyOff: AuditActionCalendarFeedRevoke,
	})
}

// changeCalendarFeed validates the audit row of each possible result before
// the transaction starts, so a bad row is refused without taking the write
// lock, then hands them to the one transaction that picks the right one.
func (s *Service) changeCalendarFeed(ctx context.Context, digest string, who repository.AuditEvent, actions map[repository.CalendarFeedChange]string) (repository.CalendarFeedChange, error) {
	rows := make(map[repository.CalendarFeedChange]repository.AuditEvent, len(actions))
	for change, action := range actions {
		e := who
		e.Action, e.Outcome, e.Detail = action, AuditOutcomeSuccess, ""
		if change == repository.CalendarFeedAlreadyOff {
			e.Detail = "already off"
		}
		row, err := s.preparedAudit(e)
		if err != nil {
			return "", err
		}
		rows[change] = row
	}
	return s.Repo.ChangeCalendarFeed(ctx, calendarFeedDigestKey, digest, rows)
}

// ProjectsICS exports project target dates and task deadlines.
func (s *Service) ProjectsICS(baseURL string) (string, error) {
	events, err := s.projectTaskEvents()
	if err != nil {
		return "", err
	}
	return BuildICS(events, baseURL, s.Now(), s.Location().String()), nil
}

// AllICS is the unified feed: courses + projects + tasks.
func (s *Service) AllICS(baseURL string) (string, error) {
	blocks, err := s.Repo.CalendarBlocks(0)
	if err != nil {
		return "", err
	}
	events := courseBlockEvents(blocks)
	pt, err := s.projectTaskEvents()
	if err != nil {
		return "", err
	}
	events = append(events, pt...)
	return BuildICS(events, baseURL, s.Now(), s.Location().String()), nil
}

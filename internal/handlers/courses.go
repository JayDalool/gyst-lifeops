package handlers

import (
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/services"
)

type CourseListData struct {
	Page             string
	Courses          []models.CourseWithProgress
	BaseURL          string
	AllowPublicFeeds bool
}

type CourseDetailData struct {
	Page             string
	Course           models.Course
	Blocks           []models.LearningBlock
	Catchups         []models.LearningBlock
	BlockTypeOptions []services.BlockTypeOption
	Today            string
	BaseURL          string
	AllowPublicFeeds bool
}

type CourseFormData struct {
	Page   string
	Title  string
	Action string
	Course models.Course
	IsEdit bool
	// Error is a fixed-text notice: on edit it says a saved date is not a real
	// date (GYST-213). The stored text is shown escaped by html/template.
	Error *UIBanner
}

// courses dispatches everything under /courses, matching the .ics sub-routes
// before parsing a segment as an ID.
func (h *Handler) courses(w http.ResponseWriter, r *http.Request, segments []string) {
	if len(segments) == 1 {
		h.courseList(w, r)
		return
	}
	if len(segments) == 2 && segments[1] == "new" {
		h.newCourse(w, r)
		return
	}
	if len(segments) == 2 && segments[1] == "calendar.ics" {
		h.coursesCalendarICS(w, r)
		return
	}

	id, ok := parseID(segmentAt(segments, 1))
	if !ok {
		notFound(w, r)
		return
	}

	if len(segments) == 2 {
		h.courseDetail(w, r, id)
		return
	}
	if len(segments) == 3 && segments[2] == "calendar.ics" {
		h.courseCalendarICS(w, r, id)
		return
	}

	switch segments[2] {
	case "edit":
		h.editCourse(w, r, id)
	case "status":
		h.courseStatus(w, r, id)
	case "archive":
		h.archiveCourse(w, r, id)
	case "blocks":
		h.courseBlocks(w, r, id, segments)
	default:
		notFound(w, r)
	}
}

func (h *Handler) courseList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	deck, err := h.Service.CourseDeck()
	if err != nil {
		serverError(w, err)
		return
	}
	h.render(w, "courses_list.html", CourseListData{
		Page:             "courses",
		Courses:          deck,
		BaseURL:          requestBaseURL(r),
		AllowPublicFeeds: h.AllowPublicFeeds,
	})
}

func (h *Handler) courseDetail(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	course, blocks, err := h.Service.CourseDetail(id)
	if errors.Is(err, sql.ErrNoRows) {
		notFound(w, r)
		return
	}
	if err != nil {
		serverError(w, err)
		return
	}
	var catchups []models.LearningBlock
	for _, b := range blocks {
		if b.IsCatchup && b.Status == "pending" {
			catchups = append(catchups, b)
		}
	}
	h.render(w, "course_detail.html", CourseDetailData{
		Page:             "courses",
		Course:           course,
		Blocks:           blocks,
		Catchups:         catchups,
		BlockTypeOptions: services.BlockTypeOptions(),
		Today:            h.Service.TodayString(),
		BaseURL:          requestBaseURL(r),
		AllowPublicFeeds: h.AllowPublicFeeds,
	})
}

func (h *Handler) newCourse(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		h.render(w, "course_form.html", CourseFormData{
			Page:   "courses",
			Title:  "New Course",
			Action: "/courses/new",
			Course: models.Course{Status: "active"},
		})
	case http.MethodPost:
		course, err := courseFromRequest(r)
		if err != nil {
			serverError(w, err)
			return
		}
		if !formDatesOK(w, r, "target_date") {
			return
		}
		if err := h.Service.Repo.CreateCourse(&course); err != nil {
			serverError(w, err)
			return
		}
		http.Redirect(w, r, fmt.Sprintf("/courses/%d", course.ID), http.StatusSeeOther)
	default:
		methodNotAllowed(w)
	}
}

func (h *Handler) editCourse(w http.ResponseWriter, r *http.Request, id int64) {
	switch r.Method {
	case http.MethodGet:
		course, err := h.Service.Repo.CourseByID(id)
		if errors.Is(err, sql.ErrNoRows) {
			notFound(w, r)
			return
		}
		if err != nil {
			serverError(w, err)
			return
		}
		h.render(w, "course_form.html", CourseFormData{
			Page:   "courses",
			Title:  "Edit Course",
			Action: fmt.Sprintf("/courses/%d/edit", id),
			Course: course,
			IsEdit: true,
			Error:  badStoredDateBanner(dateField{"target date", course.TargetDate}),
		})
	case http.MethodPost:
		course, err := courseFromRequest(r)
		if err != nil {
			serverError(w, err)
			return
		}
		if !formDatesOK(w, r, "target_date") {
			return
		}
		course.ID = id
		if err := h.Service.Repo.UpdateCourse(&course); err != nil {
			serverError(w, err)
			return
		}
		http.Redirect(w, r, fmt.Sprintf("/courses/%d", id), http.StatusSeeOther)
	default:
		methodNotAllowed(w)
	}
}

func (h *Handler) courseStatus(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	status := cleanForm(r.FormValue("status"), "active")
	if err := h.Service.Repo.SetCourseStatus(id, status); err != nil {
		serverError(w, err)
		return
	}
	redirectAfter(w, r, fmt.Sprintf("/courses/%d", id))
}

func (h *Handler) archiveCourse(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if err := h.Service.Repo.ArchiveCourse(id); err != nil {
		serverError(w, err)
		return
	}
	http.Redirect(w, r, "/courses", http.StatusSeeOther)
}

func (h *Handler) courseBlocks(w http.ResponseWriter, r *http.Request, courseID int64, segments []string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}

	// POST /courses/{id}/blocks  -> create a learning block
	if len(segments) == 3 {
		block, err := learningBlockFromRequest(r)
		if err != nil {
			serverError(w, err)
			return
		}
		if !formDatesOK(w, r, "due_date") {
			return
		}
		if !formBlockTimesOK(w, block) {
			return
		}
		block.CourseID = courseID
		if err := h.Service.Repo.CreateLearningBlock(&block); err != nil {
			serverError(w, err)
			return
		}
		redirectAfter(w, r, fmt.Sprintf("/courses/%d#block-%d", courseID, block.ID))
		return
	}

	// POST /courses/{id}/blocks/{blockID}/{action}
	if len(segments) != 5 {
		notFound(w, r)
		return
	}
	blockID, ok := parseID(segments[3])
	if !ok {
		notFound(w, r)
		return
	}

	switch segments[4] {
	case "complete":
		if err := h.Service.Repo.SetLearningBlockStatus(courseID, blockID, "completed"); err != nil {
			serverError(w, err)
			return
		}
		fallback := fmt.Sprintf("/courses/%d#block-%d", courseID, blockID)
		if block, err := h.Service.Repo.LearningBlockByID(blockID); err == nil && block.CourseID == courseID {
			// Study blocks award no XP, so the toast shows none.
			redirectWithCelebration(w, r, fallback, celebration{
				Kind: "task", Title: block.Title,
				Undo: fmt.Sprintf("/courses/%d/blocks/%d/undo", courseID, blockID),
			})
			return
		}
	case "undo":
		if _, err := h.Service.Repo.UndoLearningBlockCompletion(courseID, blockID); err != nil {
			serverError(w, err)
			return
		}
	case "reopen":
		if err := h.Service.Repo.SetLearningBlockStatus(courseID, blockID, "pending"); err != nil {
			serverError(w, err)
			return
		}
	case "skip":
		if err := h.Service.Repo.SetLearningBlockStatus(courseID, blockID, "skipped"); err != nil {
			serverError(w, err)
			return
		}
	case "postpone":
		block, err := h.Service.Repo.LearningBlockByID(blockID)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && block.CourseID != courseID) {
			notFound(w, r)
			return
		}
		if err != nil {
			serverError(w, err)
			return
		}
		// A block that is not pending is a quiet no-op: the redirect shows the
		// page's true state (GYST-147). Nothing is called, so a bad saved date on
		// such a block cannot turn it into an error.
		if block.Status != "pending" {
			break
		}
		if block.DueDate != "" {
			if _, err := clock.ParseLocalDate(block.DueDate); err != nil {
				http.Error(w, "This block's saved due date is not a real date, so Later cannot move it. Delete the block and add it again with a date.", http.StatusBadRequest)
				return
			}
		}
		newDue := h.Service.CatchupDueDate(block.DueDate)
		if _, err := clock.ParseLocalDate(newDue); err != nil {
			http.Error(w, "due_date cannot move past 9999-12-31", http.StatusBadRequest)
			return
		}
		if _, err := h.Service.Repo.PostponeLearningBlock(courseID, blockID, newDue); err != nil {
			serverError(w, err)
			return
		}
	case "delete":
		if err := h.Service.Repo.DeleteLearningBlock(courseID, blockID); err != nil {
			serverError(w, err)
			return
		}
	default:
		notFound(w, r)
		return
	}
	redirectAfter(w, r, fmt.Sprintf("/courses/%d#block-%d", courseID, blockID))
}

// --- ICS export handlers ---------------------------------------------------

func (h *Handler) writeICS(w http.ResponseWriter, content, filename string) {
	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	w.Header().Set("Content-Disposition", "inline; filename=\""+filename+"\"")
	_, _ = w.Write([]byte(content))
}

// publicFeedsBlocked 404s when the plain (unauthenticated) feeds are disabled.
// Returns true when the caller should stop. The tokenized feeds never call this.
func (h *Handler) publicFeedsBlocked(w http.ResponseWriter, r *http.Request) bool {
	if h.AllowPublicFeeds {
		return false
	}
	notFound(w, r)
	return true
}

func (h *Handler) allCalendarICS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	if h.publicFeedsBlocked(w, r) {
		return
	}
	ics, err := h.Service.AllICS(requestBaseURL(r))
	if err != nil {
		serverError(w, err)
		return
	}
	h.writeICS(w, ics, "gyst.ics")
}

func (h *Handler) coursesCalendarICS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	if h.publicFeedsBlocked(w, r) {
		return
	}
	ics, err := h.Service.CoursesICS(0, requestBaseURL(r))
	if err != nil {
		serverError(w, err)
		return
	}
	h.writeICS(w, ics, "gyst-courses.ics")
}

func (h *Handler) courseCalendarICS(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	if h.publicFeedsBlocked(w, r) {
		return
	}
	ics, err := h.Service.CoursesICS(id, requestBaseURL(r))
	if err != nil {
		serverError(w, err)
		return
	}
	h.writeICS(w, ics, fmt.Sprintf("gyst-course-%d.ics", id))
}

func (h *Handler) projectsCalendarICS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	if h.publicFeedsBlocked(w, r) {
		return
	}
	ics, err := h.Service.ProjectsICS(requestBaseURL(r))
	if err != nil {
		serverError(w, err)
		return
	}
	h.writeICS(w, ics, "gyst-projects.ics")
}

// calendarFeed serves the tokenized, subscription-safe feeds:
//
//	/calendar/feed/{token}.ics           unified
//	/calendar/feed/{token}/courses.ics   courses only
//	/calendar/feed/{token}/projects.ics  projects + tasks
//
// A wrong or absent token 404s (never reveals whether a token exists). These
// bypass app auth on purpose so an external calendar fetcher can reach them; the
// unguessable token is the only gate.
func (h *Handler) calendarFeed(w http.ResponseWriter, r *http.Request, segments []string) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	if len(segments) < 3 || segments[1] != "feed" {
		notFound(w, r)
		return
	}

	var token, scope string
	switch len(segments) {
	case 3: // {token}.ics  -> unified
		if !strings.HasSuffix(segments[2], ".ics") {
			notFound(w, r)
			return
		}
		token = strings.TrimSuffix(segments[2], ".ics")
		scope = "all"
	case 4: // {token}/{scope}.ics
		token = segments[2]
		switch segments[3] {
		case "courses.ics":
			scope = "courses"
		case "projects.ics":
			scope = "projects"
		default:
			notFound(w, r)
			return
		}
	default:
		notFound(w, r)
		return
	}

	if !h.validCalendarToken(token) {
		notFound(w, r)
		return
	}

	base := requestBaseURL(r)
	var ics string
	var err error
	switch scope {
	case "courses":
		ics, err = h.Service.CoursesICS(0, base)
	case "projects":
		ics, err = h.Service.ProjectsICS(base)
	default:
		ics, err = h.Service.AllICS(base)
	}
	if err != nil {
		serverError(w, err)
		return
	}
	h.writeICS(w, ics, "gyst.ics")
}

// validCalendarToken compares the supplied token against the stored one in
// constant time. Empty/unset tokens never validate.
func (h *Handler) validCalendarToken(token string) bool {
	if token == "" {
		return false
	}
	stored, err := h.Service.CalendarToken()
	if err != nil || stored == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(stored), []byte(token)) == 1
}

// --- form parsing + helpers ------------------------------------------------

func courseFromRequest(r *http.Request) (models.Course, error) {
	if err := r.ParseForm(); err != nil {
		return models.Course{}, err
	}
	return models.Course{
		Name:            strings.TrimSpace(r.FormValue("name")),
		Provider:        strings.TrimSpace(r.FormValue("provider")),
		Instructor:      strings.TrimSpace(r.FormValue("instructor")),
		URL:             strings.TrimSpace(r.FormValue("url")),
		Status:          cleanForm(r.FormValue("status"), "active"),
		ProgressPercent: parseIntForm(r.FormValue("progress_percent"), 0),
		TargetDate:      strings.TrimSpace(r.FormValue("target_date")),
		Notes:           strings.TrimSpace(r.FormValue("notes")),
	}, nil
}

func learningBlockFromRequest(r *http.Request) (models.LearningBlock, error) {
	if err := r.ParseForm(); err != nil {
		return models.LearningBlock{}, err
	}
	sortOrder, _ := strconv.Atoi(r.FormValue("sort_order"))
	return models.LearningBlock{
		Title:      strings.TrimSpace(r.FormValue("title")),
		BlockType:  cleanForm(r.FormValue("block_type"), "lesson"),
		Status:     "pending",
		StartTime:  strings.TrimSpace(r.FormValue("start_time")),
		EndTime:    strings.TrimSpace(r.FormValue("end_time")),
		DueDate:    strings.TrimSpace(r.FormValue("due_date")),
		URL:        strings.TrimSpace(r.FormValue("url")),
		RepeatType: cleanForm(r.FormValue("repeat_type"), "none"),
		Notes:      strings.TrimSpace(r.FormValue("notes")),
		SortOrder:  sortOrder,
	}, nil
}

// requestBaseURL reconstructs the public origin so ICS descriptions can link
// back to GYST. Honors a reverse proxy's X-Forwarded-Proto.
func requestBaseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// formBlockTimesOK applies the one block-time rule (clock.BlockEnd) to the
// trimmed form values. A refusal is a 400 that names the field and never echoes
// the value; the caller returns before any write.
func formBlockTimesOK(w http.ResponseWriter, block models.LearningBlock) bool {
	if _, err := clock.BlockEnd(block.StartTime, block.EndTime); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

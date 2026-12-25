package handlers

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"lifeops-tracker/internal/models"
)

func primaryMarkup(t *testing.T, body string) string {
	t.Helper()
	start := strings.Index(body, `<nav aria-label="Primary"`)
	if start < 0 {
		t.Fatal("primary nav absent")
	}
	end := strings.Index(body[start:], "</nav>")
	if end < 0 {
		t.Fatal("primary nav not closed")
	}
	return body[start : start+end]
}
func TestUIShellFiveLinksAndNestedSelection(t *testing.T) {
	h := testHandler(t)
	for _, tt := range []struct{ path, current string }{{"/", "today"}, {"/today", "today"}, {"/projects", "projects"}, {"/projects/new", "projects"}, {"/galaxy", "projects"}, {"/roadmap", "projects"}, {"/health", "health"}, {"/health/plan", "health"}, {"/learn", "learn"}, {"/courses", "learn"}, {"/courses/new", "learn"}, {"/assistant", "assistant"}, {"/more", "more"}, {"/settings", "more"}, {"/tasks/new", "more"}, {"/plan-import", "more"}} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tt.path, nil))
		if rec.Code != 200 {
			t.Fatalf("%s: %d", tt.path, rec.Code)
		}
		nav := primaryMarkup(t, rec.Body.String())
		// Inside Health and Projects the sidebar also lists the area's own
		// sections in a labelled group (#53, approved design C5; #124; Health's
		// four since GYST-174, none current on /health/plan). The five primary
		// destinations and their single current item are checked without it.
		for _, group := range []string{`<div class="gyst-health-sub"`, `<div class="gyst-projects-sub"`} {
			if i := strings.Index(nav, group); i >= 0 {
				end := strings.Index(nav[i:], "</div>")
				nav = nav[:i] + nav[i+end+len("</div>"):]
			}
		}
		// GYST-298: Galaxy's bar is a five-column grid below 1024 px, so it keeps its five links
		// and has no Secretary link (TestGalaxyBarStaysAtFiveLinks).
		links := 6
		if tt.path == "/galaxy" {
			links = 5
		}
		if strings.Count(nav, "<a ") != links || strings.Count(nav, `aria-current="page"`) != 1 {
			t.Fatalf("invalid nav: %s", nav)
		}
		for _, path := range []string{"today", "projects", "health", "learn", "assistant", "more"} {
			if path == "assistant" && tt.path == "/galaxy" {
				continue
			}
			if !strings.Contains(nav, `href="/`+path+`"`) {
				t.Fatalf("missing destination %s", path)
			}
		}
		if !strings.Contains(nav, `href="/`+tt.current+`" aria-current="page"`) {
			t.Fatalf("wrong active state at %s: %s", tt.path, nav)
		}
		if strings.Count(nav, "<svg") != links {
			t.Fatal("navigation icon count must match its links")
		}
		for _, hook := range []string{`data-command-open`, `data-quick-task`, `href="#main-content"`} {
			if !strings.Contains(rec.Body.String(), hook) {
				t.Fatalf("%s lost action %s", tt.path, hook)
			}
		}
	}
}

// GYST-298: below 1024 px Galaxy's own bar is a five-column grid (ui-shell.css), so a sixth link
// would wrap More onto a second row over the canvas. Galaxy is protected (17A): five links, no Secretary.
func TestGalaxyBarStaysAtFiveLinks(t *testing.T) {
	h := testHandler(t)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/galaxy", nil))
	if rec.Code != 200 {
		t.Fatalf("/galaxy: %d", rec.Code)
	}
	nav := primaryMarkup(t, rec.Body.String())
	// The Projects areas group is not one of the bar's five links.
	if i := strings.Index(nav, `<div class="gyst-projects-sub"`); i >= 0 {
		end := strings.Index(nav[i:], "</div>")
		nav = nav[:i] + nav[i+end+len("</div>"):]
	}
	if n := strings.Count(nav, "<a "); n != 5 {
		t.Fatalf("Galaxy's bar must keep five links, got %d: %s", n, nav)
	}
	if strings.Contains(nav, `href="/assistant"`) || strings.Contains(nav, "Secretary") {
		t.Fatalf("Galaxy's bar must not carry the Secretary link: %s", nav)
	}
	if !strings.Contains(nav, `href="/more"`) {
		t.Fatal("Galaxy's bar lost More")
	}
}

func TestMoreMethodAndReachability(t *testing.T) {
	h := testHandler(t)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, "/more", nil))
		if rec.Code != 405 || rec.Header().Get("Allow") != "GET" {
			t.Fatalf("More accepted %s: %d", method, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/more/not-real", nil))
	if rec.Code != 404 {
		t.Fatal("More accepted unknown subroute")
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/more", nil))
	for _, path := range []string{"/health/checklist", "/health/foods", "/health/profile", "/health/more", "/projects", "/courses", "/health", "/health/nutrition", "/health/training", "/health/progress", "/health/plan", "/today", "/tasks", "/reminders", "/monthly", "/galaxy", "/roadmap", "/goals", "/analytics", "/plan-import", "/archive", "/apps", "/settings"} {
		if !strings.Contains(rec.Body.String(), `href="`+path+`"`) {
			t.Fatalf("More missing %s", path)
		}
		dest := httptest.NewRecorder()
		h.ServeHTTP(dest, httptest.NewRequest(http.MethodGet, path, nil))
		if dest.Code != 200 {
			t.Fatalf("More links to broken destination %s", path)
		}
	}
	denied := httptest.NewRecorder()
	h.Authenticated().ServeHTTP(denied, httptest.NewRequest(http.MethodGet, "/more", nil))
	if denied.Code != 303 || !strings.HasPrefix(denied.Header().Get("Location"), "/login") {
		t.Fatalf("More bypassed authentication: %d", denied.Code)
	}
}

// Creation belongs to the corresponding page, while Menu covers destinations.
func TestNavigationCleanupAndContextActions(t *testing.T) {
	h := testHandler(t)
	for _, tc := range []struct{ page, action string }{
		{"/today", "/tasks/new"}, {"/projects", "/projects/new"}, {"/courses", "/courses/new"}, {"/learn", "/courses/new"}, {"/more", "/plan-import"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.page, nil))
		body := rec.Body.String()
		start := strings.Index(body, `<header class="gyst-scope gyst-topbar">`)
		end := strings.Index(body[start:], "</header>")
		header := body[start : start+end]
		if strings.Contains(header, "gyst-add-menu") || strings.Contains(header, "gyst-xp") || !strings.Contains(header, "data-command-open") {
			t.Fatalf("top bar not simplified: %s", header)
		}
		mainStart := strings.Index(body, `<main `)
		mainEnd := strings.Index(body[mainStart:], "</main>")
		if !strings.Contains(body[mainStart:mainStart+mainEnd], `href="`+tc.action+`"`) {
			t.Fatalf("%s lost contextual action %s", tc.page, tc.action)
		}
		if !strings.Contains(primaryMarkup(t, body), "<span>"+allPagesLabel+"</span>") {
			t.Fatal("More label missing")
		}
	}
}

// markupBetween returns the element that starts with open, up to its close tag.
func markupBetween(body, open, close string) string {
	start := strings.Index(body, open)
	if start < 0 {
		return ""
	}
	end := strings.Index(body[start:], close)
	if end < 0 {
		return ""
	}
	return body[start : start+end]
}

func TestProjectsArea(t *testing.T) {
	for page, want := range map[string]string{"projects": "projects", "galaxy": "galaxy", "roadmap": "roadmaps", "roadmaps": "roadmaps", "health": "projects", "": "projects"} {
		if got := projectsArea(page); got != want {
			t.Fatalf("projectsArea(%q) = %q, want %q", page, got, want)
		}
	}
}

// GYST-VN-039 (#124): Projects, Galaxy and Roadmaps are one tap apart. The
// in-page control is on the Galaxy and Roadmaps pages (GYST-177; GYST-186 moved
// Projects to the Tasks hub and GYST-238 put the bar back on Roadmaps). The
// sidebar group is on every Projects page.
func TestProjectsAreaSubNavigation(t *testing.T) {
	h := testHandler(t)
	project := models.Project{Name: "Fictional Orbit", Status: "active", ProjectKind: "main"}
	if err := h.Service.Repo.CreateProject(&project); err != nil {
		t.Fatal(err)
	}
	roadmap := models.Roadmap{Name: "Fictional Route", Status: "active", Privacy: "private"}
	if err := h.Service.Repo.CreateRoadmap(&roadmap); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		path, current string
		inPage        bool
	}{
		{"/projects", "/projects", false},
		{"/projects?status=completed", "/projects", false},
		{"/roadmap", "/roadmap", true},
		{fmt.Sprintf("/roadmap?roadmap=%d", roadmap.ID), "/roadmap", true},
		{fmt.Sprintf("/projects/%d", project.ID), "/projects", false},
		{"/projects/new", "/projects", false},
		{"/roadmaps/new", "/roadmap", true},
		{fmt.Sprintf("/roadmaps/%d/edit", roadmap.ID), "/roadmap", true},
		{"/galaxy", "/galaxy", true},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tt.path, nil))
		if rec.Code != 200 {
			t.Fatalf("%s: %d", tt.path, rec.Code)
		}
		body := rec.Body.String()
		groups := map[string]string{"sidebar": markupBetween(body, `<div class="gyst-projects-sub"`, "</div>")}
		if tt.inPage {
			groups["in-page"] = markupBetween(body, `<nav class="gyst-scope gyst-segments gyst-subnav gyst-projects-subnav" aria-label="Projects areas">`, "</nav>")
		} else if strings.Contains(body, "gyst-projects-subnav") {
			t.Fatalf("%s must not render the in-page Projects control", tt.path)
		}
		for name, group := range groups {
			if group == "" {
				t.Fatalf("%s: %s Projects areas group absent", tt.path, name)
			}
			if strings.Count(group, "<a ") != 3 || strings.Count(group, `aria-current="page"`) != 1 {
				t.Fatalf("%s: %s group needs three links and one current: %s", tt.path, name, group)
			}
			for _, href := range []string{"/projects", "/galaxy", "/roadmap"} {
				if !strings.Contains(group, `href="`+href+`"`) {
					t.Fatalf("%s: %s group missing %s", tt.path, name, href)
				}
			}
			if !strings.Contains(group, `href="`+tt.current+`" aria-current="page"`) {
				t.Fatalf("%s: %s group marks the wrong area: %s", tt.path, name, group)
			}
			if strings.Contains(group, "Development") {
				t.Fatalf("%s: %s group shows Development before it has a destination", tt.path, name)
			}
		}
		if strings.Count(body, `aria-label="Projects areas"`) != len(groups) {
			t.Fatalf("%s: want %d Projects areas groups", tt.path, len(groups))
		}
	}
	// The status filter is no longer a second segmented control. The launcher
	// renders its own segments on every page, so count only what /projects adds.
	base := httptest.NewRecorder()
	h.ServeHTTP(base, httptest.NewRequest(http.MethodGet, "/today", nil))
	shellSegments := strings.Count(base.Body.String(), `class="gyst-segment"`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/projects", nil))
	if !strings.Contains(rec.Body.String(), `<nav class="projects-roadmaps" aria-label="Project status">`) || strings.Count(rec.Body.String(), `class="gyst-segment"`)-shellSegments != 0 {
		t.Fatal("projects status filter must use the pill links, leaving no segmented control (GYST-186 moved the switch to the Tasks hub)")
	}
	for _, path := range []string{"/health", "/today", "/courses"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if strings.Contains(rec.Body.String(), "Projects areas") {
			t.Fatalf("%s must not render the Projects areas navigation", path)
		}
	}
}

// GYST-238: on Roadmaps the bar sits straight after the page head, and the
// phone and tablet rules that make it a 44 px sticky control stay in place.
func TestRoadmapsBarFollowsPageHead(t *testing.T) {
	h := testHandler(t)
	roadmap := models.Roadmap{Name: "Fictional Route", Status: "active", Privacy: "private"}
	if err := h.Service.Repo.CreateRoadmap(&roadmap); err != nil {
		t.Fatal(err)
	}
	bar := "\n</div>\n<nav class=\"gyst-scope gyst-segments gyst-subnav gyst-projects-subnav\""
	for path, head := range map[string]string{
		"/roadmap":      "New roadmap</a>",
		"/roadmaps/new": "Cancel</a>",
		fmt.Sprintf("/roadmaps/%d/edit", roadmap.ID): "Cancel</a>",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), head+bar) {
			t.Fatalf("%s: the bar must directly follow the page head (%d)", path, rec.Code)
		}
	}
	comp, _ := os.ReadFile("../../web/static/css/ui-components.css")
	if !strings.Contains(string(comp), ".gyst-segment { flex: 1; min-height: 44px;") {
		t.Fatal("segments must stay 44 px tall")
	}
	shell, _ := os.ReadFile("../../web/static/css/ui-shell.css")
	s := string(shell)
	i := strings.Index(s, ".gyst-projects-subnav { display: none; }")
	if i < 0 || !strings.HasPrefix(s[strings.LastIndex(s[:i], "@media"):], "@media (min-width: 1024px)") {
		t.Fatal("the bar must be hidden from 1024 px inside the desktop query")
	}
}

// GYST-190: at 200% text on a short portrait phone (375x667, 320x568) the stage clipped zoom-out and Reset view.
// The fix lives in one portrait-phone query; landscape (844x390) and 768px+ must keep the unchanged rules above it.
func TestGalaxyShortPhoneKeepsControlsReachable(t *testing.T) {
	b, _ := os.ReadFile("../../web/static/css/ui-galaxy.css")
	s := string(b)
	i := strings.Index(s, "@media (max-width:767px) and (orientation:portrait) {")
	if i < 0 {
		t.Fatal("short portrait phone query is missing")
	}
	blk := s[i : i+strings.Index(s[i:], "\n}\n")]
	if !strings.Contains(blk, ".galaxy-screen { height:auto; min-height:max(calc(420px - var(--gyst-subnav-clearance,0px))") {
		t.Error("screen must grow (height:auto) on portrait phones so a tall stage is not cut off")
	}
	if !strings.Contains(blk, "min-height:max(calc(280px - var(--gyst-subnav-clearance,0px)), 11rem)") {
		t.Error("stage floor must scale with text size so the controls column fits")
	}
	// c2: the base 52px-clearance rules stay exactly as GYST-177 set them.
	if !strings.Contains(s, "height:max(calc(420px - var(--gyst-subnav-clearance,0px)), calc(100svh - var(--gyst-header-clearance) - var(--gyst-nav-clearance) - var(--gyst-subnav-clearance,0px)));") ||
		!strings.Contains(s, "min-height:calc(280px - var(--gyst-subnav-clearance,0px));") {
		t.Error("base Galaxy stage rules must not change")
	}
}

// GYST-177: the Galaxy bar is static and outside the stage; the stage gives back its height; scene code is untouched.
func TestGalaxyProjectsBarRulesAndSceneFiles(t *testing.T) {
	css, _ := os.ReadFile("../../web/static/css/ui-shell.css")
	s := string(css)
	if !strings.Contains(s, "--gyst-subnav-clearance: 0px") {
		t.Fatal("root clearance must default to 0px so other pages are unchanged")
	}
	if strings.Count(s, "--gyst-subnav-clearance: 52px") != 1 || !strings.Contains(s, ":root body.galaxy-page { --gyst-subnav-clearance: 52px; }") {
		t.Fatal("52px clearance belongs only under body.galaxy-page")
	}
	// the 52px rule must sit inside the below-1024px query
	i := strings.Index(s, "--gyst-subnav-clearance: 52px")
	q := strings.LastIndex(s[:i], "@media")
	if !strings.HasPrefix(s[q:], "@media (max-width: 1023px)") {
		t.Fatalf("clearance is outside the phone and tablet query: %q", s[q:q+40])
	}
	if !strings.Contains(s, ":root body.galaxy-page .gyst-projects-subnav { position: static; margin-inline: max(16px,var(--gyst-safe-left)) max(16px,var(--gyst-safe-right)); }") {
		t.Fatal("Galaxy bar must be static with the safe-area gutter")
	}
	// The screen height in ui-galaxy.css is what actually sizes the stage on phone and tablet.
	gcss, _ := os.ReadFile("../../web/static/css/ui-galaxy.css")
	if !strings.Contains(string(gcss), "max(calc(420px - var(--gyst-subnav-clearance,0px)), calc(100svh - var(--gyst-header-clearance) - var(--gyst-nav-clearance) - var(--gyst-subnav-clearance,0px)))") {
		t.Fatal("Galaxy screen height must subtract the bar clearance")
	}
	if !strings.Contains(string(gcss), "min-height:calc(280px - var(--gyst-subnav-clearance,0px))") {
		t.Fatal("stage floor must give the bar's height back too, or the stage overflows the screen on short viewports")
	}
	// GYST-190: the stage rule in ui-shell.css was dead (ui-galaxy.css out-ranks it); it must stay gone.
	if strings.Contains(s, ".galaxy-stage { height") {
		t.Fatal("ui-shell.css must not size the Galaxy stage; ui-galaxy.css does")
	}
	// GYST-190: the bar wraps at large text, so its real height is measured and written on body.
	app, _ := os.ReadFile("../../web/static/js/app.js")
	as := string(app)
	fi := strings.Index(as, "  function initShellClearance() {")
	if fi < 0 {
		t.Fatal("initShellClearance is missing")
	}
	fe := strings.Index(as[fi:], "\n  }\n")
	if fe < 0 {
		t.Fatal("initShellClearance end not found")
	}
	fn := as[fi : fi+fe+5]
	for _, w := range []string{
		`document.querySelector(".gyst-projects-subnav")`,
		`document.body.classList.contains("galaxy-page")`,
		`document.body.style.setProperty("--gyst-subnav-clearance", Math.ceil(bar.getBoundingClientRect().height) + "px")`,
		`observer.observe(bar)`,
	} {
		if !strings.Contains(fn, w) {
			t.Errorf("initShellClearance must contain %s", w)
		}
	}
	if !strings.Contains(as, "\n    initShellClearance();") {
		t.Error("initShellClearance must still be called")
	}
	if sum := fmt.Sprintf("%x", sha256.Sum256([]byte(fn))); sum != initShellClearanceHash {
		t.Errorf("initShellClearance changed (GYST-190 owns it): %s", sum)
	}
	for _, f := range []string{"galaxy.js", "galaxy-camera.js", "galaxy-gestures.js"} {
		got, err := os.ReadFile("../../web/static/js/" + f)
		if err != nil {
			t.Fatal(err)
		}
		sum := fmt.Sprintf("%x", sha256.Sum256(got))
		if want := galaxySceneHashes[f]; sum != want {
			t.Errorf("%s changed (GYST-177 must not touch it): %s", f, sum)
		}
	}
}

// Hashes of master 17ece2f. A later ticket that edits one of these updates its line on purpose.
var galaxySceneHashes = map[string]string{
	"galaxy.js":          "3dd964566261729bb157c7814065973f62bb126229b47d84697c8727e298541f",
	"galaxy-camera.js":   "1560d2b97f6a34e03a3cf7a3b8212cdcadd8f70af8a83f202cd46fc3fecb05d9",
	"galaxy-gestures.js": "b874c2b7cc445fa0f074873eaa75bb196d4b888f83dea0fb0b43444142b55fda",
}

// app.js is shared by every page, so only initShellClearance is pinned (GYST-190), not the whole file.
const initShellClearanceHash = "29db74d8119cb7e3841135efe044f0ec003140834abd0605893483f50264fd70"

// GYST-347: the zoom/Reset column (top right) must never cover the "Locked" legend label. On phones the legend and status
// are laid out in normal flow along the stage bottom, not pinned to a corner and not sized against a guessed button width.
func TestGalaxyLegendStaysClearOfZoomButtons(t *testing.T) {
	b, _ := os.ReadFile("../../web/static/css/ui-galaxy.css")
	s := string(b)
	i := strings.Index(s, "@media(max-width:767px) {")
	if i < 0 {
		t.Fatal("phone block is missing")
	}
	blk := s[i : i+strings.Index(s[i:], "\n}\n")]
	for _, want := range []string{
		".galaxy-stage { display:flex; flex-direction:column; justify-content:flex-end; }",
		".galaxy-stage canvas { position:absolute; inset:0; }",
		".galaxy-controls { top:12px; bottom:auto; right:12px; display:grid; grid-template-columns:auto auto;",
		".galaxy-controls [data-galaxy-reset] { grid-column:1 / -1; }",
		".galaxy-legend { position:relative;",
		".galaxy-status { position:relative;",
	} {
		if !strings.Contains(blk, want) {
			t.Errorf("phone block must contain %q", want)
		}
	}
	if strings.Contains(blk, "flex-direction:column; align-items:flex-end; gap:6px") {
		t.Error("phone controls must be a two-row block, not one tall column")
	}
	if strings.Contains(s, "6.5rem") || strings.Contains(blk, ".galaxy-legend { top:12px") {
		t.Error("the legend must not be pinned to the top row or sized against an estimated button width")
	}
}

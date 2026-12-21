//go:build !browsercheck

package spendmeter

import (
	"bytes"
	"context"
	"errors"
	"go/build"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
)

// GYST-305: the plain build, which CI runs, keeps exactly the three real
// provider routes and has no way to add a loopback one.

func TestPlainDefaultRoutesAreExactlyThree(t *testing.T) {
	want := []Route{
		{Provider: "anthropic", Scheme: "https", Host: "api.anthropic.com", Path: "/v1/messages"},
		{Provider: "anthropic", Scheme: "https", Host: "api.anthropic.com", Path: "/v1/messages", Query: "beta=true"},
		{Provider: "openai", Scheme: "https", Host: "api.openai.com", Path: "/v1/responses"},
	}
	if got := DefaultRoutes(); !reflect.DeepEqual(got, want) {
		t.Fatalf("DefaultRoutes = %#v, want exactly the three real routes", got)
	}
}

func TestPlainBrowsercheckRoutesNil(t *testing.T) {
	t.Setenv("GYST_BROWSERCHECK_ANTHROPIC_URL", "http://127.0.0.1:1/")
	if got := BrowsercheckRoutes(); got != nil {
		t.Fatalf("BrowsercheckRoutes = %#v, want nil in the plain build", got)
	}
}

func TestPlainMeterRefusesLoopbackFake(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	t.Setenv("GYST_BROWSERCHECK_ANTHROPIC_URL", srv.URL+"/")
	database, l, _ := newFixture(t)
	m := &Meter{Ledger: l, Routes: BrowsercheckRoutes()} // as app.go builds it
	for _, q := range []string{"", "?beta=true"} {
		req, _ := http.NewRequestWithContext(WithLabel(context.Background(), Label{Agent: "camera", Task: "meal_photo"}),
			http.MethodPost, srv.URL+"/v1/messages"+q, bytes.NewReader(smallBody("claude-sonnet-5-5", 100)))
		if _, err := m.RoundTrip(req); !errors.Is(err, ErrNotRecognised) {
			t.Fatalf("%q: err = %v, want ErrNotRecognised", q, err)
		}
	}
	if hits.Load() != 0 || countRows(t, database, "ai_spend_ledger") != 0 {
		t.Fatalf("fake got %d requests, ledger %d rows; want 0 and 0", hits.Load(), countRows(t, database, "ai_spend_ledger"))
	}
}

// The tagged files must be invisible to a build with no tags, so the plain
// binary holds no loopback route and no fake provider.
func TestTaggedFilesExcludedFromPlainBuild(t *testing.T) {
	ctx := build.Default
	ctx.BuildTags = nil
	pkg, err := ctx.ImportDir(".", 0)
	if err != nil {
		t.Fatal(err)
	}
	has := func(list []string, name string) bool {
		for _, f := range list {
			if f == name {
				return true
			}
		}
		return false
	}
	if !has(pkg.IgnoredGoFiles, "browsercheck_routes.go") || has(pkg.GoFiles, "browsercheck_routes.go") {
		t.Errorf("browsercheck_routes.go must be ignored without the tag: ignored=%v go=%v", pkg.IgnoredGoFiles, pkg.GoFiles)
	}
	if !has(pkg.GoFiles, "browsercheck_routes_off.go") {
		t.Errorf("browsercheck_routes_off.go must be in the plain build: %v", pkg.GoFiles)
	}
	_, err = ctx.ImportDir(filepath.Join("..", "..", "cmd", "fakeanthropic"), 0)
	var noGo *build.NoGoError
	if !errors.As(err, &noGo) {
		t.Errorf("cmd/fakeanthropic must have no Go files without the tag, got %v", err)
	}
}

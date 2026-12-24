package app

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"testing"

	"lifeops-tracker/internal/config"
)

func TestHealthcheckTargetUsesTheServerPortRule(t *testing.T) {
	for _, in := range []string{"", "  ", "9090", " 9090 ", "0009", "+80", "1", "65535", "0", "65536", "-1", "80x", "http", "1e3"} {
		getenv := func(k string) string {
			if k != "PORT" {
				t.Errorf("healthcheck read %s", k)
			}
			return in
		}
		port, perr := config.ListenPort(getenv)
		target, err := healthcheckTarget(getenv)
		if (perr != nil) != (err != nil) {
			t.Errorf("PORT=%q: server rule error %v, healthcheck error %v", in, perr, err)
			continue
		}
		if err == nil && target != "http://127.0.0.1:"+strconv.Itoa(port)+"/healthz" {
			t.Errorf("PORT=%q: target %q", in, target)
		}
		// Load parses the same value the same way.
		_, lerr := config.Load(nil, func(k string) string {
			if k == "PORT" {
				return in
			}
			return ""
		}, func(string) ([]byte, error) { return nil, os.ErrNotExist })
		if (lerr != nil) != (err != nil) {
			t.Errorf("PORT=%q: Load error %v, healthcheck error %v", in, lerr, err)
		}
	}
}

func TestRunHealthcheckDefaultsToPortAndHonoursExplicitURL(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.URL.Path != "/healthz" {
			t.Errorf("path = %q", r.URL.Path)
		}
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	only := func(v string) func(string) string {
		return func(k string) string {
			if k != "PORT" {
				t.Errorf("healthcheck read %s", k)
				return ""
			}
			return v
		}
	}
	if err := runHealthcheck(nil, only(" "+u.Port()+" ")); err != nil || hits != 1 {
		t.Fatalf("default on a nonstandard port: err=%v hits=%d", err, hits)
	}
	// An explicit URL wins and PORT is not even read.
	if err := runHealthcheck([]string{"-url", srv.URL + "/healthz"}, func(string) string {
		t.Error("PORT read although -url was given")
		return "bad"
	}); err != nil || hits != 2 {
		t.Fatalf("explicit url: err=%v hits=%d", err, hits)
	}
	// An invalid PORT makes no request at all.
	if err := runHealthcheck(nil, only("70000")); err == nil || hits != 2 {
		t.Fatalf("invalid port: err=%v hits=%d", err, hits)
	}
}

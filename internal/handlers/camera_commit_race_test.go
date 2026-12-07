package handlers

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
	"modernc.org/sqlite"
)

// GYST-207, handler level. The camera save's request context ends during the
// save's COMMIT: the COMMIT really lands, and the driver call reports the
// request's error. The answer must be the saved meal, not "Nothing was saved".
// On master the handler gets the commit error and answers that nothing was
// saved. Fictional data only.

type raceCommitHook struct {
	cancel func()
	armed  bool
}

type raceCommitConnector struct {
	dsn  string
	hook *raceCommitHook
}

func (c raceCommitConnector) Driver() driver.Driver { return &sqlite.Driver{} }

func (c raceCommitConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.Driver().Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return raceCommitConn{Conn: conn, hook: c.hook}, nil
}

type raceCommitConn struct {
	driver.Conn
	hook *raceCommitHook
}

func (c raceCommitConn) ExecContext(ctx context.Context, q string, a []driver.NamedValue) (driver.Result, error) {
	res, err := c.Conn.(driver.ExecerContext).ExecContext(ctx, q, a)
	if q == "COMMIT" && err == nil && c.hook.armed {
		c.hook.armed = false
		c.hook.cancel()
		return res, ctx.Err()
	}
	return res, err
}

func TestCameraSaveCancelledDuringCommitSaysSaved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "camera.db")
	setup, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(setup, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	setup.Close()

	hook := &raceCommitHook{}
	database := sql.OpenDB(raceCommitConnector{dsn: path, hook: hook})
	t.Cleanup(func() { database.Close() })
	database.SetMaxOpenConns(1)
	h := New(services.New(repository.New(database)), "../../web/templates")

	nonce := h.camera.issue("", []*float64{gramsPtr(150)}, h.Service.Now())
	body := `{"nonce":"` + nonce + `","slot":"dinner","items":[{"idx":0,"name":"Test rice","grams":150}]}`

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hook.cancel = cancel
	hook.armed = true
	r := httptest.NewRequest(http.MethodPost, confirmPath, strings.NewReader(body)).WithContext(ctx)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if strings.Contains(w.Body.String(), "Nothing was saved") {
		t.Fatalf("the meal was saved, but the answer says nothing was: %d %s", w.Code, w.Body.String())
	}
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if n := diaryCount(t, h); n != 1 {
		t.Fatalf("diary items after the save: %d, want 1", n)
	}
}

package services

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"lifeops-tracker/internal/providers/hevy"
	"lifeops-tracker/internal/sealbox"
)

// GYST-201 K2: Hevy on the scoped client and the gate. Fictional token and
// no network: the transport under the scoped client is a recorder.

type hevyRecorder struct {
	mu    sync.Mutex
	urls  []string
	keys  []string
	block chan struct{}
}

func (h *hevyRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	h.mu.Lock()
	h.urls = append(h.urls, req.Method+" "+req.URL.String())
	h.keys = append(h.keys, req.Header.Get("api-key"))
	h.mu.Unlock()
	if h.block != nil {
		select {
		case <-h.block:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}
	field := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
	body := `{"page":1,"page_count":1,"` + field + `":[]}`
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: req}, nil
}

func (h *hevyRecorder) count() int { h.mu.Lock(); defer h.mu.Unlock(); return len(h.urls) }

func hevyEnv(t *testing.T, rec http.RoundTripper) (*credEnv, *Service, *Integrations) {
	t.Helper()
	e, m := newGateEnv(t, GatedIntegrations...)
	hc, err := NewScopedClient(m, HevyProfile(), func(context.Context) (sealbox.Secret, error) {
		return sealbox.NewSecret([]byte(fakeEnvToken)), nil
	}, rec)
	if err != nil {
		t.Fatal(err)
	}
	hc.Timeout = 20 * time.Second
	svc := testService(t)
	svc.Gate = m
	svc.Training = &TrainingSync{Provider: hevy.NewScoped(hc)}
	return e, svc, m
}

func TestHevyThroughTheScopedClientSendsTodaysRequestsOnly(t *testing.T) {
	t.Parallel()
	rec := &hevyRecorder{}
	_, svc, _ := hevyEnv(t, rec)
	if err := svc.SyncTraining(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"GET https://api.hevyapp.com/v1/exercise_templates?page=1&pageSize=100",
		"GET https://api.hevyapp.com/v1/routines?page=1&pageSize=10",
		"GET https://api.hevyapp.com/v1/workouts?page=1&pageSize=10",
	}
	if len(rec.urls) != 3 {
		t.Fatalf("requests: %v", rec.urls)
	}
	for i := range want {
		if rec.urls[i] != want[i] || rec.keys[i] != fakeEnvToken {
			t.Errorf("request %d: %q key ok=%v", i, rec.urls[i], rec.keys[i] == fakeEnvToken)
		}
	}
}

func TestHevyRevokedSyncsNothing(t *testing.T) {
	t.Parallel()
	rec := &hevyRecorder{}
	_, svc, m := hevyEnv(t, rec)
	if _, err := m.Revoke(context.Background(), IntegrationHevy); err != nil {
		t.Fatal(err)
	}
	err := svc.SyncTraining(context.Background())
	if err == nil || !strings.Contains(err.Error(), "switched off") {
		t.Fatalf("sync after revoke: %v", err)
	}
	if rec.count() != 0 {
		t.Fatalf("%d requests reached Hevy after the revoke", rec.count())
	}
	if c, _ := svc.Repo.TrainingCache("hevy"); !c.SyncedAt.IsZero() {
		t.Fatal("a Training row was saved after the revoke")
	}
}

// A sync in flight when the revoke lands ends, saves nothing and leaves no
// "could not be reached" failure row on the Training page.
func TestHevyRevokeMidSyncSavesNothingAndNoFailureRow(t *testing.T) {
	rec := &hevyRecorder{block: make(chan struct{})}
	_, svc, m := hevyEnv(t, rec)
	done := make(chan error, 1)
	go func() { done <- svc.SyncTraining(context.Background()) }()
	for rec.count() < 1 {
		time.Sleep(time.Millisecond)
	}
	start := time.Now()
	if _, err := m.Revoke(context.Background(), IntegrationHevy); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "switched off") {
			t.Fatalf("mid-sync revoke: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sync still running 5 s after the revoke")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("took %v", time.Since(start))
	}
	c, _ := svc.Repo.TrainingCache("hevy")
	if !c.SyncedAt.IsZero() || c.Error != "" {
		t.Fatalf("Training row changed after the revoke: %+v", c)
	}
}

func TestHevyOnAScopedClientRefusesAForeignPath(t *testing.T) {
	t.Parallel()
	rec := &hevyRecorder{}
	_, _, m := hevyEnv(t, rec)
	hc, _ := NewScopedClient(m, HevyProfile(), func(context.Context) (sealbox.Secret, error) {
		return sealbox.NewSecret([]byte(fakeEnvToken)), nil
	}, rec)
	for _, u := range []string{"https://api.hevyapp.com/v1/user", "https://api.hevyapp.com/v1/workouts/abc", "https://evil.example.test/v1/workouts"} {
		resp, err := hc.Get(u)
		if err == nil {
			resp.Body.Close()
			t.Errorf("allowed: %s", u)
		}
	}
	if rec.count() != 0 {
		t.Fatal("a foreign request reached the network")
	}
}

// Links of a revoked provider are refused before any request, for each
// provider the link sync supports.
func TestRevokedLinkProviderMakesNoRequestAndSavesNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range syncCases {
		t.Run(tc.name, func(t *testing.T) {
			rig := syncService(t, tc)
			_, m := newGateEnv(t, GatedIntegrations...)
			rig.service.Gate = m
			if _, err := m.Revoke(context.Background(), tc.provider); err != nil {
				t.Fatal(err)
			}
			err := rig.service.SyncExternalLink(context.Background(), rig.link.ID)
			if err == nil || !strings.Contains(err.Error(), "switched off") {
				t.Fatalf("sync of a revoked provider: %v", err)
			}
			if rig.originHits != 0 || rig.targetHits != 0 {
				t.Fatalf("requests after the revoke: %d %d", rig.originHits, rig.targetHits)
			}
		})
	}
}

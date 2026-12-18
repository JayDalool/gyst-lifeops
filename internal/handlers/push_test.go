package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"lifeops-tracker/internal/models"
)

func TestPushSubscriptionLifecycle(t *testing.T) {
	h := testHandler(t)
	body := `{"endpoint":"https://push.example/subscription","keys":{"p256dh":"public-key","auth":"auth-key"}}`
	request := httptest.NewRequest(http.MethodPost, "/api/push/subscribe", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("subscribe = %d: %s", recorder.Code, recorder.Body.String())
	}
	subscriptions, err := h.Service.Repo.PushSubscriptions()
	if err != nil {
		t.Fatal(err)
	}
	if len(subscriptions) != 1 || subscriptions[0].Endpoint != "https://push.example/subscription" {
		t.Fatalf("subscriptions = %+v", subscriptions)
	}
	request = httptest.NewRequest(http.MethodDelete, "/api/push/subscribe", strings.NewReader(body))
	recorder = httptest.NewRecorder()
	h.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("unsubscribe = %d", recorder.Code)
	}
}

func TestPushRejectsInsecureEndpoint(t *testing.T) {
	h := testHandler(t)
	request := httptest.NewRequest(http.MethodPost, "/api/push/subscribe", strings.NewReader(`{"endpoint":"http://push.example","keys":{"p256dh":"x","auth":"y"}}`))
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("insecure endpoint = %d", recorder.Code)
	}
}

// GYST-185: Off for one device is the existing DELETE by endpoint. The older
// lifecycle test only checked the 204, so these pin that exactly one row goes
// and that another device's row is never touched.
func TestPushDeleteRemovesOnlyThatDevice(t *testing.T) {
	h := testHandler(t)
	a := "https://push.example/device-a"
	b := "https://push.example/device-b"
	for _, endpoint := range []string{a, b} {
		if err := h.Service.Repo.UpsertPushSubscription(models.PushSubscription{Endpoint: endpoint, P256DH: "public-key", Auth: "auth-key"}); err != nil {
			t.Fatal(err)
		}
	}
	remaining := func() []string {
		t.Helper()
		rows, err := h.Service.Repo.PushSubscriptions()
		if err != nil {
			t.Fatal(err)
		}
		var endpoints []string
		for _, row := range rows {
			endpoints = append(endpoints, row.Endpoint)
		}
		return endpoints
	}
	del := func(endpoint string) int {
		request := httptest.NewRequest(http.MethodDelete, "/api/push/subscribe", strings.NewReader(`{"endpoint":"`+endpoint+`"}`))
		recorder := httptest.NewRecorder()
		h.ServeHTTP(recorder, request)
		return recorder.Code
	}

	if code := del(a); code != http.StatusNoContent {
		t.Fatalf("delete a = %d", code)
	}
	if got := remaining(); len(got) != 1 || got[0] != b {
		t.Fatalf("after deleting a, rows = %v, want only b", got)
	}
	if code := del("https://push.example/none"); code != http.StatusNoContent {
		t.Fatalf("delete unknown = %d", code)
	}
	if got := remaining(); len(got) != 1 || got[0] != b {
		t.Fatalf("unknown endpoint changed rows: %v", got)
	}
	if code := del("http://push.example/device-b"); code != http.StatusBadRequest {
		t.Fatalf("delete insecure = %d, want 400", code)
	}
	if got := remaining(); len(got) != 1 || got[0] != b {
		t.Fatalf("insecure delete changed rows: %v", got)
	}
}

package services

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"

	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services/jobpermit"
)

// The web push adapter of the job engine (GYST-200 J4). It is built and tested
// on fakes and is NOT wired into the running app: no live critical kind is
// registered until Jay sets the daily limit (R1 option A). services/push.go
// keeps sending prayer pushes as it does today (R2 option A: c2, c4 and c5 do
// not cover that path).
//
// Rules from the accepted plan: no redirect, 10 s timeout, no idempotency
// header (the push contract names none), 2xx is sent, 404 and 410 are
// "rejected" (the subscription is gone), every other status, a timeout, a
// reset or a cancel is unknown. Only a failure to get a connection at all,
// seen by the HTTP trace, is "not connected".

// PushKind is the one kind this adapter serves: one job and one effect per
// message and device (N12), so seven dead devices cannot hold one job past 60 s.
const PushKind = "push.prayer"

// pushClient never follows a redirect: the 3xx comes back as the answer, so
// the redirect target is not contacted and the capability URL is not sent to
// another host (GYST-216 c3). There is no overall Timeout: each attempt's
// context carries its own deadline.
var pushClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// PushAdapterName is the adapter name the SQL allows "rejected" for.
const PushAdapterName = "web_push"

// PushTimeout is the whole request limit.
const PushTimeout = 10 * time.Second

// pushStore is the part of Repository the adapter reads and prunes.
type pushStore interface {
	PushSubscriptions() ([]models.PushSubscription, error)
	DeletePushSubscription(endpoint string) error
}

// PushAdapter sends one prayer push per effect.
type PushAdapter struct {
	Store   pushStore
	Config  PushConfig
	Timeout time.Duration // PushTimeout when zero; tests shorten it
	client  *http.Client
}

// PushEffectKey is the effect key: subscription id, schedule date and prayer.
// It carries no endpoint, key or text.
func PushEffectKey(subscriptionID int64, date, prayer string) string {
	// The SQL allows lower-case keys only; the prayer's capital comes back in parse.
	return fmt.Sprintf("push:%d:%s:%s", subscriptionID, date, strings.ToLower(prayer))
}

func parsePushEffectKey(k string) (id int64, date, prayer string, ok bool) {
	parts := strings.Split(k, ":")
	if len(parts) != 4 || parts[0] != "push" {
		return 0, "", "", false
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || id <= 0 || parts[2] == "" || parts[3] == "" {
		return 0, "", "", false
	}
	prayer = strings.ToUpper(parts[3][:1]) + parts[3][1:]
	return id, parts[2], prayer, true
}

func (a *PushAdapter) Name() string { return PushAdapterName }

// CanQuery is false: web push has no way to ask whether a message arrived, so
// an unknown push is only listed and never makes a recheck job.
func (a *PushAdapter) CanQuery() bool { return false }

func (a *PushAdapter) httpClient() *http.Client {
	if a.client != nil {
		return a.client
	}
	t := a.Timeout
	if t <= 0 {
		t = PushTimeout
	}
	a.client = &http.Client{Timeout: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return a.client
}

func (a *PushAdapter) Query(context.Context, repository.Effect) (QueryAnswer, error) {
	return 0, ErrNoQuery
}

// Send follows the Permit rule: Use is the last call before the request.
func (a *PushAdapter) Send(ctx context.Context, p *jobpermit.Permit, e repository.Effect) SendResult {
	id, date, prayer, ok := parsePushEffectKey(e.Key)
	if !ok {
		// Nothing was sent and nothing ever will be for this key. "refused" is for
		// AI only (the SQL says so), so a bad key is "rejected", like a gone device.
		return Rejected()
	}
	subs, err := a.Store.PushSubscriptions()
	if err != nil {
		// Nothing left the machine and the read may work next time: "not
		// connected", so the engine plans one more attempt with the same client key.
		return NotConnected()
	}
	var sub *models.PushSubscription
	for i := range subs {
		if subs[i].ID == id {
			sub = &subs[i]
		}
	}
	if sub == nil {
		return Rejected() // the device is gone: nothing to send to
	}
	payload := prayerPayload(date, prayer) // the same bytes as today's push
	var gotConnCall, gotConn atomic.Bool
	trace := &httptrace.ClientTrace{
		GetConn: func(string) { gotConnCall.Store(true) },
		GotConn: func(httptrace.GotConnInfo) { gotConn.Store(true) },
	}
	if err := p.Use(); err != nil {
		return UnknownResult("late")
	}
	resp, err := webpush.SendNotificationWithContext(httptrace.WithClientTrace(ctx, trace), payload,
		&webpush.Subscription{Endpoint: sub.Endpoint, Keys: webpush.Keys{P256dh: sub.P256DH, Auth: sub.Auth}},
		&webpush.Options{HTTPClient: a.httpClient(), Subscriber: vapidSubscriber(a.Config.Subscriber), VAPIDPublicKey: a.Config.PublicKey, VAPIDPrivateKey: a.Config.PrivateKey, TTL: 120})
	if err != nil {
		// The GetConn rule: only "a connection was asked for and none ever came"
		// is safe to call not connected. No hook at all, a connection, a cancel
		// or a timeout is unknown. The error text can hold the endpoint URL, so
		// it is never kept.
		if gotConnCall.Load() && !gotConn.Load() && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			return NotConnected()
		}
		return UnknownResult("send")
	}
	resp.Body.Close()
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return SentOK()
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		_ = a.Store.DeletePushSubscription(sub.Endpoint) // as today's push does
		return Rejected()
	default:
		return UnknownResult("status") // 3xx (no redirect followed), 4xx and 5xx
	}
}

// RegisterPushKind registers the critical-lane push kind. The app does not
// call it yet (R1 option A).
func RegisterPushKind(e *JobEngine, a *PushAdapter) error {
	e.RegisterAdapter(a)
	return e.Register(JobKind{Name: PushKind, Lane: repository.LaneCritical, Class: repository.ClassEffect, MaxRun: 30 * time.Second, Adapter: PushAdapterName})
}

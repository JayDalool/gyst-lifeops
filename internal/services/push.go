package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"

	"lifeops-tracker/internal/config"
	"lifeops-tracker/internal/models"
)

// PushConfig is the VAPID trio, injected at construction (s.Push).
type PushConfig = config.Push

func (s *Service) PushPublicKey() string { return s.Push.PublicKey }

func (s *Service) RunPushScheduler(ctx context.Context) {
	config := s.Push
	if !config.Configured() {
		return
	}
	s.sendDuePrayerPushes(ctx, config, s.Now())
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			s.sendDuePrayerPushes(ctx, config, now)
		}
	}
}

// duePrayer names a prayer whose push window is open, under the date of the
// schedule it belongs to: that date is the claim key and the tag, so a summer
// Isha after midnight stays claimed under the evening it belongs to.
type duePrayer struct{ Date, Name string }

// duePrayers is the pure window test over yesterday's and today's schedules
// (GYST-210): a time is due from its moment for two minutes. An earlier
// schedule is only ever due for its Isha when that crossed midnight (the plan's
// pin): any other prayer, even an adjusted Maghrib past midnight, keeps the
// delivery it had before, and a 23:59 Isha keeps its two-minute window (the
// year golden pins this).
func duePrayers(now time.Time, schedules ...models.PrayerSchedule) []duePrayer {
	var due []duePrayer
	for _, schedule := range schedules {
		for _, prayer := range schedule.Times {
			if now.Before(prayer.At) || now.Sub(prayer.At) >= 2*time.Minute {
				continue
			}
			if schedule.Date != now.In(prayer.At.Location()).Format("2006-01-02") && !(prayer.NextDay && prayer.Name == "Isha") {
				continue
			}
			due = append(due, duePrayer{Date: schedule.Date, Name: prayer.Name})
		}
	}
	return due
}

func (s *Service) sendDuePrayerPushes(ctx context.Context, config PushConfig, now time.Time) {
	scheduleFor := s.pushScheduleFor
	if scheduleFor == nil {
		scheduleFor = s.PrayerTimes
	}
	var schedules []models.PrayerSchedule
	// Yesterday first so a failure of either schedule leaves the other's
	// pushes going; the log line carries no date, time or endpoint.
	y, m, d := yesterdayOf(now, s.Location())
	if schedule, err := scheduleFor(time.Date(y, m, d, 12, 0, 0, 0, s.Location())); err != nil {
		slog.Warn("prayer push schedule unavailable", "event", "push.schedule_failed", "which", "previous day")
	} else {
		schedules = append(schedules, schedule)
	}
	if schedule, err := scheduleFor(now); err != nil {
		slog.Warn("prayer push schedule unavailable", "event", "push.schedule_failed", "which", "today")
	} else {
		schedules = append(schedules, schedule)
	}
	for _, prayer := range duePrayers(now, schedules...) {
		s.sendPrayerPush(ctx, config, prayer.Date, prayer.Name)
	}
}

// prayerPayload is the fixed text of a prayer push. It is its own function so
// GYST-199's c4 test can pin the exact bytes: whatever the AI spend ledger
// holds, the alert says this and nothing else.
func prayerPayload(date, prayer string) []byte {
	payload, _ := json.Marshal(map[string]string{"title": prayer + " prayer", "body": "It is time for " + prayer + ".", "url": "/today", "tag": "prayer-" + date + "-" + strings.ToLower(prayer)})
	return payload
}

// vapidSubscriber trims one leading "mailto:" because webpush-go always
// prepends its own to the VAPID "sub" claim; the README, .env.example and
// cmd/vapid tell the operator to include it, so the token read
// "mailto:mailto:..." and the push service answered 403 (GYST-311).
func vapidSubscriber(subscriber string) string {
	return strings.TrimPrefix(subscriber, "mailto:")
}

// pushRetryable says whether a non-success push could be a passing fault.
// 400, 401, 403 and 413 mean this request or our VAPID identity is wrong;
// sending it again only repeats the refusal (GYST-311), so the claim is kept
// and nothing is repeated. Of the rest, GYST-216 repeats only 429 and 5xx, once.
func pushRetryable(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestEntityTooLarge:
		return false
	}
	return true
}

// Limits of one prayer send (GYST-216). Each attempt has its own deadline so a
// device that never answers cannot hold the others; the repeat fits inside
// the two-minute window (30 s tick, 10 s + 5 s + 10 s per device).
const (
	pushAttemptTimeout  = 10 * time.Second
	pushRepeatDelay     = 5 * time.Second
	pushRepeatMaxWait   = 30 * time.Second
	pushConcurrentSends = 8
	// pushRepeatSuffix names the second claim row. The repeat is tracked as a
	// row of its own in push_deliveries instead of a new column because the
	// plan's additive attempt state needs a migration, which this ticket may
	// not add; the unique key makes the bound hold across ticks and restarts.
	pushRepeatSuffix = "#repeat"
)

// pushAttemptResult is what one POST means. category is the only text logged
// (never the error, which can carry the endpoint URL).
type pushAttemptResult struct {
	category   string // sent, gone, refused, redirect, status, timeout, network, shutdown
	status     int
	retryAfter time.Duration
}

// repeatable is true for outcomes where it is unknown whether the alert
// arrived: a dropped connection, a timeout, a 429 or a 5xx. Jay chose one
// repeat for those (GYST-216); a refusal, a redirect or a gone device is final.
func (r pushAttemptResult) repeatable() bool {
	switch r.category {
	case "timeout", "network":
		return true
	case "status":
		return r.status == http.StatusTooManyRequests || r.status >= 500
	}
	return false
}

func (s *Service) pushAttempt(ctx context.Context, config PushConfig, subscription models.PushSubscription, payload []byte) pushAttemptResult {
	timeout := s.pushAttemptTimeout
	if timeout <= 0 {
		timeout = pushAttemptTimeout
	}
	attemptCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// webpush-go pads the message buffer it is given in place, so devices sent
	// at the same time must not share one slice (the race detector found it).
	message := append([]byte(nil), payload...)
	response, err := webpush.SendNotificationWithContext(attemptCtx, message, &webpush.Subscription{Endpoint: subscription.Endpoint, Keys: webpush.Keys{P256dh: subscription.P256DH, Auth: subscription.Auth}}, &webpush.Options{HTTPClient: pushClient, Subscriber: vapidSubscriber(config.Subscriber), VAPIDPublicKey: config.PublicKey, VAPIDPrivateKey: config.PrivateKey, TTL: 120})
	if err != nil {
		// The error text can carry the subscription endpoint URL, which is a
		// capability URL: only a category leaves this function.
		switch {
		case ctx.Err() != nil:
			return pushAttemptResult{category: "shutdown"}
		case errors.Is(err, context.DeadlineExceeded):
			return pushAttemptResult{category: "timeout"}
		}
		return pushAttemptResult{category: "network"}
	}
	defer response.Body.Close()
	status := response.StatusCode
	switch {
	case status >= 200 && status < 300:
		return pushAttemptResult{category: "sent", status: status}
	case status == http.StatusGone || status == http.StatusNotFound:
		return pushAttemptResult{category: "gone", status: status}
	case status >= 300 && status < 400:
		return pushAttemptResult{category: "redirect", status: status}
	case !pushRetryable(status):
		return pushAttemptResult{category: "refused", status: status}
	}
	result := pushAttemptResult{category: "status", status: status}
	if seconds, err := strconv.Atoi(strings.TrimSpace(response.Header.Get("Retry-After"))); err == nil && seconds >= 0 {
		result.retryAfter = time.Duration(seconds) * time.Second
	}
	return result
}

func logPushFailure(subscriptionID int64, result pushAttemptResult) {
	attrs := []any{"event", "provider.failed", "provider", "webpush", "subscription_id", subscriptionID, "category", result.category}
	if result.status != 0 {
		attrs = append(attrs, "status", result.status)
	}
	slog.Warn("provider failure", attrs...)
}

// sendPrayerPush sends to every device at once (at most pushConcurrentSends in
// flight) and returns when all have finished or stopped, so shutdown joins them.
func (s *Service) sendPrayerPush(ctx context.Context, config PushConfig, date, prayer string) {
	subscriptions, err := s.Repo.PushSubscriptions()
	if err != nil {
		return
	}
	payload := prayerPayload(date, prayer)
	var wg sync.WaitGroup
	slots := make(chan struct{}, pushConcurrentSends)
	for _, subscription := range subscriptions {
		if ctx.Err() != nil {
			break
		}
		claimed, err := s.Repo.ClaimPushDelivery(subscription.ID, date, prayer)
		if err != nil || !claimed {
			continue
		}
		slots <- struct{}{}
		wg.Add(1)
		go func(subscription models.PushSubscription) {
			defer wg.Done()
			defer func() { <-slots }()
			// A panic in one device's send must not end the process or leave
			// wg.Wait hanging; log the type only (the value can hold an endpoint).
			defer func() {
				if v := recover(); v != nil {
					slog.Error("push send panicked", "event", "push.panic", "type", fmt.Sprintf("%T", v))
				}
			}()
			s.sendPrayerPushTo(ctx, config, subscription, payload, date, prayer)
		}(subscription)
	}
	wg.Wait()
}

// sendPrayerPushTo makes the first attempt (its claim row is already taken and
// is never released: an interrupted attempt counts as made) and, when it is
// unknown whether the alert arrived, at most one repeat with the same payload
// tag. The repeat needs its own claim row, so a later tick or a restart cannot
// make a third attempt.
func (s *Service) sendPrayerPushTo(ctx context.Context, config PushConfig, subscription models.PushSubscription, payload []byte, date, prayer string) {
	result := s.pushAttempt(ctx, config, subscription, payload)
	for attempt := 1; ; attempt++ {
		if result.category == "gone" {
			_ = s.Repo.DeletePushSubscription(subscription.Endpoint)
		}
		if result.category == "sent" {
			return
		}
		logPushFailure(subscription.ID, result)
		if attempt == 2 || !result.repeatable() || result.retryAfter > pushRepeatMaxWait {
			return
		}
		wait := s.pushRepeatAfter
		if wait <= 0 {
			wait = pushRepeatDelay
		}
		if result.retryAfter > wait {
			wait = result.retryAfter
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		claimed, err := s.Repo.ClaimPushDelivery(subscription.ID, date, prayer+pushRepeatSuffix)
		if err != nil || !claimed {
			return
		}
		result = s.pushAttempt(ctx, config, subscription, payload)
	}
}

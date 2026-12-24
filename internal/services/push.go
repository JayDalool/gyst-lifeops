package services

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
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

// pushRetryable says whether a refused push may be sent again on the next
// 30 s tick. 400, 401, 403 and 413 mean this request or our VAPID identity is
// wrong; sending it again only repeats the refusal four times per prayer
// (GYST-311). The claim is kept for those; 429, 5xx and others still retry.
func pushRetryable(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestEntityTooLarge:
		return false
	}
	return true
}

func (s *Service) sendPrayerPush(ctx context.Context, config PushConfig, date, prayer string) {
	subscriptions, err := s.Repo.PushSubscriptions()
	if err != nil {
		return
	}
	payload := prayerPayload(date, prayer)
	for _, subscription := range subscriptions {
		claimed, err := s.Repo.ClaimPushDelivery(subscription.ID, date, prayer)
		if err != nil || !claimed {
			continue
		}
		response, err := webpush.SendNotificationWithContext(ctx, payload, &webpush.Subscription{Endpoint: subscription.Endpoint, Keys: webpush.Keys{P256dh: subscription.P256DH, Auth: subscription.Auth}}, &webpush.Options{Subscriber: vapidSubscriber(config.Subscriber), VAPIDPublicKey: config.PublicKey, VAPIDPrivateKey: config.PrivateKey, TTL: 120})
		if err != nil {
			// The error text can carry the subscription endpoint URL, which is
			// a capability URL: log the subscription id only.
			slog.Warn("provider failure", "event", "provider.failed", "provider", "webpush", "subscription_id", subscription.ID, "reason", "send failed")
			_ = s.Repo.ReleasePushDelivery(subscription.ID, date, prayer)
			continue
		}
		response.Body.Close()
		if response.StatusCode == http.StatusGone || response.StatusCode == http.StatusNotFound {
			_ = s.Repo.DeletePushSubscription(subscription.Endpoint)
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			slog.Warn("provider failure", "event", "provider.failed", "provider", "webpush", "subscription_id", subscription.ID, "status", response.StatusCode)
			if pushRetryable(response.StatusCode) {
				_ = s.Repo.ReleasePushDelivery(subscription.ID, date, prayer)
			}
		}
	}
}

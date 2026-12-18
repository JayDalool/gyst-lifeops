package repository

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"lifeops-tracker/internal/models"
)

// GATE 207-2 runs the three ordinary repository paths beside ten recurring
// immediate writers with 50 ms pauses. The no-gap witness is time bounded
// because repeated five-second busy failures can otherwise take hours.
func TestGate2072OrdinaryWriters(t *testing.T) {
	if os.Getenv("GYST_GATE") != "1" {
		t.Skip("opt-in: set GYST_GATE=1")
	}
	runs := 10
	if v := os.Getenv("GYST_GATE_RUNS"); v != "" {
		var err error
		runs, err = strconv.Atoi(v)
		if err != nil || runs < 1 || runs > 10 {
			t.Fatal("GYST_GATE_RUNS must be from 1 to 10")
		}
	}
	const writes = 1000
	for _, hold := range []time.Duration{time.Millisecond, 20 * time.Millisecond} {
		t.Run(hold.String(), func(t *testing.T) {
			var base, candidate writeResults
			for i := 1; i <= runs; i++ {
				for _, arm := range []struct {
					mode  string
					total *writeResults
				}{{"base", &base}, {"candidate", &candidate}} {
					label := fmt.Sprintf("%s run=%d", arm.mode, i)
					paths, competing := runOrdinaryGate(t, arm.mode, hold, writes, 2*time.Minute)
					logWriteResults(t, label, "competing immediate", competing)
					for _, name := range []string{"push claim", "session", "health sync"} {
						r := paths[name]
						logWriteResults(t, label, name, r)
						if r.attempts != writes || r.otherErrors != 0 {
							t.Errorf("%s %s: expected %d attempts and no unexpected errors", label, name, writes)
						}
						arm.total.attempts += r.attempts
						arm.total.lockErrors += r.lockErrors
						arm.total.waits = append(arm.total.waits, r.waits...)
					}
					if competing.commits == 0 || competing.otherErrors != 0 {
						t.Errorf("%s: competing immediate workload did not run cleanly", label)
					}
				}
			}
			shareOverOneSecond := func(r writeResults) float64 {
				var count int
				for _, wait := range r.waits {
					if wait > time.Second {
						count++
					}
				}
				return float64(count) / float64(r.attempts)
			}
			baseSlow, candidateSlow := shareOverOneSecond(base), shareOverOneSecond(candidate)
			baseP99, candidateP99 := percentile(base.waits, .99), percentile(candidate.waits, .99)
			t.Logf("pooled %s runs=%d: base lock errors %d/%d, p99 %v, >1s %.3f%%; candidate %d/%d, p99 %v, >1s %.3f%%",
				hold, runs, base.lockErrors, base.attempts, baseP99, baseSlow*100, candidate.lockErrors, candidate.attempts, candidateP99, candidateSlow*100)
			if candidate.lockErrors > base.lockErrors || candidateSlow > baseSlow+.001 || candidateP99 > baseP99+100*time.Millisecond {
				t.Error("candidate exceeded GATE 207-2 failure or latency limits")
			}
		})
	}
	t.Run("gap-disabled witness", func(t *testing.T) {
		paths, competing := runOrdinaryGate(t, "control", 20*time.Millisecond, writes, 30*time.Second)
		logWriteResults(t, "control", "competing immediate", competing)
		var lockErrors int
		for _, name := range []string{"push claim", "session", "health sync"} {
			res := paths[name]
			logWriteResults(t, "control", name, res)
			lockErrors += res.lockErrors
			if res.otherErrors != 0 {
				t.Errorf("control %s: unexpected errors", name)
			}
		}
		if lockErrors == 0 {
			t.Error("gap-disabled run did not reproduce ordinary-writer lock failures")
		}
	})
}

func runOrdinaryGate(t *testing.T, mode string, hold time.Duration, writes int, limit time.Duration) (map[string]writeResults, writeResults) {
	t.Helper()
	repo := newTestRepo(t)
	if _, err := repo.db.Exec("CREATE TABLE gate_lock (n INTEGER); INSERT INTO gate_lock VALUES (0)"); err != nil {
		t.Fatal(err)
	}
	if mode == "control" {
		repo.queue.Load().gapAfter = 1000 * time.Hour
	}
	sub := models.PushSubscription{Endpoint: "https://example.invalid/gate", P256DH: "synthetic", Auth: "synthetic"}
	if err := repo.UpsertPushSubscription(sub); err != nil {
		t.Fatal(err)
	}
	subs, err := repo.PushSubscriptions()
	if err != nil || len(subs) != 1 {
		t.Fatalf("read synthetic subscription: %d rows, %v", len(subs), err)
	}
	startDate := time.Date(2000, 1, 1, 12, 0, 0, 0, time.UTC)
	paths := []struct {
		name  string
		write func(int) error
	}{
		{"push claim", func(i int) error {
			claimed, err := repo.ClaimPushDelivery(subs[0].ID, startDate.AddDate(0, 0, i).Format(time.DateOnly), "fajr")
			if err == nil && !claimed {
				return fmt.Errorf("unique claim %d did not write", i)
			}
			return err
		}},
		{"session", func(i int) error {
			return repo.CreateSession(fmt.Sprintf("%064x", i+1), startDate.Add(time.Hour), startDate)
		}},
		{"health sync", func(i int) error {
			date := startDate.AddDate(0, 0, i)
			_, err := repo.ApplyHealthSync(models.DailyHealthSnapshot{
				Date: date.Format(time.DateOnly), LastSyncedAt: date.Format(time.RFC3339),
			}, "synthetic")
			return err
		}},
	}
	record := func(res *writeResults, err error, elapsed time.Duration) {
		res.attempts++
		res.waits = append(res.waits, elapsed)
		switch {
		case err == nil:
			res.commits++
		case isLockErr(err):
			res.lockErrors++
		default:
			res.otherErrors++
			t.Errorf("%s: unexpected write error: %v", mode, err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	const workers = 10
	tallies := make([]writeResults, workers)
	var competitors sync.WaitGroup
	var first sync.Once
	holding := make(chan struct{})
	for i := range workers {
		competitors.Go(func() {
			for ctx.Err() == nil {
				began := time.Now()
				body := func(conn *sql.Conn) error {
					first.Do(func() { close(holding) })
					time.Sleep(hold)
					_, err := conn.ExecContext(context.Background(), "UPDATE gate_lock SET n = n + 1")
					return err
				}
				var err error
				if mode == "base" {
					err = baseImmediateTx(context.Background(), repo.db, body)
				} else {
					err = repo.immediateTx(context.Background(), body)
				}
				record(&tallies[i], err, time.Since(began))
				select {
				case <-ctx.Done():
					return
				case <-time.After(50 * time.Millisecond):
				}
			}
		})
	}
	results := make([]writeResults, len(paths))
	var ordinary sync.WaitGroup
	for i, path := range paths {
		ordinary.Go(func() {
			select {
			case <-holding:
			case <-ctx.Done():
				return
			}
			for n := 0; n < writes && ctx.Err() == nil; n++ {
				began := time.Now()
				record(&results[i], path.write(n), time.Since(began))
			}
		})
	}
	ordinary.Wait()
	cancel()
	competitors.Wait()
	var competing writeResults
	for _, r := range tallies {
		competing.attempts += r.attempts
		competing.commits += r.commits
		competing.lockErrors += r.lockErrors
		competing.otherErrors += r.otherErrors
		competing.waits = append(competing.waits, r.waits...)
	}
	byPath := make(map[string]writeResults, len(paths))
	for i, path := range paths {
		byPath[path.name] = results[i]
	}
	return byPath, competing
}

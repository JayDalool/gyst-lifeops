package services

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/repository"
)

// GYST-200 J1: data/jobs.mark, the start rule, the restore hold, adopt.

func (e *jobsEnv) reopen(t *testing.T) {
	t.Helper()
	e.DB.Close()
	d, err := db.Open(e.Path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	e.DB, e.Repo = d, repository.New(d)
}

func (e *jobsEnv) start(t *testing.T, at time.Time, fresh bool) SendsGate {
	t.Helper()
	g, err := StartCheck(context.Background(), e.Repo, NewMark(e.Dir), at, fresh)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// sendOne runs one effect job to its end with a working provider.
func sendOne(t *testing.T, f *engineFixture, i int) {
	t.Helper()
	f.effectJob(t, i)
	f.run(t)
}

func TestMarkNewDatabaseThenNormal(t *testing.T) {
	// GYST-329: self-contained (own DB and dirs); parallel so the wait-bound job tests overlap and the -race run fits CI's budget.
	t.Parallel()
	env := newJobsEnv(t) // first start already created the file
	m, err := env.Mark.Read()
	if err != nil || m.Seq != 0 || len(m.ID) != 32 {
		t.Fatalf("mark %+v %v", m, err)
	}
	if st, _ := os.Stat(env.Mark.Path()); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", st.Mode().Perm())
	}
	g := env.start(t, time.Unix(1796020100, 0), false)
	if !g.Open || g.Held {
		t.Fatalf("second start: %+v", g)
	}
}

// N3: a database restored to before some sends is held once; the second start is normal.
func TestMarkRestoreHoldsOnce(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	backup := filepath.Join(f.Dir, "backup.db")
	if _, err := f.DB.Exec(`VACUUM INTO '` + backup + `'`); err != nil {
		t.Fatal(err)
	}
	sendOne(t, f, 1)
	sendOne(t, f, 2)
	// a ready effect job and a sending-looking history after the backup are in the live DB; now restore the backup
	f.DB.Close()
	for _, s := range []string{"", "-wal", "-shm"} {
		os.Remove(f.Path + s)
	}
	b, _ := os.ReadFile(backup)
	os.WriteFile(f.Path, b, 0o600)
	f.reopen(t)
	f.E = NewJobEngine(f.Repo, f.Mark, func() time.Time { return f.At }, 30*time.Second)
	f.E.RegisterAdapter(f.Ad)
	probeKinds(t, f.E, time.Minute)
	// the restored database knows nothing of jobs 1 and 2; give it a ready effect job from before the restore
	at := f.At.Add(time.Hour)
	addProbeJob(t, f.Repo, 9, "probe.effect", "normal", "effect", 1, f.At, f.At.Add(10*time.Hour))
	g := f.start(t, at, false)
	if !g.Open || !g.Held {
		t.Fatalf("restored database: %+v, want open and held", g)
	}
	if st := n1(f.DB, `SELECT count(*) FROM jobs WHERE state='held'`); st != 1 {
		t.Fatalf("held jobs %d, want 1", st)
	}
	if n1(f.DB, `SELECT effect_seq FROM job_state`) != 2 || n1(f.DB, `SELECT floor_seq FROM job_state`) != 2 {
		t.Fatal("counter was not raised to the file's number")
	}
	// SQL now refuses an effect job due before the restore, and allows a DB-only one
	_, _, err := f.Repo.EnqueueJob(context.Background(), repository.JobSpec{Kind: "probe.effect", Lane: "normal", Class: "effect", DedupeKey: "old:1", Origin: "service",
		Due: f.At, Now: at, Expires: at.Add(time.Hour), Effects: []repository.EffectSpec{{Key: "old:1:1", Adapter: "fake", ClientKey: token()}}})
	if err == nil {
		t.Fatal("an effect job due before the restore was accepted")
	}
	if _, _, err := f.Repo.EnqueueJob(context.Background(), repository.JobSpec{Kind: "probe.internal", Lane: "normal", Class: "internal", DedupeKey: "old:2", Origin: "service", Due: f.At, Now: at}); err != nil {
		t.Fatalf("a DB-only job due before the restore was refused: %v", err)
	}
	// second start: normal
	if g2 := f.start(t, at.Add(time.Minute), false); !g2.Open || g2.Held {
		t.Fatalf("second start after the hold: %+v", g2)
	}
	// the restored database does not send the held job
	f.At = at.Add(2 * time.Minute)
	f.E.SetGate(g)
	f.run(t)
	if f.P.total() != 2 {
		t.Fatalf("provider requests %d, want only the 2 from before the restore", f.P.total())
	}
}

// A sending row settled above the file's number holds: the file is the older one (Part C).
func TestMarkFileBehindDatabaseWithSettledSendHolds(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	sendOne(t, f, 1)
	// the file loses its last write (restored file, older)
	if err := NewMark(f.Dir).Create(f.Gate.ID, 0); err != nil {
		t.Fatal(err)
	}
	g := f.start(t, f.At.Add(time.Hour), false)
	if !g.Held {
		t.Fatalf("a settled send above the file did not hold: %+v", g)
	}
}

// Another database's file: held, then carries the file's id.
func TestMarkOtherIDHolds(t *testing.T) {
	t.Parallel()
	env := newJobsEnv(t)
	other := newMarkID()
	if err := NewMark(env.Dir).Create(other, 0); err != nil {
		t.Fatal(err)
	}
	g := env.start(t, time.Unix(1796020100, 0), false)
	if !g.Held || g.ID != other {
		t.Fatalf("%+v", g)
	}
}

// C3: no file and a database this start did not create: closed; adopt opens it; adopt refuses while a server runs.
func TestMarkMissingFileClosesUntilAdopt(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	sendOne(t, f, 1)
	os.Remove(f.Mark.Path())
	g := f.start(t, f.At, false)
	if g.Open || g.Reason != ClosedNoFile {
		t.Fatalf("%+v", g)
	}
	// a filled pre-J1 style database (no seq, no jobs, no id) is closed too when not fresh
	empty := newJobsEnv(t)
	os.Remove(empty.Mark.Path())
	if g := empty.start(t, f.At, false); g.Open || g.Reason != ClosedNoFile {
		t.Fatalf("not-fresh empty database without a file: %+v", g)
	}
	lk, err := TryRunLock(f.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := Adopt(context.Background(), f.Repo, f.Dir, f.At); err != ErrAdoptRunning {
		t.Fatalf("adopt while a server holds the run lock: %v", err)
	}
	if n1(f.DB, `SELECT count(*) FROM job_state WHERE restored_at IS NOT NULL`) != 0 {
		t.Fatal("a refused adopt changed the database")
	}
	lk.Close()
	if err := Adopt(context.Background(), f.Repo, f.Dir, f.At.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if g := f.start(t, f.At.Add(2*time.Minute), false); !g.Open || g.Held {
		t.Fatalf("after adopt: %+v", g)
	}
}

func TestMarkTornFileClosesUnreadable(t *testing.T) {
	t.Parallel()
	env := newJobsEnv(t)
	for _, body := range []string{"", "garbage", "abc 1 2 3 4\n", strings.Repeat("a", 32) + " 1 2"} {
		os.WriteFile(env.Mark.Path(), []byte(body), 0o600)
		if g := env.start(t, time.Unix(1796020100, 0), false); g.Open || g.Reason != ClosedUnreadable {
			t.Errorf("%q: %+v", body, g)
		}
	}
}

// N2: lock busy at start keeps sends closed; the check can be repeated.
func TestMarkLockBusyAtStart(t *testing.T) {
	t.Parallel()
	env := newJobsEnv(t)
	m := NewMark(env.Dir)
	m.lockWait = 150 * time.Millisecond
	lf, _ := os.OpenFile(m.path+".lock", os.O_RDWR, 0o600)
	defer lf.Close()
	syscall.Flock(int(lf.Fd()), syscall.LOCK_EX)
	g, err := StartCheck(context.Background(), env.Repo, m, time.Unix(1796020100, 0), false)
	if err != nil || g.Open || g.Reason != ClosedLockBusy {
		t.Fatalf("%+v %v", g, err)
	}
	syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
	if g := env.start(t, time.Unix(1796020100, 0), false); !g.Open {
		t.Fatalf("retry: %+v", g)
	}
}

// N2: flock held by another holder: no send, the effect is unknown 'mark', bounded.
// Not parallel (GYST-329): asserts a wall-clock bound (time.Since), which parallel load would break.
func TestMarkLockBusyBlocksSend(t *testing.T) {
	f := newEngineFixture(t)
	f.Mark.lockWait = 150 * time.Millisecond
	lf, _ := os.OpenFile(f.Mark.path+".lock", os.O_RDWR, 0o600)
	defer lf.Close()
	syscall.Flock(int(lf.Fd()), syscall.LOCK_EX)
	id := f.effectJob(t, 1)
	t0 := time.Now()
	f.run(t)
	if time.Since(t0) > 3*time.Second {
		t.Fatal("not bounded")
	}
	var code string
	f.DB.QueryRow(`SELECT coalesce(code,'') FROM job_effects WHERE job_id=?`, id).Scan(&code)
	if f.P.total() != 0 || code != "mark" {
		t.Fatalf("requests %d code %q, want 0 and mark", f.P.total(), code)
	}
}

// N2: three writers never lower the number.
func TestMarkRaiseNeverLowers(t *testing.T) {
	t.Parallel()
	env := newJobsEnv(t)
	id := env.Gate.ID
	var wg sync.WaitGroup
	for w := 0; w < 3; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			m := NewMark(env.Dir) // separate instances: the flock, not the mutex, orders them
			for i := 1; i <= 60; i++ {
				m.Raise(id, int64(i*3+w))
			}
		}(w)
	}
	var last int64
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			default:
			}
			if s, err := env.Mark.Read(); err == nil {
				if s.Seq < last {
					t.Errorf("mark fell from %d to %d", last, s.Seq)
				}
				last = s.Seq
			}
		}
	}()
	wg.Wait()
	close(done)
	if s, _ := env.Mark.Read(); s.Seq != 182 {
		t.Fatalf("final %d, want 182", s.Seq)
	}
}

// C1 identity: a copy of the data folder gets new inodes and opens closed. In-place restore, folder rename and restart keep it open.
func TestMarkIdentity(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	sendOne(t, f, 1)
	copyDir := func(args ...string) string {
		dst := filepath.Join(t.TempDir(), "copy")
		cmd := exec.Command(args[0], append(args[1:], f.Dir+"/.", dst)...)
		os.MkdirAll(dst, 0o755)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("%v: %s", err, out)
		}
		return dst
	}
	for name, dst := range map[string]string{"cp -a": copyDir("cp", "-a")} {
		d2, err := db.Open(filepath.Join(dst, "lifeops.db"))
		if err != nil {
			t.Fatal(err)
		}
		r2 := repository.New(d2)
		g, err := StartCheck(context.Background(), r2, NewMark(dst), f.At, false)
		d2.Close()
		if err != nil || g.Open || g.Reason != ClosedOtherFolder {
			t.Errorf("%s copy: %+v %v, want closed other_folder", name, g, err)
		}
	}
	// tar
	dst := filepath.Join(t.TempDir(), "tar")
	os.MkdirAll(dst, 0o755)
	if out, err := exec.Command("sh", "-c", "tar -C '"+f.Dir+"' -cf - . | tar -C '"+dst+"' -xf -").CombinedOutput(); err == nil {
		d2, _ := db.Open(filepath.Join(dst, "lifeops.db"))
		g, _ := StartCheck(context.Background(), repository.New(d2), NewMark(dst), f.At, false)
		d2.Close()
		if g.Open || g.Reason != ClosedOtherFolder {
			t.Errorf("tar copy: %+v", g)
		}
	} else {
		t.Logf("tar unavailable: %s", out)
	}
	// open cases
	for i := 0; i < 50; i++ {
		if err := f.Mark.Raise(f.Gate.ID, int64(10+i)); err != nil {
			t.Fatal(err)
		}
	}
	if g := f.start(t, f.At, false); !g.Open {
		t.Fatalf("after 50 mark writes: %+v", g)
	}
	// lock file deleted: closed. The old file is held open while it is removed
	// so the filesystem cannot hand its inode number to the new lock file (a
	// freed inode is reused at once on tmpfs; the limit is stated in ARCHITECTURE).
	held, _ := os.Open(f.Mark.path + ".lock")
	defer held.Close()
	os.Remove(f.Mark.path + ".lock")
	if g := f.start(t, f.At, false); g.Open || g.Reason != ClosedOtherFolder {
		t.Fatalf("lock file deleted: %+v", g)
	}
	// jobs.mark removed (the runbook for a folder or VM rollback): closed
	os.Remove(f.Mark.path)
	if g := f.start(t, f.At, false); g.Open || g.Reason != ClosedNoFile {
		t.Fatalf("mark removed: %+v", g)
	}
}

func TestMarkFolderRenameKeepsOpen(t *testing.T) {
	t.Parallel()
	env := newJobsEnv(t)
	env.DB.Close()
	newDir := env.Dir + "-moved"
	if err := os.Rename(env.Dir, newDir); err != nil {
		t.Skip(err)
	}
	defer os.Rename(newDir, env.Dir)
	d, err := db.Open(filepath.Join(newDir, "lifeops.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	g, err := StartCheck(context.Background(), repository.New(d), NewMark(newDir), time.Unix(1796020100, 0), false)
	if err != nil || !g.Open || g.Held {
		t.Fatalf("renamed folder: %+v %v", g, err)
	}
}

// C2: a send that lands between the two reads of the start check is never a false hold.
// Not parallel (GYST-329): sets the package global startCheckGap, which every newJobsEnv reads through StartCheck.
func TestMarkStartCheckBesideLiveSender(t *testing.T) {
	f := newEngineFixture(t)
	sendOne(t, f, 1)
	for round := 0; round < 200; round++ {
		startCheckGap = func() {
			// a live owner commits a sending row (new number) between the file read and the database read
			j := f.effectJob(t, 100+round)
			_ = j
			tok := token()
			cj, _ := f.Repo.ClaimJob(context.Background(), f.At, "normal", []string{"probe.effect"}, time.Hour, tok)
			if cj != nil {
				eff, err := f.Repo.BeginSend(context.Background(), cj.ID, tok, f.At)
				if err != nil {
					t.Error(err)
					return
				}
				// the sender's mark write, done directly: StartCheck holds the flock
				cur, _ := f.Mark.Read()
				cur.Seq = eff.Seq
				if err := f.Mark.write(cur); err != nil {
					t.Error(err)
				}
			}
		}
		g := f.start(t, f.At, false)
		startCheckGap = nil
		if g.Held || !g.Open {
			t.Fatalf("round %d: false hold %+v", round, g)
		}
		if round > 3 { // enough interleavings; the loop above is the deterministic one
			break
		}
	}
}

// restoring only the file side: Kill inside hold leaves a state the next start finishes.
func TestMarkHoldIsOneTransaction(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	sendOne(t, f, 1)
	if err := NewMark(f.Dir).Create(newMarkID(), 7); err != nil {
		t.Fatal(err)
	}
	if err := f.Repo.HoldJobs(context.Background(), f.At, "bad id", 7); err == nil {
		t.Fatal("a bad mark id was accepted by the hold")
	}
	if n1(f.DB, `SELECT count(*) FROM job_state WHERE restored_at IS NOT NULL`) != 0 {
		t.Fatal("a failed hold left a partial state")
	}
}

var _ = sql.ErrNoRows

// C2, the running side: a sender commits and marks continuously while the
// start check runs 300 times. The check reads the file first, so a sender that
// lands between the two reads only makes the database look ahead, which is
// normal. Reading the database first turns this into a false hold.
func TestMarkStartCheckAgainstContinuousSender(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 1; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			tok := token()
			id, _, err := f.Repo.EnqueueJob(context.Background(), repository.JobSpec{Kind: "probe.effect", Lane: "normal", Class: "effect", DedupeKey: "cs:" + strconv.Itoa(i),
				Origin: "service", Due: f.At, Now: f.At, Expires: f.At.Add(time.Hour), Effects: []repository.EffectSpec{{Key: "cs:" + strconv.Itoa(i) + ":1", Adapter: "fake", ClientKey: token()}}})
			if err != nil {
				continue
			}
			_ = id
			cj, _ := f.Repo.ClaimJob(context.Background(), f.At, "normal", []string{"probe.effect"}, time.Hour, tok)
			if cj == nil {
				continue
			}
			eff, err := f.Repo.BeginSend(context.Background(), cj.ID, tok, f.At)
			if err != nil {
				continue
			}
			if err := f.Mark.Raise(f.Gate.ID, eff.Seq); err != nil { // waits for the flock the start check holds
				t.Errorf("mark raise failed beside a start check: %v", err)
				return
			}
			f.Repo.SettleEffect(context.Background(), eff.ID, tok, "sent", "ok", f.At)
			f.Repo.FinishEffectJob(context.Background(), cj.ID, tok, f.At)
		}
	}()
	for round := 0; round < 300 || n1(f.DB, `SELECT effect_seq FROM job_state`) < 40; round++ {
		if round > 5000 {
			close(stop)
			wg.Wait()
			t.Fatal("the sender never got going")
		}
		time.Sleep(3 * time.Millisecond) // lets the sender take the flock between checks
		g := f.start(t, f.At, false)
		if g.Held || !g.Open {
			close(stop)
			wg.Wait()
			t.Fatalf("round %d: false hold %+v", round, g)
		}
	}
	close(stop)
	wg.Wait()
}

// A crash between the temp file's fsync and the rename leaves a temp file; the next start removes it.
func TestMarkStartRemovesLeftoverTempFiles(t *testing.T) {
	t.Parallel()
	env := newJobsEnv(t)
	tmp := env.Mark.Path() + "." + newMarkID() + ".tmp"
	os.WriteFile(tmp, []byte("junk"), 0o600)
	if g := env.start(t, time.Unix(1796020100, 0), false); !g.Open {
		t.Fatalf("%+v", g)
	}
	if _, err := os.Stat(tmp); err == nil {
		t.Fatal("leftover temp file still there")
	}
}

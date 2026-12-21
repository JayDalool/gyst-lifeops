package services

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"lifeops-tracker/internal/repository"
)

// data/jobs.mark (GYST-200 N2, N3, C1 to C4). The database can be restored to
// an older state, and then the effect numbers it remembers are behind what was
// really sent. The mark is a second copy of the highest number handed out,
// kept in a file the database restore does not touch. Content, one line:
//
//	<mark_id 32 hex> <seq> <lock inode> <folder inode> <folder device>
//
// The inodes are C1's identity: a copy of the data folder (cp -a, rsync, tar)
// gets new inodes and so opens closed; an in-place database restore, mark
// writes and a folder rename keep them.

// Sends stay closed (DB-only work runs) for these reasons; the page shows a
// fixed text per code and the runbook step it names.
const (
	ClosedNoFile      = "no_file"
	ClosedOtherFolder = "other_folder"
	ClosedUnreadable  = "unreadable"
	ClosedLockBusy    = "lock_busy"
	ClosedNoMarkID    = "no_mark"
)

var (
	// ErrMarkLockBusy: another process holds jobs.mark.lock for more than the wait.
	ErrMarkLockBusy = errors.New("jobs.mark lock busy")
	// ErrMarkIdentity: the lock file or the folder is not the one the mark was made for.
	ErrMarkIdentity = errors.New("jobs.mark belongs to another folder")
	// ErrMarkOtherID: the file belongs to another database.
	ErrMarkOtherID = errors.New("jobs.mark belongs to another database")
	// ErrMarkMissing: no file.
	ErrMarkMissing = errors.New("jobs.mark missing")
)

// MarkState is what the file holds.
type MarkState struct {
	ID                      string
	Seq                     int64
	LockIno, DirIno, DirDev uint64
}

// Mark is the file and its lock.
type Mark struct {
	path     string
	lockWait time.Duration
	mu       sync.Mutex
	// Point is the crash-test hook; nil in production.
	Point func(string)
	// Fault is the disk-full test hook (GYST-200 GATE J1-8): an error returned
	// for a named step of the file write stands in for a full disk. nil in
	// production.
	Fault func(step string) error
}

// NewMark names data/jobs.mark in dir.
func NewMark(dir string) *Mark {
	return &Mark{path: filepath.Join(dir, "jobs.mark"), lockWait: 2 * time.Second}
}

// Path is the file's path (for the runbook text in tests only).
func (m *Mark) Path() string { return m.path }

func (m *Mark) fault(step string) error {
	if m.Fault != nil {
		return m.Fault(step)
	}
	return nil
}

func (m *Mark) point(name string) {
	if m.Point != nil {
		m.Point(name)
	}
}

func newMarkID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err) // no randomness is no safe id
	}
	return hex.EncodeToString(b)
}

func parseMark(b []byte) (MarkState, error) {
	var s MarkState
	n, err := fmt.Sscanf(string(b), "%s %d %d %d %d", &s.ID, &s.Seq, &s.LockIno, &s.DirIno, &s.DirDev)
	if err != nil || n != 5 || len(s.ID) != 32 || strings.Trim(s.ID, "0123456789abcdef") != "" || s.Seq < 0 || !strings.HasSuffix(string(b), "\n") {
		return s, errors.New("jobs.mark torn or unreadable")
	}
	return s, nil
}

// Read returns the file's state, or ErrMarkMissing.
func (m *Mark) Read() (MarkState, error) {
	b, err := os.ReadFile(m.path)
	if errors.Is(err, os.ErrNotExist) {
		return MarkState{}, ErrMarkMissing
	}
	if err != nil {
		return MarkState{}, err
	}
	return parseMark(b)
}

func dirOf(p string) string { return filepath.Dir(p) }

func statIdent(path string) (ino, dev uint64, err error) {
	var st syscall.Stat_t
	if err = syscall.Stat(path, &st); err != nil {
		return 0, 0, err
	}
	return st.Ino, uint64(st.Dev), nil
}

// lock takes the in-process mutex and flock(2) on the lock file, waiting at
// most lockWait (N2). The returned func releases both.
func (m *Mark) lock() (lockIno uint64, unlock func(), err error) {
	m.mu.Lock()
	f, err := os.OpenFile(m.path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		m.mu.Unlock()
		return 0, nil, err
	}
	// A timer, not a wall-clock reading: the wait is a real-time bound that a
	// fake or stepped clock must not stretch or cut (and the clock guard bars
	// raw time.Now outside internal/clock).
	timeout := time.NewTimer(m.lockWait)
	defer timeout.Stop()
	for {
		if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			break
		}
		select {
		case <-timeout.C:
			f.Close()
			m.mu.Unlock()
			return 0, nil, ErrMarkLockBusy
		case <-time.After(5 * time.Millisecond):
		}
	}
	var st syscall.Stat_t
	if err = syscall.Fstat(int(f.Fd()), &st); err != nil {
		f.Close()
		m.mu.Unlock()
		return 0, nil, err
	}
	return st.Ino, func() { f.Close(); m.mu.Unlock() }, nil
}

// identityOK compares the file's recorded inodes with the lock file and folder
// as they are now.
func (m *Mark) identityOK(s MarkState, lockIno uint64) error {
	dIno, dDev, err := statIdent(dirOf(m.path))
	if err != nil {
		return err
	}
	if s.LockIno != lockIno || s.DirIno != dIno || s.DirDev != dDev {
		return ErrMarkIdentity
	}
	return nil
}

// write replaces the file: temp, fsync, rename, folder fsync (N2).
func (m *Mark) write(s MarkState) error {
	tmp := fmt.Sprintf("%s.%s.tmp", m.path, newMarkID())
	if err := m.fault("temp"); err != nil {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "%s %d %d %d %d\n", s.ID, s.Seq, s.LockIno, s.DirIno, s.DirDev)
	if err == nil {
		err = m.fault("write")
	}
	if err == nil {
		err = f.Sync()
	}
	if err == nil {
		err = m.fault("fsync")
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	m.point("mark_synced")
	if err = m.fault("rename"); err == nil {
		err = os.Rename(tmp, m.path)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	m.point("mark_renamed")
	d, err := os.Open(dirOf(m.path))
	if err != nil {
		return err
	}
	defer d.Close()
	err = d.Sync()
	if err == nil {
		err = m.fault("dirsync")
	}
	m.point("mark_dir_synced")
	return err
}

// Raise writes max(file, seq) under the lock for mark id. It never lowers the
// number (a blind write by a slower writer would, N2). A busy lock, a missing
// or foreign file, or any I/O error is an error: the caller sends nothing.
func (m *Mark) Raise(id string, seq int64) error {
	lockIno, unlock, err := m.lock()
	if err != nil {
		return err
	}
	defer unlock()
	m.point("mark_locked")
	cur, err := m.Read()
	if err != nil {
		return err
	}
	if cur.ID != id {
		return ErrMarkOtherID
	}
	if err := m.identityOK(cur, lockIno); err != nil {
		return err
	}
	if cur.Seq >= seq {
		return nil
	}
	cur.Seq = seq
	return m.write(cur)
}

// Create writes a new mark file (new database, or adopt): a new id, the given
// number, the identity of this lock file and folder. Under the lock.
func (m *Mark) Create(id string, seq int64) error {
	lockIno, unlock, err := m.lock()
	if err != nil {
		return err
	}
	defer unlock()
	dIno, dDev, err := statIdent(dirOf(m.path))
	if err != nil {
		return err
	}
	return m.write(MarkState{ID: id, Seq: seq, LockIno: lockIno, DirIno: dIno, DirDev: dDev})
}

// ReadLocked reads the file and checks its identity under the lock, so a
// writer cannot move it between the two (C2: the file is read before the
// database, under the flock).
func (m *Mark) ReadLocked() (MarkState, uint64, func(), error) {
	lockIno, unlock, err := m.lock()
	if err != nil {
		return MarkState{}, 0, nil, err
	}
	// Leftover temp files are removed only under the flock: a writer's temp
	// file exists only while it holds the flock, so none that is live is lost
	// (a test found the start check deleting a running writer's temp file).
	m.RemoveStaleTemps()
	s, err := m.Read()
	if err != nil {
		unlock()
		return MarkState{}, lockIno, nil, err
	}
	return s, lockIno, unlock, nil
}

// RemoveStaleTemps deletes the temp files a crash left beside the mark.
func (m *Mark) RemoveStaleTemps() {
	matches, _ := filepath.Glob(m.path + ".*.tmp")
	for _, p := range matches {
		os.Remove(p)
	}
}

// startCheckGap runs between the file read and the database read of StartCheck.
var startCheckGap func()

// SendsGate says whether external sends may start, and why not.
type SendsGate struct {
	Open   bool
	Reason string // "" when open; else one of the Closed* codes
	// Held is true when this start held the jobs (a restore was found).
	Held bool
	// ID is the mark id the engine writes with.
	ID string
}

// StartCheck decides at start whether sends open (N2 start rule, N3, C2, C3).
// fresh is true only when this very start created the database. The order is
// the review's C2: file first, under the flock, then the database; both reads
// before the hold's single immediate transaction. A send that lands between
// the two reads can only make the database look ahead of the file, which is
// normal and never a false hold.
func StartCheck(ctx context.Context, repo *repository.Repository, mark *Mark, now time.Time, fresh bool) (SendsGate, error) {
	file, lockIno, unlock, err := mark.ReadLocked()
	if errors.Is(err, ErrMarkLockBusy) {
		return SendsGate{Reason: ClosedLockBusy}, nil
	}
	if errors.Is(err, ErrMarkMissing) {
		return startWithoutFile(ctx, repo, mark, fresh)
	}
	if err != nil {
		return SendsGate{Reason: ClosedUnreadable}, nil
	}
	defer unlock()
	if err := mark.identityOK(file, lockIno); err != nil {
		if errors.Is(err, ErrMarkIdentity) {
			return SendsGate{Reason: ClosedOtherFolder}, nil
		}
		return SendsGate{Reason: ClosedUnreadable}, nil
	}
	// Test seam: a send that lands between the two reads (C2). Nil outside tests.
	if startCheckGap != nil {
		startCheckGap()
	}
	facts, err := repo.ReadJobsStart(ctx, file.Seq)
	if err != nil {
		return SendsGate{}, err
	}
	hold := false
	if facts.MarkID != "" && facts.MarkID != file.ID {
		hold = true // another database's file
	}
	if file.Seq > facts.EffectSeq || (facts.MarkID == "" && file.Seq > 0) {
		hold = true // the database fell behind the file: it was restored
	}
	if !hold && facts.EffectSeq > file.Seq && facts.AboveFile > 0 {
		hold = true // a settled send above the file's number: the file is the older one
	}
	if hold {
		mark.point("before_hold")
		if err := repo.HoldJobs(ctx, now, file.ID, file.Seq); err != nil {
			return SendsGate{}, err
		}
		mark.point("after_hold")
		facts, err = repo.ReadJobsStart(ctx, file.Seq)
		if err != nil {
			return SendsGate{}, err
		}
		if err := writeUnderHeldLock(mark, file, facts.EffectSeq); err != nil {
			return SendsGate{Reason: ClosedUnreadable}, nil
		}
		return SendsGate{Open: true, Held: true, ID: file.ID}, nil
	}
	if facts.MarkID == "" {
		if err := repo.SetJobsMarkID(ctx, file.ID); err != nil {
			return SendsGate{}, err
		}
	}
	if file.Seq < facts.EffectSeq {
		if err := writeUnderHeldLock(mark, file, facts.EffectSeq); err != nil {
			return SendsGate{Reason: ClosedUnreadable}, nil
		}
	}
	return SendsGate{Open: true, ID: file.ID}, nil
}

// writeUnderHeldLock raises the file while StartCheck still holds the flock
// (the caller's unlock runs later). It writes directly, not through Raise,
// because Raise would wait for the lock this goroutine already holds.
func writeUnderHeldLock(m *Mark, cur MarkState, seq int64) error {
	if cur.Seq >= seq {
		return nil
	}
	cur.Seq = seq
	return m.write(cur)
}

func startWithoutFile(ctx context.Context, repo *repository.Repository, mark *Mark, fresh bool) (SendsGate, error) {
	facts, err := repo.ReadJobsStart(ctx, 0)
	if err != nil {
		return SendsGate{}, err
	}
	// C3: only a database this very start created may begin without a file.
	// A filled database copied or restored without it could have sent already.
	if !fresh || facts.MarkID != "" || facts.EffectSeq > 0 || facts.EffectJobs > 0 {
		return SendsGate{Reason: ClosedNoFile}, nil
	}
	id := newMarkID()
	if err := mark.Create(id, 0); err != nil {
		if errors.Is(err, ErrMarkLockBusy) {
			return SendsGate{Reason: ClosedLockBusy}, nil
		}
		return SendsGate{Reason: ClosedUnreadable}, nil
	}
	if err := repo.SetJobsMarkID(ctx, id); err != nil {
		return SendsGate{}, err
	}
	return SendsGate{Open: true, ID: id}, nil
}

// ErrAdoptRunning: a server holds the run lock.
var ErrAdoptRunning = errors.New("a server is running: stop it first")

// RunLock is the flock a running server holds on data/jobs.run.lock. Adopt
// refuses while it is held, so an old process cannot keep sending while the
// database is re-adopted.
type RunLock struct{ f *os.File }

// TryRunLock takes the run lock without waiting.
func TryRunLock(dir string) (*RunLock, error) {
	f, err := os.OpenFile(filepath.Join(dir, "jobs.run.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, ErrAdoptRunning
	}
	return &RunLock{f: f}, nil
}

// Close releases the lock.
func (l *RunLock) Close() error { return l.f.Close() }

// Adopt is `lifeops jobs adopt` (Jay, server stopped, runbook): it accepts
// this database and folder as the live ones. A new mark id and file are
// written, then the jobs are held as for a restore (every open effect job
// goes to held or unknown, so nothing sends twice). Order: the file first. A
// crash in between leaves a database with another mark_id than the file,
// which the next start holds again; that is right.
func Adopt(ctx context.Context, repo *repository.Repository, dir string, now time.Time) error {
	lk, err := TryRunLock(dir)
	if err != nil {
		return err
	}
	defer lk.Close()
	mark := NewMark(dir)
	facts, err := repo.ReadJobsStart(ctx, 0)
	if err != nil {
		return err
	}
	id := newMarkID()
	if err := mark.Create(id, facts.EffectSeq); err != nil {
		return err
	}
	return repo.HoldJobs(ctx, now, id, facts.EffectSeq)
}

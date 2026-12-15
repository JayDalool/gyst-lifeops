package services

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"
)

// BackupResult is the bounded outcome of the last backup run. A run counts as
// OK only when it reported "ok" and was verified (GYST-184).
type BackupResult string

const (
	BackupResultOK     BackupResult = "ok"
	BackupResultFailed BackupResult = "failed"
)

// BackupAge bands the time since the last run finished, using the inclusive
// 36 h and 72 h limits that Attention and Settings share.
type BackupAge int

const (
	BackupAgeFresh    BackupAge = iota
	BackupAgeLate               // 36 h or more
	BackupAgeCritical           // 72 h or more
)

// ErrBackupNotConfigured means no status file path is set. Attention treats it
// as "nothing to report"; Settings treats it as Unknown.
var ErrBackupNotConfigured = errors.New("backup status path not configured")

// BackupState is the parsed status file. Raw carries the fields used to
// fingerprint an Attention item; it never reaches a page.
type BackupState struct {
	FinishedAt time.Time
	Result     BackupResult
	Age        BackupAge
	Raw        string
}

type backupStatus struct {
	FinishedAt string
	Result     string
	Verified   bool
}

// parseBackupStatus decodes the status object strictly (GYST-184 review): the
// three fields must each appear exactly once with the right type, so an
// incomplete or conflicting file is an error (Unknown), never a guessed
// Failed or OK. Other fields are skipped unread.
func parseBackupStatus(data []byte) (backupStatus, error) {
	var st backupStatus
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return st, errors.New("backup status is not an object")
	}
	seen := map[string]bool{}
	// A pointer so JSON null is visible: decoding null into a bool would leave
	// false and read as a known failure.
	var verified *bool
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return st, err
		}
		key, _ := tok.(string)
		// encoding/json matches field names case-insensitively, so do the same
		// when looking for duplicates.
		name := strings.ToLower(key)
		var target any
		switch name {
		case "finished_at":
			target = &st.FinishedAt
		case "result":
			target = &st.Result
		case "verified":
			target = &verified
		}
		if target == nil {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return st, err
			}
			continue
		}
		if seen[name] {
			return st, errors.New("backup status field repeated")
		}
		seen[name] = true
		if err := dec.Decode(target); err != nil {
			return st, err
		}
	}
	if _, err := dec.Token(); err != nil {
		return st, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return st, errors.New("backup status has trailing data")
	}
	// Only the results the backup writer produces are accepted; a blank or
	// unknown outcome is not a known result.
	if len(seen) != 3 || verified == nil || (st.Result != "ok" && st.Result != "failed") {
		return st, errors.New("backup status is incomplete")
	}
	st.Verified = *verified
	return st, nil
}

// openBackupStatus opens only a regular file and never follows a symlink, so
// the path cannot be pointed at a backup, and O_NONBLOCK keeps a FIFO from
// blocking the open.
func openBackupStatus(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("backup status is not a regular file")
	}
	return f, nil
}

// ReadBackupStatus is the one reader of the backup status file for Attention
// and Settings. A missing, unreadable, oversized, invalid or future-dated file
// is an error, never "healthy". Only the status file is read, never a backup,
// and its other fields (such as its location) are ignored.
func (s *Service) ReadBackupStatus(now time.Time) (BackupState, error) {
	path := s.BackupStatusPath
	if path == "" {
		return BackupState{}, ErrBackupNotConfigured
	}
	f, err := openBackupStatus(path)
	if err != nil {
		return BackupState{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, backupStatusMaxSize+1))
	if err != nil {
		return BackupState{}, err
	}
	if len(data) > backupStatusMaxSize {
		return BackupState{}, errors.New("backup status file too large")
	}
	st, err := parseBackupStatus(data)
	if err != nil {
		return BackupState{}, err
	}
	finished, err := time.Parse(time.RFC3339, st.FinishedAt)
	if err != nil {
		return BackupState{}, fmt.Errorf("backup finished_at: %w", err)
	}
	age := now.Sub(finished)
	if age < 0 {
		return BackupState{}, errors.New("backup finished_at is in the future")
	}
	state := BackupState{
		FinishedAt: finished,
		Result:     BackupResultFailed,
		Age:        BackupAgeFresh,
		Raw:        fmt.Sprintf("%s %s %t", st.FinishedAt, st.Result, st.Verified),
	}
	if st.Result == "ok" && st.Verified {
		state.Result = BackupResultOK
	}
	switch {
	case age >= backupCriticalAfter:
		state.Age = BackupAgeCritical
	case age >= backupWarnAfter:
		state.Age = BackupAgeLate
	}
	return state, nil
}

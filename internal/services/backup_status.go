package services

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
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
	FinishedAt string `json:"finished_at"`
	Result     string `json:"result"`
	Verified   bool   `json:"verified"`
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
	f, err := os.Open(path)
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
	var st backupStatus
	if err := json.Unmarshal(data, &st); err != nil {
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

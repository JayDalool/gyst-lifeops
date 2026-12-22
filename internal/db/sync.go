package db

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// OpenSync opens data/sync.db, the Secretary's stored copies of provider data
// (ADR 0002, GYST-270). It is a cache: nothing in it is the only copy, so a file
// that is broken is moved aside and made again instead of stopping the start.
//
// Broken means: it does not open, PRAGMA quick_check does not say "ok", or its
// own migrations (migrationsDir) fail. The file and its -wal and -shm are moved
// aside, never deleted, to sync.broken-<UTC stamp>.db (and -wal, -shm): a name
// that still ends in .db, so the permission scan of GYST-VN-009 keeps listing it.
// If the second try fails too, the error comes back and the caller runs on
// without a calendar.
func OpenSync(path, migrationsDir string) (*sql.DB, error) {
	database, err := openSyncOnce(path, migrationsDir)
	if err == nil {
		return database, nil
	}
	if err := moveSyncAside(path, time.Now().UTC()); err != nil {
		return nil, err
	}
	return openSyncOnce(path, migrationsDir)
}

func openSyncOnce(path, migrationsDir string) (*sql.DB, error) {
	// Created 0600 before SQLite sees it: the -wal and -shm files take the mode of
	// the main file, so no moment exists where a side file is wider.
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	database, err := Open(path)
	if err != nil {
		return nil, err
	}
	var verdict string
	if err := database.QueryRow(`PRAGMA quick_check`).Scan(&verdict); err != nil || verdict != "ok" {
		database.Close()
		return nil, errors.New("sync database failed its check")
	}
	if err := Migrate(database, migrationsDir); err != nil {
		database.Close()
		return nil, err
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Chmod(path+suffix, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			database.Close()
			return nil, err
		}
	}
	return database, nil
}

// moveSyncAside renames sync.db and its side files. A file that is not there is
// skipped; a rename that fails stops the move (the caller then runs without it).
func moveSyncAside(path string, now time.Time) error {
	stamp := now.Format("20060102T150405Z")
	base := strings.TrimSuffix(path, ".db")
	for _, side := range []string{"", "-wal", "-shm"} {
		to := base + ".broken-" + stamp + ".db" + side
		if err := os.Rename(path+side, to); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

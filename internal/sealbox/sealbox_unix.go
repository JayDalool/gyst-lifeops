//go:build !windows

package sealbox

import (
	"os"
	"syscall"
)

// noFollow makes the open of a new key file refuse a link planted at the path.
const noFollow = syscall.O_NOFOLLOW

// geteuid is a test seam: the owner rule can't be driven without root, so the
// tests change the user the files are compared with.
var geteuid = os.Geteuid

// ownedByUs: a key file or folder made by another user is not trusted.
func ownedByUs(info os.FileInfo) bool { return ownedBy(info, geteuid()) }

func ownedBy(info os.FileInfo, uid int) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == uid
}

// LockFile takes a non-blocking flock on path (created 0600 if missing) and
// returns the release function. The server holds it shared for its whole life;
// `lifeops credentials rotate` takes it exclusive, so a rotation can never run
// beside a server (GYST-201 plan review C5). ErrLocked means the other side
// holds it.
func LockFile(path string, exclusive bool) (release func(), err error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|noFollow, 0o600)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_SH
	if exclusive {
		how = syscall.LOCK_EX
	}
	if err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB); err != nil {
		f.Close()
		if err == syscall.EWOULDBLOCK {
			return nil, ErrLocked
		}
		return nil, err
	}
	return func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

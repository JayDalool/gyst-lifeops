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

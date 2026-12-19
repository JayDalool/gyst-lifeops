//go:build !windows

package sealbox

import (
	"os"
	"syscall"
)

// noFollow makes the open of a new key file refuse a link planted at the path.
const noFollow = syscall.O_NOFOLLOW

// ownedByUs: a key file or folder made by another user is not trusted.
func ownedByUs(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}

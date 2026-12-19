//go:build windows

package sealbox

import "os"

// Windows has no Unix owner or mode bits; the server runs on Linux.
const noFollow = 0

func ownedByUs(os.FileInfo) bool { return true }

// LockFile has no Windows form; the server runs on Linux. It always succeeds,
// so a Windows build never blocks, and gives no protection.
func LockFile(string, bool) (func(), error) { return func() {}, nil }

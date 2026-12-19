//go:build windows

package sealbox

import "os"

// Windows has no Unix owner or mode bits; the server runs on Linux.
const noFollow = 0

func ownedByUs(os.FileInfo) bool { return true }

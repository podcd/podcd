//go:build unix

package reconciler

import (
	"os"
	"syscall"
)

// ownedByRoot reports whether root owns the file, so that no rootless pod made it.
func ownedByRoot(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Uid == 0
}

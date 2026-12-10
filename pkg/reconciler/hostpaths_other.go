//go:build !unix

package reconciler

import "os"

// ownedByRoot cannot be told here; every link counts as one a pod could have made.
func ownedByRoot(os.FileInfo) bool { return false }

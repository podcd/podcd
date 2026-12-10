package reconciler

import "errors"

// ErrLockHeld is Acquire's error when another process holds the lock, as opposed to one that cannot take it.
var ErrLockHeld = errors.New("held by another process")

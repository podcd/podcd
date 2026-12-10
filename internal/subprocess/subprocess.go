// Package subprocess runs external tools with a deadline and errors that include the command and its output.
package subprocess

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Command is one invocation.
type Command struct {
	Bin  string
	Args []string
	Dir  string   // working directory; "" for the current one
	Env  []string // full environment; nil inherits the process's
	// Stdin is fed to the process; it carries secrets, which must never be args.
	Stdin string
	// Timeout bounds the run; zero means no deadline beyond ctx.
	Timeout time.Duration
}

// Run returns stdout; errors carry the command line and stderr (else stdout).
func Run(ctx context.Context, c Command) (string, error) {
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, c.Bin, c.Args...)
	cmd.Dir = c.Dir
	// A killed tool's children (git's remote helper) can hold the pipes open; stop waiting for them.
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = c.Env
	if c.Stdin != "" {
		cmd.Stdin = strings.NewReader(c.Stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil // exited 0; only a child still held the pipes
	}
	if err == nil {
		return stdout.String(), nil
	}
	msg := strings.TrimSpace(stderr.String())
	if msg == "" {
		msg = strings.TrimSpace(stdout.String())
	}
	if msg == "" {
		msg = err.Error()
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		msg += " (timed out)"
	}
	return stdout.String(), fmt.Errorf("%s %s: %s", filepath.Base(c.Bin), strings.Join(c.Args, " "), msg)
}

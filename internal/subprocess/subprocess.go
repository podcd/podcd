// Package subprocess runs external tools with a deadline and errors that include the command and its output.
package subprocess

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

// ErrStalled: the run wrote nothing for Command.Stall and was killed.
var ErrStalled = errors.New("stalled")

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
	// Stall kills the run once it has written nothing to stdout or stderr for this long; zero never does.
	Stall time.Duration
}

// Run returns stdout; errors carry the command line and stderr (else stdout).
func Run(ctx context.Context, c Command) (string, error) {
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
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
	if c.Stall > 0 {
		var last atomic.Int64
		last.Store(time.Now().UnixNano())
		cmd.Stdout, cmd.Stderr = active{&stdout, &last}, active{&stderr, &last}
		killGroup(cmd)
		go func() {
			tick := time.NewTicker(max(c.Stall/10, time.Millisecond))
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
					if time.Since(time.Unix(0, last.Load())) >= c.Stall {
						stop(ErrStalled)
						return
					}
				}
			}
		}()
	}
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil // exited 0; only a child still held the pipes
	}
	if err == nil {
		return stdout.String(), nil
	}
	msg := strings.TrimSpace(lastDrawn(stderr.String()))
	if msg == "" {
		msg = strings.TrimSpace(stdout.String())
	}
	if msg == "" {
		msg = err.Error()
	}
	what := RedactURLs(filepath.Base(c.Bin) + " " + strings.Join(c.Args, " "))
	msg = RedactURLs(msg)
	if errors.Is(context.Cause(ctx), ErrStalled) {
		return stdout.String(), fmt.Errorf("%s: %s: %w: no output for %s", what, msg, ErrStalled, c.Stall)
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		msg += " (timed out)"
	}
	return stdout.String(), fmt.Errorf("%s: %s", what, msg)
}

// lastDrawn keeps the last state of each progress line, which a meter redraws behind \r.
func lastDrawn(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		l = strings.TrimSuffix(l, "\r")
		lines[i] = l[strings.LastIndex(l, "\r")+1:]
	}
	return strings.Join(lines, "\n")
}

// active records when the process last wrote anything.
type active struct {
	w    io.Writer
	last *atomic.Int64
}

func (a active) Write(p []byte) (int, error) {
	a.last.Store(time.Now().UnixNano())
	return a.w.Write(p)
}

// httpUserInfo matches the user info of an http(s) URL, up to its last @: a token may be the password or the user name.
var httpUserInfo = regexp.MustCompile(`(?i)(https?://)[^/\s]*@`)

// RedactURLs hides the user info of every http(s) URL in s: errors and status end up in logs and state files.
// ssh user names (git@host) carry no secret and stay.
func RedactURLs(s string) string { return httpUserInfo.ReplaceAllString(s, "${1}***@") }

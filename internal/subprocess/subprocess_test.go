package subprocess

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestRunReturnsStdoutAndExplainsFailures(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	ctx := context.Background()
	out, err := Run(ctx, Command{Bin: "sh", Args: []string{"-c", "echo hello"}})
	if err != nil || out != "hello\n" {
		t.Fatalf("got %q, %v", out, err)
	}

	_, err = Run(ctx, Command{Bin: "sh", Args: []string{"-c", "echo the reason >&2; exit 3"}})
	if err == nil || !strings.Contains(err.Error(), "the reason") || !strings.HasPrefix(err.Error(), "sh -c") {
		t.Fatalf("the error should carry the command and stderr, got %v", err)
	}

	// With nothing on stderr, stdout is the best explanation available.
	_, err = Run(ctx, Command{Bin: "sh", Args: []string{"-c", "echo only stdout; exit 1"}})
	if err == nil || !strings.Contains(err.Error(), "only stdout") {
		t.Fatalf("got %v", err)
	}

	out, err = Run(ctx, Command{Bin: "sh", Args: []string{"-c", "pwd"}, Dir: t.TempDir()})
	if err != nil || strings.TrimSpace(out) == "" {
		t.Fatalf("Dir should be honoured: %q %v", out, err)
	}
}

func TestRunTimesOutAndSaysSo(t *testing.T) {
	if _, err := exec.LookPath("sleep"); err != nil {
		t.Skip("no sleep")
	}
	start := time.Now()
	_, err := Run(context.Background(), Command{Bin: "sleep", Args: []string{"30"}, Timeout: 50 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("want a timeout error, got %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("the timeout did not cut the command short")
	}
}

// A child that outlives the killed tool and keeps its pipes open must not hold Run past Timeout.
func TestRunReturnsWhenAChildKeepsThePipesOpen(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	start := time.Now()
	_, err := Run(context.Background(), Command{Bin: "sh", Args: []string{"-c", "sleep 60 & wait"}, Timeout: 200 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("want a timeout, got %v", err)
	}
	if took := time.Since(start); took > 15*time.Second {
		t.Fatalf("Run returned after %s", took)
	}
}

// A tool that exits 0 while a child it left holds the pipes is still a success.
func TestRunSucceedsWhenAChildOutlivesASuccessfulTool(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	out, err := Run(context.Background(), Command{Bin: "sh", Args: []string{"-c", "echo hi; sleep 8 &"}})
	if err != nil || strings.TrimSpace(out) != "hi" {
		t.Fatalf("Run = %q, %v; want hi, nil", out, err)
	}
}

func TestRunKillsAStalledRunNotABusyOne(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	ctx := context.Background()
	start := time.Now()
	_, err := Run(ctx, Command{Bin: "sh", Args: []string{"-c", "echo started >&2; sleep 30 & wait"}, Stall: 300 * time.Millisecond})
	// Under WaitDelay: the orphaned sleep must be killed too, not left holding the pipes.
	if !errors.Is(err, ErrStalled) || time.Since(start) > 3*time.Second {
		t.Fatalf("a silent run must be killed as stalled, got %v after %s", err, time.Since(start))
	}
	busy := "i=0; while [ $i -lt 30 ]; do printf 'x\\r' >&2; sleep 0.1; i=$((i+1)); done" // about 3 s
	if _, err := Run(ctx, Command{Bin: "sh", Args: []string{"-c", busy}, Stall: 2 * time.Second}); err != nil {
		t.Fatalf("a run that keeps writing must not be killed, got %v", err)
	}
	_, err = Run(ctx, Command{Bin: "sh", Args: []string{"-c", "printf 'meter 1%%\\rmeter 100%%\\nfatal: why\\n' >&2; exit 1"}})
	if err == nil || strings.Contains(err.Error(), "1%\r") || !strings.Contains(err.Error(), "meter 100%\nfatal: why") {
		t.Fatalf("a progress meter should leave only its last state, got %q", err)
	}
}

func TestRunHidesAURLPasswordInItsError(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	_, err := Run(context.Background(), Command{Bin: "sh", Args: []string{"-c", "echo fatal: https://u:s3cret@host/r.git >&2; exit 1", "https://u:s3cret@host/r.git", "ssh://git@host/r.git"}})
	if err == nil || strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "https://***@host/r.git") || !strings.Contains(err.Error(), "ssh://git@host/r.git") {
		t.Fatalf("got %v", err)
	}
	for in, want := range map[string]string{
		"https://u:s3cret@host/r.git":                      "https://***@host/r.git",
		"https://ghp_s3cret@github.com/r.git":              "https://***@github.com/r.git",
		"HTTPS://u:s3cret@host":                            "HTTPS://***@host",
		"https://u:p@s3cret@host/r.git":                    "https://***@host/r.git",
		"https://me@corp.com:s3cret@host/r":                "https://***@host/r",
		"https://u:p%40s3cret@host/r":                      "https://***@host/r",
		"a http://u:s3cret@h/x and https://t0ks3cret@h/y.": "a http://***@h/x and https://***@h/y.",
		"ssh://git@host:22/r.git":                          "ssh://git@host:22/r.git",
		"git@host:r.git":                                   "git@host:r.git",
		"https://host/r.git user@example.com":              "https://host/r.git user@example.com",
	} {
		if got := RedactURLs(in); got != want || strings.Contains(got, "s3cret") {
			t.Errorf("RedactURLs(%q) = %q, want %q", in, got, want)
		}
	}
}

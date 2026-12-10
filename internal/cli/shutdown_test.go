package cli

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/podcd/podcd/pkg/reconciler"
)

// Every command that builds an engine closes it, on failure too, so its Vault logins are revoked.
func TestEngineCommandsCloseTheirEngine(t *testing.T) {
	closed := 0
	saved := closeEngine
	closeEngine = func(e *reconciler.Engine) { closed++; saved(e) }
	t.Cleanup(func() { closeEngine = saved })

	agentConfig(t)
	if _, code := run(t, "remove"); code == 0 {
		t.Fatal("remove with no names should fail")
	}
	if closed != 1 {
		t.Errorf("a failing command closed its engine %d times, want 1", closed)
	}
	if out, code := run(t, "get", "--repo", t.TempDir()); code != 0 {
		t.Fatalf("get: %s", out)
	}
	if closed != 2 {
		t.Errorf("get closed its engine %d times, want 1", closed-1)
	}
}

// The first interrupt cancels the command; a second one ends the process even while the shutdown is slow.
func TestASecondInterruptEndsTheProcess(t *testing.T) {
	if os.Getenv("PODCD_TEST_INTERRUPT_CHILD") == "1" {
		ctx, stop := interruptContext()
		defer stop()
		fmt.Println("ready")
		<-ctx.Done()
		fmt.Println("shutting down")
		time.Sleep(30 * time.Second) // a shutdown that does not end on its own
		os.Exit(0)
	}
	if runtime.GOOS == "windows" {
		t.Skip("no SIGINT to send")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestASecondInterruptEndsTheProcess$") //nolint:gosec // the test binary itself
	cmd.Env = append(os.Environ(), "PODCD_TEST_INTERRUPT_CHILD=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(stdout)
	waitFor := func(want string) {
		t.Helper()
		for lines.Scan() {
			if strings.TrimSpace(lines.Text()) == want {
				return
			}
		}
		_ = cmd.Process.Kill()
		t.Fatalf("the child never printed %q", want)
	}
	waitFor("ready")
	_ = cmd.Process.Signal(os.Interrupt)
	waitFor("shutting down")

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	deadline := time.After(10 * time.Second)
	for {
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case err := <-done:
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGINT {
				t.Fatalf("want the child ended by the second interrupt, got %v", err)
			}
			return
		case <-time.After(100 * time.Millisecond):
		case <-deadline:
			_ = cmd.Process.Kill()
			t.Fatal("a second interrupt did not end the slow shutdown")
		}
	}
}

// A closed terminal (SIGHUP) cancels the command like an interrupt.
func TestAHangupCancels(t *testing.T) {
	if os.Getenv("PODCD_TEST_INTERRUPT_CHILD") == "hangup" {
		ctx, stop := interruptContext()
		defer stop()
		fmt.Println("ready")
		<-ctx.Done()
		fmt.Println("cancelled")
		os.Exit(0)
	}
	if runtime.GOOS == "windows" {
		t.Skip("no SIGHUP to send")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestAHangupCancels$") //nolint:gosec // the test binary itself
	cmd.Env = append(os.Environ(), "PODCD_TEST_INTERRUPT_CHILD=hangup")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(stdout)
	var seen []string
	for lines.Scan() {
		line := strings.TrimSpace(lines.Text())
		seen = append(seen, line)
		if line == "ready" {
			_ = cmd.Process.Signal(syscall.SIGHUP)
		}
	}
	if err := cmd.Wait(); err != nil || !slices.Contains(seen, "cancelled") {
		t.Fatalf("want the command cancelled, got %v, output %q", err, seen)
	}
}

// A process started with SIGINT ignored keeps ignoring it.
func TestAnIgnoredInterruptStaysIgnored(t *testing.T) {
	if os.Getenv("PODCD_TEST_INTERRUPT_CHILD") == "ignored" {
		signal.Ignore(os.Interrupt) // as a shell starts a background job
		ctx, stop := interruptContext()
		defer stop()
		fmt.Println("ready")
		select {
		case <-ctx.Done():
			fmt.Println("cancelled")
			os.Exit(1)
		case <-time.After(time.Second):
			fmt.Println("still running")
			os.Exit(0)
		}
	}
	if runtime.GOOS == "windows" {
		t.Skip("no SIGINT to send")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestAnIgnoredInterruptStaysIgnored$") //nolint:gosec // the test binary itself
	cmd.Env = append(os.Environ(), "PODCD_TEST_INTERRUPT_CHILD=ignored")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(stdout)
	var seen []string
	for lines.Scan() {
		line := strings.TrimSpace(lines.Text())
		seen = append(seen, line)
		if line == "ready" {
			_ = cmd.Process.Signal(os.Interrupt)
		}
	}
	if err := cmd.Wait(); err != nil || !slices.Contains(seen, "still running") {
		t.Fatalf("want the interrupt ignored, got %v, output %q", err, seen)
	}
}

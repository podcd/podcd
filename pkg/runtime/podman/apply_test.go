package podman

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/podcd/podcd/internal/atomicfile"
	"github.com/podcd/podcd/internal/subprocess"
	"github.com/podcd/podcd/pkg/renderer"
)

// systemdModel stands in for systemd and podman in the apply tests. It keeps what a rollback must get right:
// the unit systemd has loaded, whether the service runs, and which unit and manifest its last start played.
type systemdModel struct {
	unit                       renderer.Unit
	loaded, playedUnit, played []byte
	active                     bool
	showFails                  bool
	fail                       map[string][]int // step: the calls to it, counted from 1, that fail
	calls                      map[string]int
}

// failing counts a call to step and reports whether this one fails.
func (m *systemdModel) failing(step string) bool {
	m.calls[step]++
	return slices.Contains(m.fail[step], m.calls[step])
}

func (m *systemdModel) run(bin string, args []string) (string, error) {
	if bin != "systemctl" || len(args) < 2 {
		return "", nil
	}
	switch args[1] {
	case "show":
		if m.showFails {
			return "", errors.New("Failed to connect to bus")
		}
		if m.active {
			return "active\n", nil
		}
		return "inactive\n", nil
	case "stop":
		m.active = false // a stop cut short has stopped the service all the same
		if m.failing("stop") {
			return "", errors.New("signal: killed")
		}
	case "daemon-reload":
		if m.failing("daemon-reload") {
			return "", errors.New("daemon-reload failed")
		}
		m.loaded, _ = os.ReadFile(m.unit.Path)
	case "start", "restart":
		m.active = false
		if m.failing("start") {
			return "", errors.New("Job for podcd-api.service failed")
		}
		m.playedUnit = m.loaded
		m.played, _ = os.ReadFile(m.unit.ManifestPath)
		m.active = !m.failing("dies") // started, then exited at once
	}
	return "", nil
}

// applyFailing applies a changed version of a running or stopped application with the given steps failing.
func applyFailing(t *testing.T, running bool, fail map[string][]int) (renderer.Unit, *systemdModel, error) {
	t.Helper()
	m := &systemdModel{fail: fail, calls: map[string]int{}}
	r, _ := newRuntime(t, m.run)
	r.stage = func(path string, data []byte, mode os.FileMode) (*atomicfile.Staged, error) {
		if m.failing("stage") {
			return nil, errors.New("no space left on device")
		}
		return atomicfile.Stage(path, data, mode)
	}
	r.commit = func(s *atomicfile.Staged) error {
		if m.failing("commit") {
			return errors.New("rename: input/output error")
		}
		return s.Commit()
	}
	old := writeUnit(t, r, app("api"), true)
	m.unit, m.loaded, m.playedUnit, m.played, m.active = old, old.Content, old.Content, old.Manifest, running
	next := app("api")
	next.UserNS = "keep-id"
	next.SetManifest(append([]byte("# next\n"), old.Manifest...))
	return old, m, r.Apply(context.Background(), next)
}

// requirePrevious checks that the old version is on disk, loaded, and running exactly when it ran before.
func requirePrevious(t *testing.T, old renderer.Unit, m *systemdModel, running bool) {
	t.Helper()
	for path, want := range map[string][]byte{old.Path: old.Content, old.ManifestPath: old.Manifest} {
		if got, _ := os.ReadFile(path); !bytes.Equal(got, want) {
			t.Errorf("%s is not the previous version:\n%s", path, got)
		}
		entries, _ := os.ReadDir(filepath.Dir(path))
		for _, e := range entries {
			if strings.Contains(e.Name(), ".tmp") {
				t.Errorf("a staged file was left behind: %s", e.Name())
			}
		}
	}
	if !bytes.Equal(m.loaded, old.Content) {
		t.Errorf("systemd has a unit loaded that is not the previous one:\n%s", m.loaded)
	}
	if m.active != running {
		t.Errorf("the application runs: %v, want %v", m.active, running)
	}
	if running && (!bytes.Equal(m.playedUnit, old.Content) || !bytes.Equal(m.played, old.Manifest)) {
		t.Errorf("the running version is not the previous one: unit\n%s\nmanifest\n%s", m.playedUnit, m.played)
	}
}

// A failure at any step of an apply over an existing application leaves the previous version on disk, loaded,
// and running if it ran: nothing stopped when the new files cannot be staged, the old version back otherwise.
func TestAFailedApplyLeavesThePreviousVersion(t *testing.T) {
	for _, step := range []struct {
		name string
		fail map[string][]int
		want string
	}{
		{"staging the manifest", map[string][]int{"stage": {1}}, "writing manifest"},
		{"staging the unit", map[string][]int{"stage": {2}}, "writing unit"},
		{"the stop", map[string][]int{"stop": {1}}, "stopping podcd-api.service"},
		{"putting the manifest in place", map[string][]int{"commit": {1}}, "writing manifest"},
		{"putting the unit in place", map[string][]int{"commit": {2}}, "writing unit"},
		{"the reload", map[string][]int{"daemon-reload": {1}}, "daemon-reload failed"},
		{"the new version's start", map[string][]int{"start": {1}}, "starting podcd-api.service"},
	} {
		for _, running := range []bool{true, false} {
			t.Run(strings.ReplaceAll(step.name, " ", "_"), func(t *testing.T) {
				old, m, err := applyFailing(t, running, step.fail)
				if err == nil || !strings.Contains(err.Error(), step.want) || strings.Contains(err.Error(), "putting the previous version back") {
					t.Errorf("running %v: want only %q, got %v", running, step.want, err)
				}
				requirePrevious(t, old, m, running)
				if strings.HasPrefix(step.name, "staging") && m.calls["stop"] != 0 {
					t.Error("the application was stopped although nothing could be staged")
				}
			})
		}
	}
}

func TestAnApplyPutsTheNewVersionInPlace(t *testing.T) {
	old, m, err := applyFailing(t, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(old.ManifestPath); !bytes.HasPrefix(got, []byte("# next\n")) || !bytes.Equal(m.played, got) {
		t.Errorf("the new manifest is not the one running:\n%s", m.played)
	}
	if got, _ := os.ReadFile(old.Path); bytes.Equal(got, old.Content) || !bytes.Equal(m.playedUnit, got) {
		t.Errorf("the new unit is not the one running:\n%s", m.playedUnit)
	}
}

// A state systemctl cannot read counts as running, so the old version is started again.
func TestAnUnreadableStateCountsAsRunning(t *testing.T) {
	m := &systemdModel{fail: map[string][]int{"daemon-reload": {1}}, calls: map[string]int{}, showFails: true}
	r, _ := newRuntime(t, m.run)
	old := writeUnit(t, r, app("api"), true)
	m.unit, m.loaded = old, old.Content
	next := app("api")
	next.UserNS = "keep-id"
	if err := r.Apply(context.Background(), next); err == nil {
		t.Fatal("the apply should fail")
	}
	requirePrevious(t, old, m, true)
}

func TestTwoFailedReloadsStillStartThePreviousVersion(t *testing.T) {
	old, m, err := applyFailing(t, true, map[string][]int{"daemon-reload": {1, 2}})
	if err == nil || strings.Count(err.Error(), "daemon-reload failed") != 2 {
		t.Errorf("want both reload failures reported, got %v", err)
	}
	requirePrevious(t, old, m, true)
}

// When the old files cannot be put back, nothing is started: the pair on disk would be neither version.
func TestAFailedRestoreStartsNothing(t *testing.T) {
	_, m, err := applyFailing(t, true, map[string][]int{"start": {1}, "commit": {3}})
	if err == nil || !strings.Contains(err.Error(), "putting the previous version back: unit:") {
		t.Errorf("want the restore failure reported, got %v", err)
	}
	if m.active || m.calls["start"] != 1 {
		t.Errorf("something was started after a failed restore: active %v, starts %d", m.active, m.calls["start"])
	}
}

func TestAPreviousVersionThatDoesNotComeBackIsReported(t *testing.T) {
	for name, fail := range map[string]map[string][]int{
		"its start fails":   {"start": {1, 2}},
		"it exits at start": {"start": {1}, "dies": {1}},
	} {
		_, m, err := applyFailing(t, true, fail)
		if err == nil || !strings.Contains(err.Error(), "putting the previous version back") {
			t.Errorf("%s: want the old version's failure reported, got %v", name, err)
		}
		if m.active {
			t.Errorf("%s: the model says it runs", name)
		}
	}
}

// An apply cancelled before it starts (the agent stopping) does not start an application that was stopped.
func TestACancelledApplyLeavesAStoppedApplicationStopped(t *testing.T) {
	m := &systemdModel{calls: map[string]int{}}
	r, _ := newRuntime(t, m.run)
	run := r.exec
	r.exec = func(ctx context.Context, c subprocess.Command) (string, error) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return run(ctx, c)
	}
	old := writeUnit(t, r, app("api"), true)
	m.unit, m.loaded = old, old.Content
	next := app("api")
	next.UserNS = "keep-id"
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.Apply(ctx, next); err == nil {
		t.Fatal("a cancelled apply should fail")
	}
	requirePrevious(t, old, m, false)
	if m.calls["start"] != 0 {
		t.Error("a stopped application was started")
	}
}

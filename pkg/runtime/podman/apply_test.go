package podman

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/podcd/podcd/internal/atomicfile"
	"github.com/podcd/podcd/internal/subprocess"
	"github.com/podcd/podcd/pkg/model"
	"github.com/podcd/podcd/pkg/renderer"
	"github.com/podcd/podcd/pkg/runtime"
)

// systemdModel stands in for systemd and podman in the apply tests. It keeps what a rollback must get right:
// the unit systemd has loaded, whether the service runs, which unit and manifest its last start played, and
// the systemd behaviour a rollback can trip over: a start job left pending by a client that was killed (a
// later start joins it, a restart or stop replaces it) and Restart=always after a failed start (a later start
// waits RestartSec for it).
type systemdModel struct {
	unit                       renderer.Unit
	loaded, playedUnit, played []byte
	active                     bool
	showFails                  bool
	fail                       map[string][]int // step: the calls to it, counted from 1, that fail
	calls                      map[string]int

	pending                      bool   // a start job in flight
	pendingOutcome               string // "fails" or "starts": how the pending job ends
	pendingUnit, pendingManifest []byte // what the pending job plays
	autoRestart                  bool   // failed, waiting RestartSec to start again
	restartSecWaits              int    // starts that waited out RestartSec
	downed                       []byte // the manifest kube down took down at the last stop of a live unit
	pulledAfterStops             int    // the stops issued before the last pull
	diesLate                     bool   // the running version exits cleanly after systemd's next answer
	settle                       time.Duration
	nextFails                    bool           // the new version ("# next") never starts
	kill                         map[string]int // step: the call to it, counted from 1, after which podcd is killed
	killed                       chan struct{}  // closed at the kill; the killed apply then blocks forever
}

// cut counts a call to step, done, and kills the apply when it is the one in m.kill: its deferred calls never run.
func (m *systemdModel) cut(step string) {
	m.calls["cut "+step]++
	if m.kill[step] != 0 && m.kill[step] == m.calls["cut "+step] {
		close(m.killed)
		select {}
	}
}

// failing counts a call to step and reports whether this one fails.
func (m *systemdModel) failing(step string) bool {
	m.calls[step]++
	return slices.Contains(m.fail[step], m.calls[step])
}

func (m *systemdModel) run(bin string, args []string) (string, error) {
	if bin == "systemctl" && len(args) > 1 {
		m.cut("before " + args[1])
	}
	out, err := m.answer(bin, args)
	if bin == "systemctl" && len(args) > 1 {
		m.cut(args[1])
	}
	return out, err
}

func (m *systemdModel) answer(bin string, args []string) (string, error) {
	if bin == "podman" && len(args) > 0 {
		switch args[0] {
		case "image": // image exists
			if m.failing("exists") {
				return "", errors.New("exit status 1")
			}
		case "pull":
			m.pulledAfterStops = m.calls["stop-refused"]
			if m.failing("pull") {
				return "", errors.New("initializing source: manifest unknown")
			}
		}
		return "", nil
	}
	if bin != "systemctl" || len(args) < 2 {
		return "", nil
	}
	switch verb := args[1]; verb {
	case "show":
		switch {
		case m.showFails:
			return "", errors.New("Failed to connect to bus")
		case m.active && m.diesLate: // exits with status 0: inactive, and Restart=always does not fire
			m.active, m.diesLate = false, false
			return "active\n", nil
		case m.active:
			return "active\n", nil
		case m.pending || m.autoRestart:
			return "activating\n", nil
		}
		return "inactive\n", nil
	case "stop":
		if m.failing("stop-refused") { // never queued: nothing changes
			return "", errors.New("Failed to stop podcd-api.service: Access denied\nSee system logs for details.")
		}
		if m.active || m.pending || m.autoRestart {
			m.downed, _ = os.ReadFile(m.unit.ManifestPath) // ExecStopPost: kube down on the manifest on disk
		}
		m.active, m.pending, m.autoRestart = false, false, false // a stop cut short has stopped the service all the same
		if m.failing("stop") {
			return "", errors.New("signal: killed")
		}
	case "daemon-reload":
		if m.failing("daemon-reload") {
			return "", errors.New("daemon-reload failed")
		}
		m.loaded, _ = os.ReadFile(m.unit.Path)
	case "start", "restart":
		m.calls["start"]++
		if m.loaded == nil {
			return "", errors.New("Unit podcd-api.service not found.")
		}
		if verb == "start" && m.active {
			return "", nil
		}
		if verb == "start" && m.pending { // joins the job in flight and shares its fate
			m.pending = false
			if m.pendingOutcome == "starts" {
				m.active, m.playedUnit, m.played = true, m.pendingUnit, m.pendingManifest
				return "", nil
			}
			m.autoRestart = true
			return "", errors.New("Job for podcd-api.service failed")
		}
		if verb == "start" && m.autoRestart {
			m.restartSecWaits++
		}
		m.active, m.pending, m.autoRestart = false, false, false
		manifest, _ := os.ReadFile(m.unit.ManifestPath)
		if m.failing("start-cut") { // the client was killed; systemd's job goes on
			m.pending, m.pendingUnit, m.pendingManifest = true, m.loaded, manifest
			return "", errors.New("signal: killed")
		}
		if m.failing("start-fails") || m.nextFails && bytes.HasPrefix(manifest, []byte("# next\n")) {
			m.autoRestart = true
			return "", errors.New("Job for podcd-api.service failed")
		}
		m.playedUnit, m.played = m.loaded, manifest
		m.active = !m.failing("dies") // started, then exited at once
		m.autoRestart = !m.active
		m.diesLate = m.active && m.failing("dies-late")
	}
	return "", nil
}

// applyFailing applies a changed version of a running or stopped application with the given steps failing.
func applyFailing(t *testing.T, running bool, fail map[string][]int) (renderer.Unit, *systemdModel, error) {
	t.Helper()
	return applyFailingWith(t, running, &systemdModel{fail: fail, calls: map[string]int{}})
}

// applyFailingWith is applyFailing with a model set up by the caller.
func applyFailingWith(t *testing.T, running bool, m *systemdModel) (renderer.Unit, *systemdModel, error) {
	t.Helper()
	r, old, next := setUpUpdate(t, running, m)
	return old, m, r.Apply(context.Background(), next)
}

// setUpUpdate returns a runtime on the model, the old version in place, and its changed version.
func setUpUpdate(t *testing.T, running bool, m *systemdModel) (*Runtime, renderer.Unit, model.Application) {
	t.Helper()
	r, _ := newRuntime(t, m.run)
	r.settle = m.settle
	r.stage = func(path string, data []byte, mode os.FileMode) (*atomicfile.Staged, error) {
		if m.failing("stage") {
			return nil, errors.New("no space left on device")
		}
		s, err := atomicfile.Stage(path, data, mode)
		m.cut("stage")
		return s, err
	}
	r.commit = func(s *atomicfile.Staged) error {
		if m.failing("commit") {
			return errors.New("rename: input/output error")
		}
		err := s.Commit()
		m.cut("commit")
		return err
	}
	old := writeUnit(t, r, app("api"), true)
	m.unit, m.loaded, m.playedUnit, m.played, m.active = old, old.Content, old.Content, old.Manifest, running
	next := app("api")
	next.UserNS = "keep-id"
	next.SetManifest(append([]byte("# next\n"), old.Manifest...))
	return r, old, next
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
	if m.pending || !running && m.autoRestart {
		t.Errorf("systemd would still start a version on its own: pending job %v, waiting to restart %v", m.pending, m.autoRestart)
	}
	if m.restartSecWaits > 0 {
		t.Errorf("a start waited out RestartSec %d times", m.restartSecWaits)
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
		{"pulling a missing image", map[string][]int{"exists": {1}, "pull": {1}}, "pulling example.com/api@sha256:aaaa"},
		{"the stop", map[string][]int{"stop": {1}}, "stopping podcd-api.service"},
		{"putting the manifest in place", map[string][]int{"commit": {1}}, "writing manifest"},
		{"putting the unit in place", map[string][]int{"commit": {2}}, "writing unit"},
		{"the reload", map[string][]int{"daemon-reload": {1}}, "daemon-reload failed"},
		{"the new version's start", map[string][]int{"start-fails": {1}}, "starting podcd-api.service"},
	} {
		for _, running := range []bool{true, false} {
			t.Run(strings.ReplaceAll(step.name, " ", "_"), func(t *testing.T) {
				old, m, err := applyFailing(t, running, step.fail)
				if err == nil || !strings.Contains(err.Error(), step.want) || strings.Contains(err.Error(), "restoring the previous version") {
					t.Errorf("running %v: want only %q, got %v", running, step.want, err)
				}
				requirePrevious(t, old, m, running)
				restored := "\nthe previous version runs again"
				if !running {
					restored = "\npodcd restored the previous version, which stays stopped as it was"
				}
				early := strings.HasPrefix(step.name, "staging") || strings.HasPrefix(step.name, "pulling") // before the stop
				if early == strings.HasSuffix(err.Error(), restored) {
					t.Errorf("running %v: the error should end with %q exactly when a rollback ran: %v", running, restored, err)
				}
				if errors.Is(err, runtime.ErrRolledBack) == early {
					t.Errorf("running %v: the error should match ErrRolledBack exactly when a rollback ran: %v", running, err)
				}
				if early && m.calls["stop-refused"] != 0 {
					t.Error("the application was stopped although a step before the stop failed")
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

// An apply of a version that never starts is killed at each step from its stop to the rollback's restart (#63).
// The next pass sees the update cut short, puts the previous version back, and runs it if it ran before.
func TestTheNextApplyUndoesAKilledOne(t *testing.T) {
	for _, kill := range []struct {
		window string
		step   string
		call   int
	}{
		{"between the marker and the stop", "before stop", 1},
		{"the update's stop", "stop", 1},
		{"the update's manifest rename", "commit", 1},
		{"the update's unit rename", "commit", 2},
		{"the update's reload", "daemon-reload", 1},
		{"the new version's start", "restart", 1},
		{"the rollback's stop", "stop", 2},
		{"the rollback's unit staging", "stage", 3},
		{"the rollback's unit rename", "commit", 3},
		{"the rollback's manifest staging", "stage", 4},
		{"the rollback's manifest rename", "commit", 4},
		{"the rollback's reload", "daemon-reload", 2},
		{"the rollback's restart", "restart", 2},
	} {
		for _, running := range []bool{true, false} {
			if kill.call == 2 && kill.step == "restart" && !running {
				continue // nothing to restart
			}
			t.Run(strings.ReplaceAll(kill.window, " ", "_")+map[bool]string{true: "/running", false: "/stopped"}[running], func(t *testing.T) {
				m := &systemdModel{calls: map[string]int{}, nextFails: true, kill: map[string]int{kill.step: kill.call}}
				r, old, next := killedApply(t, running, m)
				state, err := r.Inspect(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				if u, _ := r.rend.Render(next); state.Apps["api"].UnitFileHash == model.HashBytes(u.Content) {
					t.Errorf("running %v: Inspect does not show the update cut short; the planner would leave it as it is", running)
				}
				err = r.Apply(context.Background(), next)
				restored := "\nthe previous version runs again"
				if !running {
					restored = "\npodcd restored the previous version, which stays stopped as it was"
				}
				if err == nil || !strings.HasSuffix(err.Error(), restored) {
					t.Errorf("running %v: want the failed start and %q, got %v", running, restored, err)
				}
				requirePrevious(t, old, m, running)
				if _, err := os.Stat(r.markerPath("api")); !os.IsNotExist(err) {
					t.Errorf("running %v: the marker is still there: %v", running, err)
				}
			})
		}
	}
}

// A restart after an update cut short (the application left Git, pruning off) puts the previous version back as
// Apply does, running or stopped as it was, and the marker goes; one that cannot run it keeps the marker.
func TestARestartUndoesAKilledApply(t *testing.T) {
	for _, running := range []bool{true, false} {
		m := &systemdModel{calls: map[string]int{}, nextFails: true, kill: map[string]int{"restart": 1}}
		r, old, _ := killedApply(t, running, m)
		if err := r.Restart(context.Background(), "api"); err != nil {
			t.Fatalf("running %v: %v", running, err)
		}
		requirePrevious(t, old, m, running)
		if _, err := os.Stat(r.markerPath("api")); !os.IsNotExist(err) {
			t.Errorf("running %v: the marker is still there: %v", running, err)
		}
	}
	m := &systemdModel{calls: map[string]int{}, nextFails: true, kill: map[string]int{"restart": 1}}
	r, _, _ := killedApply(t, true, m)
	m.fail = map[string][]int{"commit": {3}}
	if err := r.Restart(context.Background(), "api"); err == nil {
		t.Error("want the failed restore reported")
	}
	if _, err := os.Stat(r.markerPath("api")); err != nil {
		t.Errorf("the marker is gone after a failed restore: %v", err)
	}
}

// A restart moves a marker it cannot read aside, as Apply does, and says so in a warning: it restarts the unit on
// disk, and without one calls nothing. Moved aside, the application is no update cut short any more.
func TestARestartMovesABadMarkerAside(t *testing.T) {
	for _, withUnit := range []bool{true, false} {
		r, f := newRuntime(t, nil)
		u := writeUnit(t, r, app("api"), true)
		if !withUnit {
			if err := os.Remove(u.Path); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(r.markerPath("api"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := r.Restart(context.Background(), "api")
		if !errors.Is(err, runtime.ErrWarning) || !strings.Contains(err.Error(), "podcd moved it to "+r.markerPath("api")+".bad") {
			t.Errorf("unit %v: want the bad marker reported as a warning, got %v", withUnit, err)
		}
		if got := f.has("systemctl", "restart podcd-api.service"); got != withUnit {
			t.Errorf("unit %v: restarted %v, calls %+v", withUnit, got, f.calls)
		}
		st, err := r.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if cur, ok := st.Apps["api"]; !ok || strings.HasPrefix(cur.UnitFileHash, model.InterruptedUpdate) {
			t.Errorf("unit %v: want api listed, not as an update cut short: %q", withUnit, cur.UnitFileHash)
		}
	}
}

// killedApply sets up an update and runs it until the model kills it, leaving what the kill left.
func killedApply(t *testing.T, running bool, m *systemdModel) (*Runtime, renderer.Unit, model.Application) {
	t.Helper()
	m.killed = make(chan struct{})
	r, old, next := setUpUpdate(t, running, m)
	done := make(chan error, 1)
	go func() { done <- r.Apply(context.Background(), next) }()
	select {
	case <-m.killed:
	case err := <-done:
		t.Fatalf("the apply was not killed: %v", err)
	}
	m.kill = nil
	// The marker holds the manifest's secrets.
	if fi, err := os.Stat(r.markerPath("api")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the marker is not there with mode 0600: %v", err)
	}
	return r, old, next
}

// Killed after the new version started, before the marker went: the next apply puts the new version back in place.
func TestAKillAfterASuccessfulStartEndsWithTheNewVersion(t *testing.T) {
	m := &systemdModel{calls: map[string]int{}, kill: map[string]int{"restart": 1}}
	r, _, next := killedApply(t, true, m)
	if err := r.Apply(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	if !m.active || !bytes.HasPrefix(m.played, []byte("# next\n")) {
		t.Errorf("the new version does not run: active %v, manifest\n%s", m.active, m.played)
	}
	if _, err := os.Stat(r.markerPath("api")); !os.IsNotExist(err) {
		t.Errorf("the marker is still there: %v", err)
	}
}

// The marker stays until a version runs, or the old one is back as it was.
func TestTheMarkerStaysUntilAVersionRuns(t *testing.T) {
	marker := func(r *Runtime) bool { _, err := os.Stat(r.markerPath("api")); return err == nil }
	// Killed after the new manifest's rename; the next apply cannot write the old manifest back (commit 3).
	m := &systemdModel{calls: map[string]int{}, nextFails: true, kill: map[string]int{"commit": 1}}
	r, old, next := killedApply(t, true, m)
	m.fail = map[string][]int{"commit": {3}}
	if err := r.Apply(context.Background(), next); err == nil || errors.Is(err, runtime.ErrRolledBack) || !marker(r) {
		t.Errorf("want the restore failure and the marker kept, got %v, marker %v", err, marker(r))
	}
	if err := r.Apply(context.Background(), next); err == nil || !strings.HasSuffix(err.Error(), "\nthe previous version runs again") {
		t.Errorf("want the previous version back from the kept marker, got %v", err)
	}
	requirePrevious(t, old, m, true)

	// The old version does not start again: the marker stays and the update goes on; the new version running ends it.
	m = &systemdModel{calls: map[string]int{}, kill: map[string]int{"stop": 1}}
	r, _, next = killedApply(t, true, m)
	m.fail = map[string][]int{"start-fails": {1}}
	if err := r.Apply(context.Background(), next); err != nil || marker(r) {
		t.Errorf("want the next version running and the marker gone, got %v, marker %v", err, marker(r))
	}
	// The new version and the rollback fail too: the marker stays, the old version still marked as running, and
	// both failures are reported.
	m = &systemdModel{calls: map[string]int{}, nextFails: true, kill: map[string]int{"stop": 1}}
	r, _, next = killedApply(t, true, m)
	m.fail = map[string][]int{"start-fails": {1, 2, 3}}
	err := r.Apply(context.Background(), next)
	if err == nil || !strings.HasPrefix(err.Error(), "restoring the version that an interrupted update of api replaced: ") || !marker(r) {
		t.Errorf("want the failed recovery reported and the marker kept, got %v, marker %v", err, marker(r))
	}
	if kept, _ := readMarker(r.markerPath("api")); kept == nil || !kept.WasRunning {
		t.Errorf("the kept marker does not say the old version ran: %+v", kept)
	}

	// The same within one apply: a rollback that cannot write a file back, or start the old version again, keeps it.
	for _, fail := range []map[string][]int{
		{"start-fails": {1}, "commit": {3}}, // the rollback's unit rename
		{"start-fails": {1, 2}},             // the old version's start
	} {
		_, m, _ := applyFailing(t, true, fail)
		if info, err := os.Stat(filepath.Join(filepath.Dir(m.unit.ManifestPath), ".api.update")); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%v failing in the rollback: want the marker kept, mode 0600 (it holds the manifest's secrets), got %v, %v", fail, info, err)
		}
	}
}

// A marker this podcd did not write is moved aside, not used and not deleted; the apply goes on and says so.
func TestABadMarkerIsMovedAside(t *testing.T) {
	m := &systemdModel{calls: map[string]int{}}
	r, _, next := setUpUpdate(t, true, m)
	if err := os.WriteFile(r.markerPath("api"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := r.Apply(context.Background(), next)
	if !errors.Is(err, runtime.ErrWarning) || !strings.Contains(err.Error(), "podcd moved it to "+r.markerPath("api")+".bad") {
		t.Errorf("want the bad marker reported as a warning, got %v", err)
	}
	if got, _ := os.ReadFile(r.markerPath("api") + ".bad"); string(got) != "{}" {
		t.Errorf("the bad marker was not kept aside: %q", got)
	}
	if info, err := os.Stat(r.markerPath("api") + ".bad"); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("want the marker moved aside to keep mode 0600, got %v, %v", info, err)
	}
	if !m.active || !bytes.HasPrefix(m.played, []byte("# next\n")) {
		t.Errorf("the apply did not go on: active %v, manifest\n%s", m.active, m.played)
	}
	if err := r.Apply(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.markerPath("api") + ".bad"); !os.IsNotExist(err) {
		t.Errorf("the next successful apply kept the bad marker: %v", err)
	}

	// A failed apply stays a failure, the note joined; the bad marker stays until an apply succeeds.
	m = &systemdModel{fail: map[string][]int{"stage": {1, 2}}, calls: map[string]int{}}
	r, _, next = setUpUpdate(t, true, m)
	if err := os.WriteFile(r.markerPath("api"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.Apply(context.Background(), next); err == nil || errors.Is(err, runtime.ErrWarning) || !strings.Contains(err.Error(), ".bad") {
		t.Errorf("want a failure with the bad marker noted, got %v", err)
	}
	if err := r.Apply(context.Background(), next); err == nil {
		t.Fatal("want the second stage to fail")
	}
	if _, err := os.Stat(r.markerPath("api") + ".bad"); err != nil {
		t.Errorf("a failed apply removed the bad marker: %v", err)
	}
}

// A valid marker whose application has no unit and no container left is listed as podcd's, so a prune removes it.
// A marker set aside or unreadable is listed, but establishes no ownership.
func TestAnOrphanMarkerIsListedAndRemoved(t *testing.T) {
	r, _ := newRuntime(t, nil)
	writeUnit(t, r, app("api"), true) // creates the kube directory
	valid, _ := json.Marshal(previousVersion{Version: markerVersion, Manifest: []byte("kind: Pod\n"), Unit: []byte("[Kube]\n"), HadUnit: true, NewUnit: "x"})
	for path, data := range map[string][]byte{r.markerPath("gone"): valid, r.markerPath("bad") + ".bad": []byte("{}"), r.markerPath("corrupt"): []byte("{}")} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	state, err := r.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := state.Apps["gone"]; !ok || !a.Managed {
		t.Fatalf("the orphan marker of gone is not listed as podcd's: %+v", state.Apps)
	}
	for _, app := range []string{"bad", "corrupt"} {
		if a, ok := state.Apps[app]; !ok || a.Managed || !a.Unverified() {
			t.Fatalf("%s: a marker set aside or unreadable establishes no ownership: %+v", app, a)
		}
	}
	if want := "ownership not verified: no podcd unit file of this configuration mentions it, only update marker " + r.markerPath("corrupt") + ": "; !strings.HasPrefix(state.Apps["corrupt"].WhyNotVerified(), want) ||
		!strings.HasSuffix(state.Apps["corrupt"].WhyNotVerified(), " (podcd restores nothing from it. It may hold the only copy of the previous manifest and its secrets. Fix what stops podcd from reading it, or keep what you still need and delete it)") {
		t.Fatalf("want %q, got %q", want, state.Apps["corrupt"].WhyNotVerified())
	}
	if _, err := os.Stat(r.markerPath("corrupt")); err != nil {
		t.Fatalf("an inspect only reads: the marker that cannot be read stays where it is: %v", err)
	}
	// The message names the file, says podcd recovers nothing from it, and that deleting it loses what it holds.
	if want := "ownership not verified: no podcd unit file of this configuration mentions it, only update marker " + r.markerPath("bad") + ".bad, which podcd moved aside (podcd restores nothing from it. It may hold the only copy of the previous manifest and its secrets. Keep what you still need, then delete it)"; state.Apps["bad"].WhyNotVerified() != want {
		t.Fatalf("want %q, got %q", want, state.Apps["bad"].WhyNotVerified())
	}
	if err := r.Remove(context.Background(), "gone"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.markerPath("gone")); !os.IsNotExist(err) {
		t.Errorf("the marker is still there: %v", err)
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
	_, m, err := applyFailing(t, true, map[string][]int{"start-fails": {1}, "commit": {3}})
	if err == nil || !strings.Contains(err.Error(), "restoring the previous version: unit:") || errors.Is(err, runtime.ErrRolledBack) {
		t.Errorf("want the restore failure reported, not a rollback, got %v", err)
	}
	if m.active || m.calls["start"] != 1 {
		t.Errorf("something was started after a failed restore: active %v, starts %d", m.active, m.calls["start"])
	}
}

func TestAPreviousVersionThatDoesNotComeBackIsReported(t *testing.T) {
	for name, fail := range map[string]map[string][]int{
		"its start fails":   {"start-fails": {1, 2}},
		"it exits at start": {"start-fails": {1}, "dies": {1}},
	} {
		_, m, err := applyFailing(t, true, fail)
		if err == nil || !strings.Contains(err.Error(), "restoring the previous version") {
			t.Errorf("%s: want the old version's failure reported, got %v", name, err)
		}
		if m.active {
			t.Errorf("%s: the model says it runs", name)
		}
	}
}

// A previous version that exits a moment after its restart, while systemd still said active, is reported.
func TestAPreviousVersionThatDiesRightAfterItsStartIsReported(t *testing.T) {
	m := &systemdModel{fail: map[string][]int{"start-fails": {1}, "dies-late": {1}}, calls: map[string]int{}, settle: 300 * time.Millisecond}
	_, m, err := applyFailingWith(t, true, m)
	if err == nil || !strings.Contains(err.Error(), "restoring the previous version: podcd-api.service is inactive after its start") {
		t.Errorf("want the old version's exit reported, got %v", err)
	}
	if m.active {
		t.Error("the model says it runs")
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

// The new version's start was cut short (the agent stopping) while systemd's job for it goes on: the rollback
// does not join that job, whether it would fail or start the new version over the old files.
func TestARollbackDoesNotJoinThePendingStart(t *testing.T) {
	for _, outcome := range []string{"fails", "starts"} {
		for _, running := range []bool{true, false} {
			t.Run(outcome, func(t *testing.T) {
				m := &systemdModel{fail: map[string][]int{"start-cut": {1}}, calls: map[string]int{}, pendingOutcome: outcome}
				old, m, err := applyFailingWith(t, running, m)
				if err == nil || strings.Contains(err.Error(), "restoring the previous version") {
					t.Errorf("running %v: want only the cut start reported, got %v", running, err)
				}
				requirePrevious(t, old, m, running)
				if !bytes.HasPrefix(m.downed, []byte("# next\n")) {
					t.Errorf("running %v: the rollback's stop took down a manifest that is not the new one:\n%s", running, m.downed)
				}
			})
		}
	}
}

// When the rollback's stop is refused, the old version's restart still replaces the pending start of the new one.
func TestARollbackRestartReplacesThePendingStart(t *testing.T) {
	m := &systemdModel{fail: map[string][]int{"start-cut": {1}, "stop-refused": {2}}, calls: map[string]int{}, pendingOutcome: "starts"}
	old, m, err := applyFailingWith(t, true, m)
	if err == nil || strings.Contains(err.Error(), "restoring the previous version") ||
		!strings.HasSuffix(err.Error(), "\nthe previous version runs again (stopping the new version: Failed to stop podcd-api.service: Access denied; See system logs for details.)") {
		t.Errorf("want the old version reported running, with the refused stop as a one-line note, got %v", err)
	}
	requirePrevious(t, old, m, true)
}

// Files an apply killed before its Commit or Discard staged (the manifest's with resolved secrets) go with
// the next apply or the removal of the application.
func TestLeftoverStagedFilesAreSwept(t *testing.T) {
	r, _ := newRuntime(t, nil)
	u := writeUnit(t, r, app("api"), true)
	plant := func() []string {
		var paths []string
		for _, target := range []string{u.Path, u.ManifestPath} {
			p := filepath.Join(filepath.Dir(target), "."+filepath.Base(target)+".tmp12345")
			if err := os.WriteFile(p, []byte("SECRET=1"), 0o600); err != nil {
				t.Fatal(err)
			}
			paths = append(paths, p)
		}
		return paths
	}
	requireGone := func(when string, paths []string) {
		t.Helper()
		for _, p := range paths {
			if _, err := os.Stat(p); !os.IsNotExist(err) {
				t.Errorf("after %s: %s is still there", when, p)
			}
		}
	}
	leftovers := plant()
	if err := r.Apply(context.Background(), app("api")); err != nil {
		t.Fatal(err)
	}
	requireGone("an apply", leftovers)
	leftovers = append(plant(), r.markerPath("api"))
	if err := os.WriteFile(r.markerPath("api"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.Remove(context.Background(), "api"); err != nil {
		t.Fatal(err)
	}
	requireGone("a removal", leftovers)
}

// A manifest without its unit (a first apply killed between its two renames) had nothing running: even when
// systemd cannot be asked, the rollback removes the new unit, starts nothing and says the application is down.
func TestAManifestWithoutAUnitIsNotStarted(t *testing.T) {
	m := &systemdModel{fail: map[string][]int{"start-fails": {1}}, calls: map[string]int{}, showFails: true}
	r, _ := newRuntime(t, m.run)
	old := writeUnit(t, r, app("api"), true)
	if err := os.Remove(old.Path); err != nil {
		t.Fatal(err)
	}
	m.unit = old
	next := app("api")
	next.UserNS = "keep-id"
	err := r.Apply(context.Background(), next)
	if err == nil || !strings.HasSuffix(err.Error(), "\nrestoring the previous version: no runnable version on disk, so api is down") ||
		errors.Is(err, runtime.ErrRolledBack) {
		t.Errorf("want the failed start and api down, no rollback, got %v", err)
	}
	if _, statErr := os.Stat(old.Path); !os.IsNotExist(statErr) {
		t.Errorf("the new unit was left in place: %v", statErr)
	}
	if got, _ := os.ReadFile(old.ManifestPath); !bytes.Equal(got, old.Manifest) {
		t.Errorf("the manifest is not the previous one:\n%s", got)
	}
	if m.active || m.pending || m.autoRestart || m.loaded != nil {
		t.Errorf("something runs or is loaded: active %v pending %v restarting %v loaded %q", m.active, m.pending, m.autoRestart, m.loaded)
	}
}

// An empty manifest is no version that can run: the failed update puts the files back and says the
// application is down, with no rollback to count.
// Running or not, nothing is started again, and no marker is kept as a version to put back.
func TestAnEmptyManifestIsNoRollback(t *testing.T) {
	for _, active := range []bool{false, true} {
		m := &systemdModel{fail: map[string][]int{"start-fails": {1, 2}}, calls: map[string]int{}, active: active}
		r, _ := newRuntime(t, m.run)
		old := writeUnit(t, r, app("api"), true)
		if err := os.WriteFile(old.ManifestPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		m.unit, m.loaded = old, old.Content
		next := app("api")
		next.UserNS = "keep-id"
		err := r.Apply(context.Background(), next)
		if err == nil || !strings.HasSuffix(err.Error(), "\nrestoring the previous version: no runnable version on disk, so api is down") ||
			errors.Is(err, runtime.ErrRolledBack) {
			t.Errorf("active %v: want the failed start and api down, no rollback, got %v", active, err)
		}
		if got, _ := os.ReadFile(old.ManifestPath); len(got) != 0 {
			t.Errorf("active %v: the manifest is not the previous, empty one:\n%s", active, got)
		}
		if m.calls["start"] != 1 {
			t.Errorf("active %v: %d starts, want the new version's only", active, m.calls["start"])
		}
		for _, path := range []string{r.markerPath("api"), r.markerPath("api") + ".bad"} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Errorf("active %v: %s is there: %v", active, path, err)
			}
		}
	}
}

// A rollback with the stop refused and nothing to run again cannot tell whether the new version's job is
// gone, so the refused stop is a restore failure.
func TestARefusedStopWithNothingToRunIsReported(t *testing.T) {
	m := &systemdModel{fail: map[string][]int{"start-cut": {1}, "stop-refused": {2}}, calls: map[string]int{}, pendingOutcome: "starts"}
	_, _, err := applyFailingWith(t, false, m)
	if err == nil || !strings.Contains(err.Error(), "\nrestoring the previous version: stopping the new version: ") {
		t.Errorf("want the refused stop reported as a restore failure, got %v", err)
	}
}

// applyOverLegacy applies a changed version of an application whose unit, under an older file name (and the
// extra ones) too when current is set, names the application's manifest.
func applyOverLegacy(t *testing.T, current bool, m *systemdModel, extra ...string) (renderer.Unit, error) {
	t.Helper()
	r, _ := newRuntime(t, m.run)
	r.commit = func(s *atomicfile.Staged) error {
		if m.failing("commit") {
			return errors.New("rename: input/output error")
		}
		return s.Commit()
	}
	old := writeUnit(t, r, app("api"), true)
	for _, name := range append([]string{"podcd-agent-api.kube"}, extra...) {
		if err := os.WriteFile(filepath.Join(r.unitDir, name), old.Content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if !current {
		if err := os.Remove(old.Path); err != nil {
			t.Fatal(err)
		}
	}
	m.unit, m.loaded, m.playedUnit, m.played = old, old.Content, old.Content, old.Manifest
	next := app("api")
	next.UserNS = "keep-id"
	return old, r.Apply(context.Background(), next)
}

// A unit of the application under an older file name is retired, not put back: the error says so, and the
// manifest the retired unit named is written back whichever step failed after it went.
func TestARetiredUnitIsReportedStopped(t *testing.T) {
	for step, fail := range map[string]map[string][]int{"the start": {"start-fails": {1}}, "the manifest": {"commit": {1}}} {
		m := &systemdModel{fail: fail, calls: map[string]int{}}
		old, err := applyOverLegacy(t, false, m)
		if err == nil || !strings.HasSuffix(err.Error(), "\npodcd removed the previous version's unit, which had an older file name. The application stays stopped until an apply succeeds") {
			t.Errorf("%s failing: want the retired unit reported, got %v", step, err)
		}
		if got, _ := os.ReadFile(old.ManifestPath); !bytes.Equal(got, old.Manifest) {
			t.Errorf("%s failing: the manifest is not the previous one:\n%s", step, got)
		}
	}
}

// A unit under an older file name whose stop is refused is not reported stopped, also after another one was
// retired.
func TestARefusedRetireIsNotReportedStopped(t *testing.T) {
	for refused, extra := range map[int][]string{2: nil, 3: {"podcd-zz-api.kube"}} {
		m := &systemdModel{fail: map[string][]int{"stop-refused": {refused}}, calls: map[string]int{}}
		old, err := applyOverLegacy(t, false, m, extra...)
		if err == nil || !strings.HasSuffix(err.Error(), "\npodcd could not stop and remove the previous version's unit, which has an older file name. It may still run") {
			t.Errorf("stop %d refused: want the refused retire reported, got %v", refused, err)
		}
		if got, _ := os.ReadFile(old.ManifestPath); !bytes.Equal(got, old.Manifest) {
			t.Errorf("stop %d refused: the manifest is not the previous one:\n%s", refused, got)
		}
	}
}

// With a unit under an older file name retired beside the current one, a running application runs again.
func TestARetiredUnitBesideTheCurrentOneRunsAgain(t *testing.T) {
	m := &systemdModel{fail: map[string][]int{"start-fails": {1}}, calls: map[string]int{}, active: true}
	old, err := applyOverLegacy(t, true, m)
	if err == nil || !strings.HasSuffix(err.Error(), "\nthe previous version runs again") {
		t.Errorf("want the old version reported running, got %v", err)
	}
	requirePrevious(t, old, m, true)
}

// A service systemd still runs after its unit file was deleted is not reported stopped as it was: the old
// version cannot come back, and the error says so.
func TestARunningServiceWithoutItsFileIsNotReportedStopped(t *testing.T) {
	m := &systemdModel{fail: map[string][]int{"start-fails": {1}}, calls: map[string]int{}}
	r, _ := newRuntime(t, m.run)
	old := writeUnit(t, r, app("api"), true)
	if err := os.Remove(old.Path); err != nil {
		t.Fatal(err)
	}
	m.unit, m.loaded, m.playedUnit, m.played, m.active = old, old.Content, old.Content, old.Manifest, true
	next := app("api")
	next.UserNS = "keep-id"
	err := r.Apply(context.Background(), next)
	if err == nil || !strings.Contains(err.Error(), "\nrestoring the previous version: ") {
		t.Errorf("want the old version reported not back, got %v", err)
	}
}

// A missing image is pulled before the stop, so the downtime holds no pull.
func TestAMissingImageIsPulledBeforeTheStop(t *testing.T) {
	_, m, err := applyFailing(t, true, map[string][]int{"exists": {1}})
	if err != nil {
		t.Fatal(err)
	}
	if m.calls["pull"] != 1 || m.pulledAfterStops != 0 {
		t.Errorf("pulls %d, after %d stop(s); want one, before any stop", m.calls["pull"], m.pulledAfterStops)
	}
	if !m.active || !bytes.HasPrefix(m.played, []byte("# next\n")) {
		t.Errorf("the new version does not run: active %v, manifest\n%s", m.active, m.played)
	}
}

// A marker is used only if this podcd wrote it whole: each check alone refuses one.
func TestOnlyAWholeMarkerIsRead(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct {
		content string
		ok      bool
	}{
		{`{"version":1,"manifest":"YQ==","unit":"Yg==","hadUnit":true}`, true},
		{`{"version":1,"manifest":"YQ==","hadUnit":false}`, false}, // no unit before: no runnable version
		{`{"version":1,"manifest":"","unit":"Yg==","hadUnit":true}`, false},
		{`{"version":2,"manifest":"YQ==","unit":"Yg==","hadUnit":true}`, false}, // no hash of the unit it writes
		{`{"version":2,"manifest":"YQ==","unit":"Yg==","hadUnit":true,"newUnit":"abc"}`, true},
		{`{"version":3,"manifest":"YQ==","unit":"Yg==","hadUnit":true,"newUnit":"abc"}`, false},
		{`{"version":1,"unit":"Yg==","hadUnit":true}`, false},
		{`{"version":1,"manifest":"YQ==","hadUnit":true}`, false},
		{`{}`, false},
		{`not json`, false},
	} {
		path := filepath.Join(dir, ".api.update")
		if err := os.WriteFile(path, []byte(c.content), 0o600); err != nil {
			t.Fatal(err)
		}
		if old, err := readMarker(path); (err == nil) != c.ok || c.ok && old == nil {
			t.Errorf("%s: %+v, %v; want read %v", c.content, old, err, c.ok)
		}
	}
	if old, err := readMarker(filepath.Join(dir, "missing")); old != nil || err != nil {
		t.Errorf("no marker: %+v, %v", old, err)
	}
}

// A marker is read against the unit on disk: the unit it replaced or the one it wrote. Any other is a recovery
// conflict, its marker kept. One of version 1 knows only the unit it replaced.
func TestInspectRefusesAMarkerThatMatchesNeitherUnit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		marker   func(onDisk []byte) previousVersion
		conflict bool
	}{
		{"replaced", func(u []byte) previousVersion { return previousVersion{Version: 2, Unit: u, NewUnit: "x"} }, false},
		{"wrote", func(u []byte) previousVersion {
			return previousVersion{Version: 2, Unit: []byte("[Kube]\n"), NewUnit: model.HashBytes(u)}
		}, false},
		{"neither", func([]byte) previousVersion {
			return previousVersion{Version: 2, Unit: []byte("[Kube]\n"), NewUnit: "x"}
		}, true},
		{"v1 replaced", func(u []byte) previousVersion { return previousVersion{Version: 1, Unit: u} }, false},
		{"v1 other", func([]byte) previousVersion { return previousVersion{Version: 1, Unit: []byte("[Kube]\n")} }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := newRuntime(t, nil)
			u := writeUnit(t, r, app("api"), true)
			onDisk, err := os.ReadFile(u.Path)
			if err != nil {
				t.Fatal(err)
			}
			m := tc.marker(onDisk)
			m.Manifest, m.HadUnit, m.WasRunning = []byte("kind: Pod\n"), true, true
			data, _ := json.Marshal(m)
			if err := os.WriteFile(r.markerPath("api"), data, 0o600); err != nil {
				t.Fatal(err)
			}
			st, err := r.Inspect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(st.Apps["api"].Conflict, "recovery conflict"); got != tc.conflict {
				t.Fatalf("recovery conflict %v, want %v: %+v", got, tc.conflict, st.Apps["api"].Conflict)
			}
			if _, err := os.Stat(r.markerPath("api")); err != nil {
				t.Fatalf("the marker is gone: %v", err)
			}
		})
	}
}

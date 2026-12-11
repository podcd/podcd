// Package podman runs pods as rootless Podman under systemd --user, via Quadlet .kube units.
// The agent writes units and asks systemd to run them; it only queries podman.
package podman

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/podcd/podcd/internal/atomicfile"
	"github.com/podcd/podcd/internal/subprocess"
	"github.com/podcd/podcd/pkg/config"
	"github.com/podcd/podcd/pkg/model"
	"github.com/podcd/podcd/pkg/renderer"
	"github.com/podcd/podcd/pkg/runtime"
)

// nothingBack follows a marker podcd cannot use: deleting it is the operator's step, and loses what it holds.
const nothingBack = " (podcd restores nothing from it. It may hold the only copy of the previous manifest and its secrets. "

// notThisConfig ends what Inspect says of containers no unit of this configuration names: nothing here tells whose
// they are, so no removal is suggested.
const notThisConfig = " (they may belong to another podcd configuration. Find the one that owns them before you remove anything)"

// WaitHealthy polling, and restartWindow: a container restarted and started less than this ago is restarting,
// not healthy (the restart count is cumulative). Variables so tests can shorten them.
var (
	waitRetries   = 15
	waitInterval  = 2 * time.Second
	restartWindow = 30 * time.Second
)

// Options configures a Runtime.
type Options struct {
	UnitDir string
	// KubeDir holds played manifests, which may contain resolved secrets.
	KubeDir string

	// PodmanBin and SystemctlBin default to the names on PATH.
	PodmanBin    string
	SystemctlBin string

	// Timeout bounds any single podman or systemctl invocation.
	Timeout time.Duration
}

// Runtime is the rootless Podman + Quadlet + systemd --user implementation.
type Runtime struct {
	unitDir string

	podman     string
	systemctl  string
	journalctl string
	timeout    time.Duration

	rend *renderer.Renderer

	// exec runs every podman, systemctl and journalctl call; tests replace it.
	exec func(context.Context, subprocess.Command) (string, error)
	// stage and commit write an application's files; tests replace them to fail a step.
	stage  func(path string, data []byte, mode os.FileMode) (*atomicfile.Staged, error)
	commit func(*atomicfile.Staged) error
	// settle is how long a rollback watches the previous version after its restart before it reports it running,
	// and how long WaitHealthy waits before its first verdict: a version that exits on start runs at first.
	settle time.Duration
}

// New returns a Podman runtime writing units into opts.UnitDir.
func New(opts Options) *Runtime {
	r := &Runtime{
		unitDir:    opts.UnitDir,
		podman:     cmp.Or(opts.PodmanBin, "podman"),
		systemctl:  cmp.Or(opts.SystemctlBin, "systemctl"),
		journalctl: "journalctl",
		timeout:    cmp.Or(opts.Timeout, 2*time.Minute),
		exec:       subprocess.Run,
		stage:      atomicfile.Stage,
		commit:     (*atomicfile.Staged).Commit,
		settle:     2 * time.Second,
	}
	r.rend = &renderer.Renderer{UnitDir: opts.UnitDir, KubeDir: opts.KubeDir}
	return r
}

// Renderer is what this runtime writes with, so the planner compares the same bytes.
func (r *Runtime) Renderer() *renderer.Renderer { return r.rend }

// Name implements runtime.Runtime.
func (r *Runtime) Name() string { return "podman" }

// Available reports whether this host can run rootless Podman under systemd.
func (r *Runtime) Available(ctx context.Context) (bool, string) {
	if _, err := exec.LookPath(r.podman); err != nil {
		return false, fmt.Sprintf("podman is not installed (%v)", err)
	}
	if _, err := exec.LookPath(r.systemctl); err != nil {
		return false, fmt.Sprintf("systemctl is not installed (%v)", err)
	}
	if _, err := r.systemctlRun(ctx, "is-system-running"); err != nil {
		// Non-zero for "degraded" and "starting" too; only no user manager is fatal.
		if !strings.Contains(err.Error(), "degraded") && !strings.Contains(err.Error(), "starting") {
			return false, "no systemd user manager: " + err.Error()
		}
	}
	if !r.quadletPresent(ctx) {
		return false, "the Quadlet generator is missing. podcd needs podman 4.4 or later with Quadlet"
	}
	return true, ""
}

// quadletPresent reports whether the host's podman has Quadlet.
// A containerized agent (CONTAINER_HOST set) cannot see the host's generator
// It asks the host's podman for its version: Quadlet ships with 4.4+.
func (r *Runtime) quadletPresent(ctx context.Context) bool {
	if os.Getenv("CONTAINER_HOST") == "" {
		return quadletGeneratorPresent()
	}
	out, err := r.run(ctx, r.podman, "version", "--format", "{{.Server.Version}}")
	var major, minor int
	if _, scanErr := fmt.Sscanf(strings.TrimSpace(out), "%d.%d", &major, &minor); err != nil || scanErr != nil {
		return false
	}
	return major > 4 || major == 4 && minor >= 4
}

// Inspect reads the real state of the host: the unit files on disk, what systemd thinks of them, and what Podman actually has running.
func (r *Runtime) Inspect(ctx context.Context) (model.ActualState, error) {
	state := model.ActualState{Runtime: r.Name(), Apps: map[string]model.ActualApp{}}

	entries, err := os.ReadDir(r.unitDir)
	if err != nil && !os.IsNotExist(err) {
		return state, fmt.Errorf("reading unit directory %s: %w", r.unitDir, err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name, ok := renderer.AppFromFileName(e.Name())
		if !ok {
			continue // not ours, by name
		}
		path := filepath.Join(r.unitDir, e.Name())
		content, err := os.ReadFile(path)
		if err != nil {
			return state, fmt.Errorf("reading %s: %w", path, err)
		}
		m := renderer.ParseMarkers(content)
		if m.App != "" {
			name = m.App
		}
		if prev, ok := state.Apps[name]; ok {
			// One file's header names an app another file is named after; don't guess which systemd picked. The
			// networks of both count.
			prev.Conflict = fmt.Sprintf("two unit files: %s and %s. Remove one", prev.UnitFile, path)
			prev.UnitContent = slices.Concat(prev.UnitContent, []byte("\n"), content)
			state.Apps[name] = prev
			continue
		}
		cur := model.ActualApp{
			Name:         name,
			Managed:      m.Managed,
			UnitFile:     path,
			UnitFileHash: model.HashBytes(content),
			UnitContent:  content,
			SpecHash:     m.SpecHash,
			UnitName:     renderer.ServiceNameOfFile(e.Name()),
			UnitState:    model.UnitUnknown,
		}
		// An edited or deleted manifest needs a re-apply even if the unit's bytes match.
		if m.Managed {
			if manifestPath := yamlPathOf(content); manifestPath != "" {
				data, err := os.ReadFile(manifestPath)
				if err != nil || model.HashBytes(data) != m.ManifestHash {
					cur.UnitFileHash = "manifest-drift:" + cur.UnitFileHash
				}
				cur.ManifestContent = data
			}
		}
		// An update cut short: the next apply puts the previous version back first. Under a foreign unit it is
		// only reported: nothing touches a foreign unit.
		if _, err := os.Stat(r.markerPath(name)); err == nil {
			cur.UnitFileHash = model.InterruptedUpdate + cur.UnitFileHash
			if old, err := readMarker(r.markerPath(name)); err == nil && old != nil {
				cur.PreviousUnit = old.Unit
				// A unit neither the update replaced nor wrote: which version the marker stands for is unknown.
				if !bytes.Equal(content, old.Unit) && (old.NewUnit == "" || model.HashBytes(content) != old.NewUnit) {
					cur.Conflict = fmt.Sprintf("recovery conflict: update marker %s matches neither the unit it replaced nor the one it wrote. "+
						"Remove the marker, or restore the unit by hand", r.markerPath(name))
				}
			}
		}
		state.Apps[name] = cur
	}

	// Labelled containers without a unit (half-removed app, unit deleted by hand, another podcd's) are reported, but
	// labels name no podcd instance: they establish no ownership.
	containers, err := r.listContainers(ctx, "")
	if err != nil {
		return state, err
	}
	for app, all := range containers {
		cur, ok := state.Apps[app]
		if !ok {
			cur = model.ActualApp{Name: app, UnitName: renderer.ServiceName(app), UnitState: model.UnitMissing}
		}
		if cur.UnitFile == "" {
			cur.Leftovers = append(cur.Leftovers, fmt.Sprintf("containers %s of pod %s"+notThisConfig, containerNames(all), app))
		}
		// One container stands for the workload in the reporting fields.
		if c := workload(all); len(c) > 0 {
			cur.ContainerID = c[0].id
			cur.ContainerImage = c[0].image
			cur.ContainerState = c[0].state
			for _, w := range c {
				cur.Containers = append(cur.Containers, model.ContainerStatus{
					Name: w.name, State: w.state, Health: w.health, Restarts: w.restarts,
				})
			}
		}
		state.Apps[app] = cur
	}
	// A marker without a unit: an update cut short. Only a valid one establishes ownership, so a prune removes it and
	// its secrets. One moved aside is no update cut short: nothing of it goes back, and it establishes nothing.
	if pattern := r.markerPath("*"); pattern != "" {
		markers, _ := filepath.Glob(pattern)
		bad, _ := filepath.Glob(pattern + ".bad")
		for _, path := range append(markers, bad...) {
			app := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "."), ".bad"), ".update")
			cur, ok := state.Apps[app]
			if cur.UnitFile != "" {
				continue
			}
			if !ok {
				cur = model.ActualApp{Name: app, UnitName: renderer.ServiceName(app), UnitState: model.UnitMissing}
			}
			if strings.HasSuffix(path, ".bad") {
				cur.Leftovers = append(cur.Leftovers, fmt.Sprintf("update marker %s, which podcd moved aside"+nothingBack+"Keep what you still need, then delete it)", path))
			} else {
				// Inspect only reads: podcd plan and status run it too, without the reconcile lock. A marker that cannot
				// be read stays where it is, and the message names it.
				cur.UnitFileHash = model.InterruptedUpdate
				old, err := readMarker(path)
				if err == nil && old != nil {
					cur.Managed, cur.PreviousUnit = true, old.Unit
				} else {
					cur.Leftovers = append(cur.Leftovers, fmt.Sprintf("%v"+nothingBack+"Fix what stops podcd from reading it, or keep what you still need and delete it)", cmp.Or(err, errors.New("update marker "+path))))
				}
			}
			state.Apps[app] = cur
		}
	}

	runtime.CheckOwnership(state)
	if err := r.fillUnitStates(ctx, state); err != nil {
		return state, err
	}
	if err := r.inspectNetworks(ctx, &state); err != nil {
		return state, err
	}
	return state, nil
}

type containerInfo struct {
	id       string
	name     string
	image    string
	state    string // running, exited, created, paused
	exitCode int
	health   string // healthcheck verdict, empty without a check
	restarts int
	started  time.Time // zero when podman does not tell
	infra    bool
}

// healthFromStatus: "Up 2 minutes (healthy)" -> "healthy".
func healthFromStatus(status string) string {
	for _, v := range []string{"healthy", "unhealthy", "starting"} {
		if strings.Contains(status, "("+v+")") {
			return v
		}
	}
	return ""
}

// listContainers returns every podcd-labelled container (infra included), grouped by app; app narrows it to one.
func (r *Runtime) listContainers(ctx context.Context, app string) (map[string][]containerInfo, error) {
	args := []string{"ps", "--all", "--filter", "label=" + config.LabelManaged + "=true"}
	if app != "" {
		args = append(args, "--filter", "label="+config.LabelApp+"="+app)
	}
	out, err := r.podmanRun(ctx, append(args, "--format", "json")...)
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}
	var raw []struct {
		ID       string            `json:"Id"`
		Names    []string          `json:"Names"`
		Image    string            `json:"Image"`
		State    string            `json:"State"`
		Status   string            `json:"Status"`
		ExitCode int               `json:"ExitCode"`
		Restarts int               `json:"Restarts"`
		Started  int64             `json:"StartedAt"`
		IsInfra  bool              `json:"IsInfra"`
		Labels   map[string]string `json:"Labels"`
	}
	trimmed := strings.TrimSpace(out)
	if trimmed == "" || trimmed == "null" {
		return map[string][]containerInfo{}, nil
	}
	if err := json.Unmarshal([]byte(trimmed), &raw); err != nil {
		return nil, fmt.Errorf("parsing podman ps output: %w", err)
	}
	result := make(map[string][]containerInfo, len(raw))
	for _, c := range raw {
		app := c.Labels[config.LabelApp]
		if app == "" {
			continue
		}
		id := c.ID
		if len(id) > 12 {
			id = id[:12]
		}
		var name string
		if len(c.Names) > 0 {
			name = c.Names[0]
		}
		info := containerInfo{
			id: id, name: name, image: c.Image, state: c.State, exitCode: c.ExitCode,
			health: healthFromStatus(c.Status), restarts: c.Restarts, infra: c.IsInfra,
		}
		if c.Started > 0 {
			info.started = time.Unix(c.Started, 0)
		}
		result[app] = append(result[app], info)
	}
	for app := range result {
		slices.SortFunc(result[app], func(a, b containerInfo) int { return strings.Compare(a.name, b.name) })
	}
	return result, nil
}

// containerNames lists the containers by name, for a message.
func containerNames(containers []containerInfo) string {
	names := make([]string, 0, len(containers))
	for _, c := range containers {
		names = append(names, c.name)
	}
	return strings.Join(names, ", ")
}

// workload drops infra containers.
func workload(containers []containerInfo) []containerInfo {
	var out []containerInfo
	for _, c := range containers {
		if !c.infra {
			out = append(out, c)
		}
	}
	return out
}

// fillUnitStates asks systemd about every unit in one call.
func (r *Runtime) fillUnitStates(ctx context.Context, state model.ActualState) error {
	names := state.Names()
	if len(names) == 0 {
		return nil
	}
	args := []string{"show", "--property=Id", "--property=ActiveState", "--property=SubState", "--property=LoadState", "--property=NRestarts"}
	for _, n := range names {
		args = append(args, renderer.ServiceName(n))
	}
	out, err := r.systemctlRun(ctx, args...)
	if err != nil {
		return fmt.Errorf("querying systemd: %w", err)
	}
	byUnit := parseShowBlocks(out)
	for _, n := range names {
		app := state.Apps[n]
		props, ok := byUnit[renderer.ServiceName(n)]
		if !ok {
			app.UnitState = model.UnitMissing
			state.Apps[n] = app
			continue
		}
		app.SubState = props["SubState"]
		app.UnitState = unitStateOf(props)
		app.UnitRestarts, _ = strconv.Atoi(props["NRestarts"])
		state.Apps[n] = app
	}
	return nil
}

// unitStateOf maps one `systemctl show` block to podcd's own words for it.
func unitStateOf(props map[string]string) model.UnitState {
	switch {
	case props == nil:
		return model.UnitMissing
	case props["LoadState"] == "not-found":
		return model.UnitMissing
	case props["ActiveState"] == "active":
		return model.UnitActive
	case props["ActiveState"] == "activating" && (strings.HasPrefix(props["SubState"], "auto-restart") || restarted(props)),
		props["ActiveState"] == "deactivating" && restarted(props):
		// auto-restart(-queued): failed, restart pending. A start after an automatic restart is the loop's next try,
		// a stop the end of the last one.
		return model.UnitRestarting
	case props["ActiveState"] == "activating":
		return model.UnitActivating
	case props["ActiveState"] == "failed":
		return model.UnitFailed
	case props["ActiveState"] == "inactive":
		return model.UnitInactive
	case props["ActiveState"] == "":
		return model.UnitUnknown
	default:
		// deactivating, reloading, or a systemd state podcd does not know.
		return model.UnitState(props["ActiveState"])
	}
}

// restarted: systemd restarted the unit on its own since its last manual start.
func restarted(props map[string]string) bool {
	n, _ := strconv.Atoi(props["NRestarts"])
	return n > 0
}

// parseShowBlocks splits `systemctl show` output into one property map per unit.
func parseShowBlocks(out string) map[string]map[string]string {
	result := map[string]map[string]string{}
	current := map[string]string{}
	flush := func() {
		if id := current["Id"]; id != "" {
			result[id] = current
		}
		current = map[string]string{}
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		current[k] = v
	}
	flush()
	return result
}

// Apply writes the unit for one application and (re)starts it.
//
// Both files are staged beside their targets and missing images pulled first, so a full disk, an unwritable
// folder or an image that cannot be pulled fails before anything stops. Quadlet's stop runs kube down on the manifest on disk, so the old version is stopped
// before its manifest is replaced: what it played is taken down, its Secrets in podman's store included.
// Applications that share a fixed host port cannot run side by side, so stop-and-replace is the update;
// the downtime is the stop and the start. From the stop on, a failure at any step, the new version's start
// included, puts the old files back and starts the old version again if it was running. Until it returns, a
// marker beside the manifest holds the old version, so the next apply undoes one that was killed.
func (r *Runtime) Apply(ctx context.Context, app model.Application) (err error) {
	unit, err := r.rend.Render(app)
	if err != nil {
		return err
	}
	// A killed apply leaves its staged files behind, the manifest's with resolved secrets; the reconcile lock
	// keeps any other apply of this application away.
	_ = atomicfile.Sweep(unit.ManifestPath)
	_ = atomicfile.Sweep(unit.Path)
	marker := r.markerPath(app.Name)
	_ = atomicfile.Sweep(marker)
	// A marker left behind: an apply was killed between its stop and its end. Its version goes back first.
	// A marker moved aside as bad by an earlier apply: nothing to keep once one succeeds. Runs last: an apply that
	// moves one aside returns a warning, so that one stays.
	defer func() {
		if err == nil && marker != "" {
			_ = removeIfExists(marker + ".bad")
		}
	}()
	wasRunning := false // the marker's version ran before an update cut short, and is not running again yet
	switch old, readErr := readMarker(marker); {
	case readErr != nil:
		// Reported once the apply is done.
		note, mvErr := setAside(marker, readErr)
		if mvErr != nil {
			return mvErr
		}
		defer func() {
			if err == nil {
				err = warning{note}
			} else {
				err = errors.Join(err, note)
			}
		}()
	case old != nil:
		switch _, restoreErr := r.restore(context.WithoutCancel(ctx), unit, *old, replacedFiles{manifest: true, unit: true}); {
		case restoreErr == nil: // back as it was
			if err := atomicfile.Remove(marker); err != nil {
				return recovery{fmt.Errorf("restoring the version that an interrupted update of %s replaced: %w", app.Name, err)}
			}
		case !r.onDisk(unit, *old):
			return recovery{fmt.Errorf("restoring the version that an interrupted update of %s replaced: %w", app.Name, restoreErr)}
		default:
			// Its files are back but it did not run again: the marker stays until a version runs, and the update
			// goes on, so a version that cannot start does not block the next.
			wasRunning = old.WasRunning
			defer func() {
				if err != nil {
					err = recovery{fmt.Errorf("restoring the version that an interrupted update of %s replaced: %w\n%w", app.Name, restoreErr, err)}
				}
			}()
		}
	}
	// Manifest may contain resolved secrets: readable by the agent user only.
	newManifest, err := r.stage(unit.ManifestPath, unit.Manifest, 0o600)
	if err != nil {
		return fmt.Errorf("writing manifest for %s: %w", app.Name, err)
	}
	defer newManifest.Discard()
	newUnit, err := r.stage(unit.Path, unit.Content, 0o644)
	if err != nil {
		return fmt.Errorf("writing unit for %s: %w", app.Name, err)
	}
	defer newUnit.Discard()
	// Missing images are pulled before the stop: a pull that fails, or would run past the start's timeout,
	// leaves the running version alone. kube play then pulls only what it pulls again anyway (:latest).
	for _, image := range app.ImageList() {
		if _, err := r.podmanRun(ctx, "image", "exists", image); err == nil {
			continue
		}
		if _, err := r.podmanRun(ctx, "pull", "--quiet", image); err != nil {
			return fmt.Errorf("pulling %s for %s: %w", image, app.Name, err)
		}
	}

	var replaced replacedFiles
	retiring, retired := false, false // a unit of this application under an older file name: being retired, or stopped and removed
	if oldManifest, readErr := os.ReadFile(unit.ManifestPath); readErr == nil {
		oldUnit, unitErr := os.ReadFile(unit.Path)
		// A state systemd does not give counts as running when the unit file is there: starting a stopped
		// application is a smaller harm than leaving a running one down. A service that runs counts even with its
		// unit file deleted: it cannot come back, and the error says so. A cancelled read is no answer, so the
		// state is read with an uncancelled context.
		// No unit, or an empty manifest: no version on disk can run again. Its files go back, nothing is started, and
		// no marker keeps it as a version to put back.
		runnable := unitErr == nil && len(oldManifest) > 0
		state, stateErr := r.activeState(context.WithoutCancel(ctx), unit.ServiceName)
		old := previousVersion{Version: markerVersion, Manifest: oldManifest, Unit: oldUnit, HadUnit: unitErr == nil, NewUnit: model.HashBytes(unit.Content),
			WasRunning: runnable && (wasRunning || slices.Contains([]string{"active", "activating", "reloading"}, state) || stateErr != nil)}
		if runnable {
			data, _ := json.Marshal(old)                                  // plain bytes and bools: cannot fail
			if err := atomicfile.Write(marker, data, 0o600); err != nil { // the manifest's secrets
				return fmt.Errorf("writing %s: %w", marker, err)
			}
		}
		// Runs after the rollback below.
		restored := false
		defer func() {
			if newRuns, oldBack := err == nil, restored; runnable && (newRuns || oldBack) {
				if rmErr := atomicfile.Remove(marker); rmErr != nil {
					err = errors.Join(err, rmErr)
				}
			}
		}()
		// Set before the stop: a stop that fails or is cut short has stopped the application all the same.
		defer func() {
			if err == nil {
				return
			}
			// On a line of its own: the error may end with the journal's tail.
			note, restoreErr := r.restore(context.WithoutCancel(ctx), unit, old, replaced)
			restored = restoreErr == nil
			switch {
			case restoreErr != nil && runnable:
				err = fmt.Errorf("%w\nrestoring the previous version: %w", err, restoreErr)
			case old.WasRunning:
				err = rolledBack{fmt.Errorf("%w\nthe previous version runs again%s", err, note)}
			case retired:
				// shortcut: a unit under an older file name, retired below, is not put back; such an
				// application stays stopped until an apply succeeds.
				err = fmt.Errorf("%w\npodcd removed the previous version's unit, which had an older file name. The application stays stopped until an apply succeeds", err)
			case retiring:
				err = fmt.Errorf("%w\npodcd could not stop and remove the previous version's unit, which has an older file name. It may still run", err)
			case !runnable:
				// kube play --replace took down whatever ran. No rollback: nothing to protect.
				err = fmt.Errorf("%w\nrestoring the previous version: no runnable version on disk, so %s is down", errors.Join(err, restoreErr), app.Name)
			default:
				err = rolledBack{fmt.Errorf("%w\npodcd restored the previous version, which stays stopped as it was", err)} // a note comes only with a restart
			}
		}()
		if _, err := r.systemctlRun(ctx, "stop", unit.ServiceName); err != nil && !unitUnknown(err) {
			return fmt.Errorf("stopping %s: %w", unit.ServiceName, err)
		}
	}

	// Retire units for this app under another file name (older podcd).
	for _, stale := range r.unitFilesFor(app.Name) {
		if stale == unit.Path {
			continue
		}
		// stopUnitFile deletes the manifest the old unit names, normally this application's: the rollback
		// writes it back.
		retiring, retired, replaced.manifest = true, false, true // retired tells of the last one only
		if err := r.stopUnitFile(ctx, stale); err != nil {
			return err
		}
		retired = true
	}

	// Two renames are not atomic together; the unit records the manifest's hash, so the planner sees a
	// half-replaced pair as drift, and a failure here puts the old pair back.
	if err := r.commit(newManifest); err != nil {
		return fmt.Errorf("writing manifest for %s: %w", app.Name, err)
	}
	replaced.manifest = true
	if err := r.commit(newUnit); err != nil {
		return fmt.Errorf("writing unit for %s: %w", app.Name, err)
	}
	replaced.unit = true

	if err := r.daemonReload(ctx); err != nil {
		return err
	}
	if _, err := r.systemctlRun(ctx, "restart", unit.ServiceName); err != nil {
		return fmt.Errorf("starting %s: %w%s", unit.ServiceName, err, r.diagnose(ctx, app.Name))
	}
	return nil
}

// activeState reads systemd's ActiveState of the service: inactive for a unit systemd does not know.
func (r *Runtime) activeState(ctx context.Context, service string) (string, error) {
	out, err := r.systemctlRun(ctx, "show", "--property=ActiveState", "--value", service)
	return strings.TrimSpace(out), err
}

// settledState reads the service's state until it has stayed active (or reloading) for r.settle, and returns
// the first other state it sees: a version that exits right after its start shows as active at first.
func (r *Runtime) settledState(ctx context.Context, service string) (string, error) {
	deadline := time.Now().Add(r.settle)
	for {
		state, err := r.activeState(ctx, service)
		if err != nil || !slices.Contains([]string{"active", "reloading"}, state) || !time.Now().Before(deadline) {
			return state, err
		}
		time.Sleep(min(250*time.Millisecond, time.Until(deadline)))
	}
}

// previousVersion is what an apply found on disk and running before it stopped the application.
// It is also the update marker: on disk from the stop until the apply returns, so a killed apply is undone. Only a
// runnable version is one. The marker goes only when the previous version is back as it was, running or stopped
// (Apply, Restart), or a newer version of Git's runs (Apply); Remove deletes it with the application, and one that
// cannot be read is moved aside (setAside). Every other end keeps it.
type previousVersion struct {
	Version    int    `json:"version"`
	Manifest   []byte `json:"manifest"`
	Unit       []byte `json:"unit"`
	HadUnit    bool   `json:"hadUnit"`
	WasRunning bool   `json:"wasRunning"`
	// NewUnit is the hash of the unit the update writes; version 1 markers lack it.
	NewUnit string `json:"newUnit,omitempty"`
}

const markerVersion = 2

// readMarker returns the update marker at path; nil without one.
func readMarker(path string) (*previousVersion, error) {
	data, err := os.ReadFile(path)
	if path == "" || os.IsNotExist(err) {
		return nil, nil
	}
	var old previousVersion
	if err == nil {
		err = json.Unmarshal(data, &old)
	}
	switch {
	case err != nil:
	case old.Version != 1 && old.Version != markerVersion || old.Version == markerVersion && old.NewUnit == "" || old.HadUnit && len(old.Unit) == 0:
		err = errors.New("this podcd version did not write it")
	case !old.HadUnit || len(old.Manifest) == 0:
		err = errors.New("no runnable version to restore")
	}
	if err != nil {
		return nil, fmt.Errorf("update marker %s: %w", path, err)
	}
	return &old, nil
}

// setAside moves a marker that cannot be read aside, not deleted: it may hold the only copy of the old files. The
// note says so.
func setAside(marker string, readErr error) (note, err error) {
	if err := os.Rename(marker, marker+".bad"); err != nil {
		return nil, fmt.Errorf("%w; moving it aside: %w", readErr, err)
	}
	return fmt.Errorf("%w. podcd moved it to %s.bad and does not restore its version", readErr, marker), nil
}

// onDisk reports whether the old version's files are in place.
func (r *Runtime) onDisk(unit renderer.Unit, old previousVersion) bool {
	manifest, err := os.ReadFile(unit.ManifestPath)
	if err != nil || !bytes.Equal(manifest, old.Manifest) {
		return false
	}
	content, err := os.ReadFile(unit.Path)
	if old.HadUnit {
		return err == nil && bytes.Equal(content, old.Unit)
	}
	return os.IsNotExist(err)
}

// markerPath is the update marker of an application, beside its manifest.
func (r *Runtime) markerPath(app string) string {
	manifest := r.rend.ManifestPath(app)
	if manifest == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(manifest), "."+app+".update")
}

// rolledBack is an apply's error once the previous version is back as it was.
type rolledBack struct{ error }

func (e rolledBack) Is(target error) bool { return target == runtime.ErrRolledBack }
func (e rolledBack) Unwrap() error        { return e.error }

// recovery is the error of an apply or restart that could not put back the version an interrupted update replaced.
type recovery struct{ error }

func (e recovery) Is(target error) bool { return target == runtime.ErrRecovery }
func (e recovery) Unwrap() error        { return e.error }

// warning is a successful apply's note.
type warning struct{ error }

func (e warning) Is(target error) bool { return target == runtime.ErrWarning }

// replacedFiles are the files an apply has put in place so far.
type replacedFiles struct{ manifest, unit bool }

// restore puts back the files an apply replaced and the old version's state.
//
// Once the unit was replaced, the apply's restart may have run, and its start job may still be pending, running
// or waiting to restart (Restart=always). So restore first stops the service with the new files still on disk:
// the job ends, and kube down takes down what the new version played. Then it puts the unit back (or removes
// it), then the manifest, reloads, and restarts the old version if it was running; a restart, unlike a start,
// is never folded into a start job the stop could not end. It requires the old version active afterwards, and
// still active r.settle later, when systemd tells its state.
// Before the unit was replaced nothing new ran, so a start suffices. It does not start anything when a file
// could not be put back: the pair on disk would be neither version. When the reload fails, the restart plays
// whatever unit systemd still has loaded with the old manifest, as systemd's own restart would.
//
// A stop that failed is no failure of the restore when the old version runs again afterwards (the restart
// replaced whatever job the stop left); it comes back as a note for the error's last line.
func (r *Runtime) restore(ctx context.Context, unit renderer.Unit, old previousVersion, replaced replacedFiles) (note string, err error) {
	put := func(path string, data []byte, mode os.FileMode) error {
		s, err := r.stage(path, data, mode)
		if err != nil {
			return err
		}
		defer s.Discard()
		return r.commit(s)
	}
	var errs []error
	var stopErr error
	if replaced.unit {
		if _, err := r.systemctlRun(ctx, "stop", unit.ServiceName); err != nil && !unitUnknown(err) {
			stopErr = fmt.Errorf("stopping the new version: %w", err)
		}
		var err error
		if old.HadUnit {
			err = put(unit.Path, old.Unit, 0o644)
		} else {
			err = removeIfExists(unit.Path)
		}
		if err != nil {
			return "", errors.Join(stopErr, fmt.Errorf("unit: %w", err))
		}
	}
	if replaced.manifest {
		if err := put(unit.ManifestPath, old.Manifest, 0o600); err != nil {
			return "", errors.Join(stopErr, fmt.Errorf("manifest: %w", err))
		}
	}
	if replaced.unit {
		if err := r.daemonReload(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if old.WasRunning {
		verb := "start"
		if replaced.unit {
			verb = "restart"
		}
		if _, err := r.systemctlRun(ctx, verb, unit.ServiceName); err != nil {
			errs = append(errs, fmt.Errorf("starting %s: %w", unit.ServiceName, err))
		} else if state, err := r.settledState(ctx, unit.ServiceName); err == nil && !slices.Contains([]string{"active", "reloading"}, state) {
			// activating, after the start returned, is a version that exited and waits to restart.
			errs = append(errs, fmt.Errorf("%s is %s after its start", unit.ServiceName, state))
		}
	}
	if len(errs) > 0 || stopErr != nil && !old.WasRunning {
		// Not running it again, a stop that failed may have left the new version's job behind.
		return "", errors.Join(append([]error{stopErr}, errs...)...)
	}
	if stopErr != nil {
		note = " (" + strings.ReplaceAll(stopErr.Error(), "\n", "; ") + ")" // the error's last line stays one line
	}
	return note, nil
}

// Remove stops an application and deletes its unit and manifest. Volumes (data) are kept. The unit stays until the
// pod is gone: a remove that fails is tried again, and no container is left behind without a unit.
func (r *Runtime) Remove(ctx context.Context, app string) error {
	// Match by header as Inspect does, so older file names are removed too.
	files := r.unitFilesFor(app)
	if len(files) == 0 {
		files = []string{filepath.Join(r.unitDir, renderer.KubeFileName(app))}
	}
	for _, path := range files {
		// Files a killed apply staged, the manifest's with resolved secrets. Not in stopUnitFile: Apply retires
		// units through it while its own staged files wait beside the same paths.
		_ = atomicfile.Sweep(path)
		if content, err := os.ReadFile(path); err == nil && yamlPathOf(content) != "" {
			_ = atomicfile.Sweep(yamlPathOf(content))
		}
		if err := r.stopService(ctx, path); err != nil {
			return err
		}
	}
	// Quadlet normally plays the pod down on stop; force it in case that was interrupted.
	if _, err := r.podmanRun(ctx, "pod", "rm", "--force", "--ignore", "--time", "10", app); err != nil {
		return fmt.Errorf("removing pod %s: %w", app, err)
	}
	for _, path := range files {
		if err := removeUnitFile(path); err != nil {
			return err
		}
	}
	_ = removeIfExists(r.rend.ManifestPath(app))
	_ = atomicfile.Sweep(r.rend.ManifestPath(app))
	_ = atomicfile.Remove(r.markerPath(app))
	if marker := r.markerPath(app); marker != "" {
		_ = removeIfExists(marker + ".bad")
	}
	_ = atomicfile.Sweep(r.markerPath(app))
	return r.daemonReload(ctx)
}

// unitFilesFor returns unit files named after app or naming it in their header.
func (r *Runtime) unitFilesFor(app string) []string {
	entries, err := os.ReadDir(r.unitDir)
	if err != nil {
		return nil
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name, ok := renderer.AppFromFileName(e.Name())
		if !ok {
			continue
		}
		path := filepath.Join(r.unitDir, e.Name())
		if name != app {
			content, err := os.ReadFile(path)
			if err != nil || renderer.ParseMarkers(content).App != app {
				continue
			}
		}
		files = append(files, path)
	}
	return files
}

// stopUnitFile stops a unit's service and deletes the unit and its manifest.
func (r *Runtime) stopUnitFile(ctx context.Context, path string) error {
	if err := r.stopService(ctx, path); err != nil {
		return err
	}
	return removeUnitFile(path)
}

// stopService stops the service of a unit file.
func (r *Runtime) stopService(ctx context.Context, path string) error {
	service := renderer.ServiceNameOfFile(filepath.Base(path))
	if _, err := r.systemctlRun(ctx, "stop", service); err != nil && !unitUnknown(err) {
		return fmt.Errorf("stopping %s: %w", service, err)
	}
	return nil
}

// removeUnitFile deletes a unit and its manifest.
func removeUnitFile(path string) error {
	if content, err := os.ReadFile(path); err == nil {
		_ = removeIfExists(yamlPathOf(content))
	}
	if err := removeIfExists(path); err != nil {
		return fmt.Errorf("removing unit %s: %w", path, err)
	}
	return nil
}

// removeIfExists ignores a missing file or empty path.
func removeIfExists(path string) error {
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// yamlPathOf reads the Yaml= line back out of a .kube unit.
func yamlPathOf(content []byte) string {
	for _, line := range strings.Split(string(content), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "Yaml="); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// Restart restarts an application whose unit is already correct.
//
// After an update cut short it puts the marker's version back instead, as Apply does, running or stopped as it was.
// The marker goes only once that succeeds. A marker that cannot be read is moved aside, as Apply does, with a warning:
// the unit on disk, if any, is restarted.
func (r *Runtime) Restart(ctx context.Context, app string) error {
	service := renderer.ServiceName(app)
	unit := renderer.Unit{ServiceName: service, Path: filepath.Join(r.unitDir, renderer.KubeFileName(app)), ManifestPath: r.rend.ManifestPath(app)}
	marker := r.markerPath(app)
	switch old, readErr := readMarker(marker); {
	case readErr != nil:
		note, err := setAside(marker, readErr)
		if err != nil {
			return err
		}
		if _, err := os.Stat(unit.Path); os.IsNotExist(err) {
			return warning{note} // nothing to restart
		}
		if err := r.Restart(ctx, app); err != nil {
			return errors.Join(err, note)
		}
		return warning{note}
	case old != nil:
		if _, err := r.restore(context.WithoutCancel(ctx), unit, *old, replacedFiles{manifest: true, unit: true}); err != nil {
			return recovery{fmt.Errorf("restoring the version that an interrupted update of %s replaced: %w", app, err)}
		}
		return atomicfile.Remove(marker) // back as it was
	}
	if _, err := r.systemctlRun(ctx, "restart", service); err != nil {
		return fmt.Errorf("restarting %s: %w%s", service, err, r.diagnose(ctx, app))
	}
	return nil
}

// Health: init containers completed and every regular container running.
func (r *Runtime) Health(ctx context.Context, app model.Application) (model.Health, error) {
	h, _, err := r.health(ctx, app)
	return h, err
}

// health is Health, and when the last restart window of its containers ends (zero when none runs).
func (r *Runtime) health(ctx context.Context, app model.Application) (model.Health, time.Time, error) {
	containers, err := r.listContainers(ctx, app.Name)
	if err != nil {
		return model.Health{App: app.Name, CheckedAt: time.Now().UTC()}, time.Time{}, err
	}
	running := workload(containers[app.Name])
	now := time.Now().UTC()
	h := healthForContainers(app.Name, running, app.InitContainers, now)
	if h.OK() {
		return h, time.Time{}, nil
	}
	// Between two starts of a unit systemd keeps restarting, its containers are gone: name the crash loop.
	if loop := r.unitCrashLoop(ctx, app.Name); loop != "" {
		h.Status, h.Message = model.HealthUnhealthy, loop+": "+h.Message
	}
	var settles time.Time
	for _, c := range running {
		if restarting(c, now) && c.started.Add(restartWindow).After(settles) {
			settles = c.started.Add(restartWindow)
		}
	}
	// Explain why: inspect containers that still exist, else read the journal.
	var why string
	if len(running) == 0 {
		why = r.lastContainerOutput(ctx, app.Name)
	} else {
		why = r.explain(ctx, troubled(running, app.InitContainers))
	}
	if why != "" {
		h.Message += "; " + why
	}
	return h, settles, nil
}

// unitCrashLoop describes a unit systemd waits to restart after a failure; empty otherwise.
func (r *Runtime) unitCrashLoop(ctx context.Context, app string) string {
	service := renderer.ServiceName(app)
	out, err := r.systemctlRun(ctx, "show", "--property=Id", "--property=ActiveState", "--property=SubState", "--property=NRestarts", service)
	if err != nil {
		return ""
	}
	props := parseShowBlocks(out)[service]
	if unitStateOf(props) != model.UnitRestarting {
		return ""
	}
	n, _ := strconv.Atoi(props["NRestarts"])
	return model.CrashLooping(n)
}

// lastContainerOutput returns the last container stdout/stderr lines (via conmon) from the unit's journal.
func (r *Runtime) lastContainerOutput(ctx context.Context, app string) string {
	// The containers' output carries the run's _SYSTEMD_INVOCATION_ID.
	match := []string{"-u", renderer.ServiceName(app)}
	if id := r.invocation(ctx, renderer.ServiceName(app)); id != "" {
		match = []string{"_SYSTEMD_INVOCATION_ID=" + id}
	}
	out, err := r.run(ctx, r.journalctl, append(append([]string{"--user"}, match...), "_COMM=conmon", "-n", "3", "--no-pager", "--output=cat")...)
	if err != nil {
		return ""
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		l = strings.TrimSpace(l)
		// skip conmon's own warnings
		if l == "" || strings.HasPrefix(l, "-- ") || strings.HasPrefix(l, "conmon ") {
			continue
		}
		lines = append(lines, l)
	}
	if len(lines) == 0 {
		return ""
	}
	return "last output: " + strings.Join(lines, " | ")
}

// troubled names containers not running, or with a failing or not-yet-passed healthcheck.
func troubled(containers []containerInfo, initNames []string) []string {
	var out []string
	for _, c := range containers {
		if model.IsInitContainer(initNames, c.name) && c.state == "exited" && c.exitCode == 0 {
			continue
		}
		if c.state != "running" || c.health == "unhealthy" || c.health == "starting" || restarting(c, time.Now()) {
			out = append(out, c.name)
		}
	}
	return out
}

// explain returns one short reason per container from a single podman inspect.
func (r *Runtime) explain(ctx context.Context, names []string) string {
	if len(names) == 0 {
		return ""
	}
	out, err := r.podmanRun(ctx, append([]string{"inspect", "--format", "json"}, names...)...)
	if err != nil {
		return ""
	}
	var raw []struct {
		Name  string `json:"Name"`
		State struct {
			Error     string `json:"Error"`
			OOMKilled bool   `json:"OOMKilled"`
			ExitCode  int    `json:"ExitCode"`
			Health    *struct {
				FailingStreak int `json:"FailingStreak"`
				Log           []struct {
					ExitCode int    `json:"ExitCode"`
					Output   string `json:"Output"`
				} `json:"Log"`
			} `json:"Health"`
		} `json:"State"`
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return ""
	}
	var parts []string
	for _, c := range raw {
		var why []string
		if c.State.OOMKilled {
			why = append(why, "OOM killed")
		}
		if c.State.Error != "" {
			why = append(why, c.State.Error)
		}
		if h := c.State.Health; h != nil {
			if h.FailingStreak > 0 {
				why = append(why, fmt.Sprintf("%d consecutive check failure%s", h.FailingStreak, plural(h.FailingStreak)))
			}
			if n := len(h.Log); n > 0 && h.Log[n-1].ExitCode != 0 {
				why = append(why, "last check: "+lastLine(h.Log[n-1].Output))
			}
		}
		if len(why) > 0 {
			parts = append(parts, strings.TrimPrefix(c.Name, "/")+": "+strings.Join(why, ", "))
		}
	}
	return strings.Join(parts, "; ")
}

// lastLine returns the final non-empty line, where a failing probe says why.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return strings.TrimSpace(s)
}

func healthForContainers(app string, containers []containerInfo, initNames []string, checkedAt time.Time) model.Health {
	h := model.Health{App: app, CheckedAt: checkedAt}
	regular, init := splitInitContainers(containers, initNames)
	if len(regular) == 0 {
		h.Status, h.Message = model.HealthUnhealthy, "no containers"
		return h
	}
	// kube play removes finished init containers, so an absent one has completed.
	var incomplete, failed []string
	for _, c := range init {
		switch c.state {
		case "exited":
			if c.exitCode != 0 {
				failed = append(failed, fmt.Sprintf("%s exited with code %d", c.name, c.exitCode))
			}
		case "running", "created", "configured":
			incomplete = append(incomplete, c.name)
		default:
			failed = append(failed, fmt.Sprintf("%s is %s", c.name, cmp.Or(c.state, "in an unknown state")))
		}
	}
	if len(failed) > 0 {
		h.Status, h.Message = model.HealthUnhealthy, "init container failed: "+strings.Join(failed, ", ")
		return h
	}
	if len(incomplete) > 0 {
		h.Status, h.Message = model.HealthUnknown, "init container still running: "+strings.Join(incomplete, ", ")
		return h
	}
	var notRunning []string
	for _, c := range regular {
		if c.state != "running" {
			notRunning = append(notRunning, fmt.Sprintf("%s is %s", c.name, cmp.Or(c.state, "in an unknown state")))
		} else if restarting(c, checkedAt) {
			notRunning = append(notRunning, fmt.Sprintf("%s is restarting (restarted %d time%s)", c.name, c.restarts, plural(c.restarts)))
		}
	}
	if len(notRunning) > 0 {
		h.Status, h.Message = model.HealthUnhealthy, strings.Join(notRunning, ", ")
		return h
	}

	// All running; now healthchecks. "starting" with restarts > 0 is a crash loop.
	var unhealthy, starting, restarted []string
	for _, c := range regular {
		if c.restarts > 0 {
			restarted = append(restarted, fmt.Sprintf("%s restarted %d time%s", c.name, c.restarts, plural(c.restarts)))
		}
		switch c.health {
		case "unhealthy":
			unhealthy = append(unhealthy, c.name)
		case "starting":
			starting = append(starting, c.name)
		}
	}
	switch {
	case len(unhealthy) > 0:
		h.Status, h.Message = model.HealthUnhealthy, "healthcheck failing: "+strings.Join(unhealthy, ", ")
	case len(starting) > 0:
		h.Status, h.Message = model.HealthUnknown, "healthcheck not passed yet: "+strings.Join(starting, ", ")
	default:
		h.Status, h.Message = model.HealthHealthy, "all application containers running"
	}
	if len(restarted) > 0 {
		h.Message += " (" + strings.Join(restarted, ", ") + ")"
	}
	return h
}

// restarting: no healthcheck to tell, restarted, and its last start is recent.
func restarting(c containerInfo, now time.Time) bool {
	return c.health == "" && c.restarts > 0 && now.Sub(c.started) < restartWindow
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func splitInitContainers(containers []containerInfo, initNames []string) (regular, init []containerInfo) {
	for _, c := range containers {
		if model.IsInitContainer(initNames, c.name) {
			init = append(init, c)
		} else {
			regular = append(regular, c)
		}
	}
	return regular, init
}

// WaitHealthy polls Health until healthy or out of retries.
func (r *Runtime) WaitHealthy(ctx context.Context, app model.Application) model.Health {
	// A version that exits on start runs at first: the first verdict waits r.settle.
	select {
	case <-ctx.Done():
	case <-time.After(r.settle):
	}
	// A container that restarted early in the wait (a dependency not ready yet) gets its restart window, up to
	// one window past the retries; a crash loop's window keeps moving past that limit.
	limit := time.Now().Add(time.Duration(waitRetries)*waitInterval + restartWindow)
	var last model.Health
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				last.Message = "gave up waiting: " + ctx.Err().Error()
				last.Status = model.HealthUnknown
				return last
			case <-time.After(waitInterval):
			}
		}
		h, settles, err := r.health(ctx, app)
		if err != nil {
			h = model.Health{App: app.Name, Status: model.HealthUnknown, Message: err.Error(), CheckedAt: time.Now().UTC()}
		}
		last = h
		windowEnds := settles.After(time.Now()) && !settles.After(limit) // a restart window to wait out
		if last.OK() || attempt >= waitRetries && !windowEnds {
			return last
		}
	}
}

// PruneImages removes every image no container uses.
func (r *Runtime) PruneImages(ctx context.Context) (int, error) {
	out, err := r.podmanRun(ctx, "image", "prune", "--all", "--force")
	if err != nil {
		return 0, fmt.Errorf("pruning images: %w", err)
	}
	return len(strings.Fields(out)), nil // one removed image ID per line
}

// Login runs podman login. Rootless, the credentials land in
// $XDG_RUNTIME_DIR/containers/auth.json, where kube play reads them.
func (r *Runtime) Login(ctx context.Context, server, username, password string) error {
	_, err := r.exec(ctx, subprocess.Command{
		Bin: r.podman, Args: []string{"login", "--username=" + username, "--password-stdin", "--", server},
		Env: sessionEnv(), Stdin: password, Timeout: r.timeout,
	})
	if err != nil {
		return fmt.Errorf("registry login to %s: %w", server, err)
	}
	return nil
}

// Logs returns the most recent journal lines for an application.
func (r *Runtime) Logs(ctx context.Context, app string, lines int) (string, error) {
	if lines <= 0 {
		lines = 50
	}
	return r.run(ctx, r.journalctl, "--user", "-u", renderer.ServiceName(app),
		"-n", strconv.Itoa(lines), "--no-pager", "--output=short-iso")
}

func (r *Runtime) daemonReload(ctx context.Context) error {
	if _, err := r.systemctlRun(ctx, "daemon-reload"); err != nil {
		return fmt.Errorf("systemd daemon-reload: %w", err)
	}
	return nil
}

// diagnose returns the tail of the unit's journal, to append to an error.
func (r *Runtime) diagnose(ctx context.Context, app string) string {
	// The run's own lines carry _SYSTEMD_INVOCATION_ID, systemd's lines about it USER_INVOCATION_ID.
	match := []string{"-u", renderer.ServiceName(app)}
	if id := r.invocation(ctx, renderer.ServiceName(app)); id != "" {
		match = []string{"_SYSTEMD_INVOCATION_ID=" + id, "+", "USER_INVOCATION_ID=" + id}
	}
	logs, err := r.run(ctx, r.journalctl, append(append([]string{"--user"}, match...), "-n", "15", "--no-pager", "--output=short-iso")...)
	if err != nil || strings.TrimSpace(logs) == "" {
		return ""
	}
	return "\nlast log lines for " + renderer.ServiceName(app) + ":\n" + strings.TrimRight(logs, "\n")
}

// invocation returns the ID of the service's last run, so a journal tail leaves earlier runs out; empty when
// systemd does not say, and the tail then covers the whole unit.
func (r *Runtime) invocation(ctx context.Context, service string) string {
	id, err := r.systemctlRun(ctx, "show", "--property=InvocationID", "--value", service)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(id)
}

func (r *Runtime) systemctlRun(ctx context.Context, args ...string) (string, error) {
	return r.run(ctx, r.systemctl, append([]string{"--user"}, args...)...)
}

func (r *Runtime) podmanRun(ctx context.Context, args ...string) (string, error) {
	return r.run(ctx, r.podman, args...)
}

func (r *Runtime) run(ctx context.Context, bin string, args ...string) (string, error) {
	return r.exec(ctx, subprocess.Command{Bin: bin, Args: args, Env: sessionEnv(), Timeout: r.timeout})
}

// sessionEnv fills in the user session bus for systemctl --user when the environment lacks it.
func sessionEnv() []string {
	env := os.Environ()
	uid := os.Getuid()
	if os.Getenv("XDG_RUNTIME_DIR") == "" {
		env = append(env, "XDG_RUNTIME_DIR=/run/user/"+strconv.Itoa(uid))
	}
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
		if runtimeDir == "" {
			runtimeDir = "/run/user/" + strconv.Itoa(uid)
		}
		env = append(env, "DBUS_SESSION_BUS_ADDRESS=unix:path="+runtimeDir+"/bus")
	}
	return append(env, "LC_ALL=C")
}

// quadletGeneratorPresent reports whether podman's Quadlet generator is installed.
func quadletGeneratorPresent() bool {
	for _, p := range []string{
		"/usr/lib/systemd/user-generators/podman-user-generator",
		"/usr/libexec/podman/quadlet",
		"/usr/lib/podman/quadlet",
		"/usr/local/lib/systemd/user-generators/podman-user-generator",
	} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

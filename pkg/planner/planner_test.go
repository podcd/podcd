package planner

import (
	"fmt"
	"strings"
	"testing"

	"github.com/podcd/podcd/pkg/model"
	"github.com/podcd/podcd/pkg/renderer"
)

func rend() *renderer.Renderer { return &renderer.Renderer{UnitDir: "/units", KubeDir: "/kube"} }

func app(name, image string) model.Application {
	a := model.Application{
		Name:          name,
		RestartPolicy: "always",
	}
	manifest := fmt.Sprintf("apiVersion: v1\nkind: Pod\nmetadata:\n  name: %s\nspec:\n  containers:\n    - name: %s\n      image: %s\n", name, name, image)
	a.SetManifest([]byte(manifest))
	return a
}

func desired(apps ...model.Application) model.DesiredState {
	return model.DesiredState{Host: "vm-1", Applications: apps}
}

// running builds the actual state for an application that is exactly in sync.
func running(t *testing.T, a model.Application) model.ActualApp {
	t.Helper()
	u, err := rend().Render(a)
	if err != nil {
		t.Fatal(err)
	}
	return model.ActualApp{
		Name:         a.Name,
		Managed:      true,
		UnitFile:     u.Path,
		UnitFileHash: model.HashBytes(u.Content),
		UnitContent:  u.Content,
		SpecHash:     u.SpecHash,
		UnitName:     u.ServiceName,
		UnitState:    model.UnitActive,
	}
}

func actual(apps ...model.ActualApp) model.ActualState {
	s := model.ActualState{Runtime: "podman", Apps: map[string]model.ActualApp{}}
	for _, a := range apps {
		s.Apps[a.Name] = a
	}
	return s
}

func TestCreateWhenMissing(t *testing.T) {
	p, err := Build(desired(app("api", "img@sha256:a")), actual(), rend(), Options{Prune: true})
	if err != nil {
		t.Fatal(err)
	}
	if p.Empty() {
		t.Fatal("a missing application must produce a change")
	}
	if p.Actions[0].Type != model.ActionCreate || p.Actions[0].App != "api" {
		t.Fatalf("got %+v", p.Actions[0])
	}
}

func TestNoOpWhenAlreadyCorrect(t *testing.T) {
	a := app("api", "img@sha256:a")
	p, err := Build(desired(a), actual(running(t, a)), rend(), Options{Prune: true})
	if err != nil {
		t.Fatal(err)
	}
	if !p.Empty() {
		t.Fatalf("a converged host must plan nothing, got %+v", p.Actions)
	}
	if len(p.Actions) != 1 || p.Actions[0].Type != model.ActionNoOp {
		t.Fatalf("the application should still be reported as a no-op, got %+v", p.Actions)
	}
}

func TestUpdateWhenImageChanges(t *testing.T) {
	before := app("api", "img@sha256:a")
	after := app("api", "img@sha256:b")
	p, err := Build(desired(after), actual(running(t, before)), rend(), Options{Prune: true})
	if err != nil {
		t.Fatal(err)
	}
	if p.Actions[0].Type != model.ActionUpdate {
		t.Fatalf("got %+v", p.Actions[0])
	}
	if p.Actions[0].Reason != "configuration in Git changed" {
		t.Errorf("reason = %q", p.Actions[0].Reason)
	}
}

func TestRestartWhenUnitIsNotRunning(t *testing.T) {
	a := app("api", "img@sha256:a")
	cur := running(t, a)
	cur.UnitState = model.UnitFailed
	p, err := Build(desired(a), actual(cur), rend(), Options{Prune: true})
	if err != nil {
		t.Fatal(err)
	}
	if p.Actions[0].Type != model.ActionRestart {
		t.Fatalf("a failed unit must be restarted, got %+v", p.Actions[0])
	}
}

// systemd only tracks the pod's service container: a workload container that
// was killed leaves the unit active. That is drift, and restarting the unit
// is what replays the pod.
func TestRestartWhenAContainerDiedInsideAnActiveUnit(t *testing.T) {
	a := app("api", "img@sha256:a")
	cur := running(t, a)
	cur.Containers = []model.ContainerStatus{
		{Name: "api-web", State: "running"},
		{Name: "api-db", State: "exited"},
	}
	p, err := Build(desired(a), actual(cur), rend(), Options{Prune: true})
	if err != nil {
		t.Fatal(err)
	}
	if p.Actions[0].Type != model.ActionRestart {
		t.Fatalf("a dead container in an active unit must be restarted, got %+v", p.Actions[0])
	}
	if !strings.Contains(p.Actions[0].Reason, "api-db is exited") {
		t.Fatalf("the reason should name the dead container: %q", p.Actions[0].Reason)
	}
}

// An init container exits by design; that is not drift.
func TestExitedInitContainerIsNotDrift(t *testing.T) {
	a := app("api", "img@sha256:a")
	a.InitContainers = []string{"setup"}
	cur := running(t, a)
	cur.Containers = []model.ContainerStatus{
		{Name: "api-setup", State: "exited"},
		{Name: "api-web", State: "running"},
	}
	p, err := Build(desired(a), actual(cur), rend(), Options{Prune: true})
	if err != nil {
		t.Fatal(err)
	}
	if p.Actions[0].Type != model.ActionNoOp {
		t.Fatalf("an exited init container must not trigger a restart, got %+v", p.Actions[0])
	}
}

func TestActivatingUnitIsLeftToFinishStarting(t *testing.T) {
	a := app("api", "img@sha256:a")
	cur := running(t, a)
	cur.UnitState = model.UnitActivating
	p, err := Build(desired(a), actual(cur), rend(), Options{Prune: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Actions) != 1 || p.Actions[0].Type != model.ActionNoOp || p.Actions[0].Reason != "unit is starting" {
		t.Fatalf("an activating unit should not restart, got %+v", p.Actions)
	}
}

func TestRestartingUnitIsReportedNotStartingNorRestarted(t *testing.T) {
	a := app("api", "img@sha256:a")
	cur := running(t, a)
	cur.UnitState, cur.UnitRestarts = model.UnitRestarting, 3
	p, err := Build(desired(a), actual(cur), rend(), Options{Prune: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Actions) != 1 || p.Actions[0].Type != model.ActionNoOp || p.Actions[0].Reason != "unit is crash-looping (restarted 3 times), should be running" {
		t.Fatalf("systemd restarts a crash-looping unit already; report it, got %+v", p.Actions)
	}
}

func TestDeleteWhenNoLongerInGit(t *testing.T) {
	old := app("old", "img@sha256:a")
	p, err := Build(desired(), actual(running(t, old)), rend(), Options{Prune: true})
	if err != nil {
		t.Fatal(err)
	}
	if p.Actions[0].Type != model.ActionDelete || !p.Actions[0].Destructive {
		t.Fatalf("an orphan must be deleted and marked destructive, got %+v", p.Actions[0])
	}
	if !p.Destructive() {
		t.Error("the plan should report that it destroys something")
	}
}

func TestPruneDisabledReportsOrphansWithoutDeleting(t *testing.T) {
	old := app("old", "img@sha256:a")
	p, err := Build(desired(), actual(running(t, old)), rend(), Options{Prune: false})
	if err != nil {
		t.Fatal(err)
	}
	if !p.Empty() {
		t.Fatal("pruning is off, so nothing should change")
	}
	if len(p.Actions) != 1 || !strings.Contains(p.Actions[0].Reason, "not in Git, pruning disabled (extraneous)") {
		t.Fatalf("the orphan must still be visible, got %+v", p.Actions)
	}
}

func TestUnmanagedUnitIsRefused(t *testing.T) {
	a := app("api", "img@sha256:a")
	cur := running(t, a)
	cur.Managed = false
	_, err := Build(desired(a), actual(cur), rend(), Options{Prune: true})
	if err == nil || !strings.Contains(err.Error(), "not managed by podcd") {
		t.Fatalf("podcd must refuse to take over someone else's unit, got: %v", err)
	}
}

func TestForeignUnmanagedOrphanIsLeftAlone(t *testing.T) {
	p, err := Build(desired(), actual(model.ActualApp{Name: "theirs", Managed: false, UnitFile: "/units/podcd-theirs.kube"}), rend(), Options{Prune: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Actions) != 0 {
		t.Fatalf("a unit podcd does not own must not appear in the plan, got %+v", p.Actions)
	}
}

// Labels name no podcd instance: an application only they name is reported, never pruned.
func TestALabelledAppWithoutAUnitIsReportedNotPruned(t *testing.T) {
	cur := model.ActualApp{Name: "old", UnitState: model.UnitMissing, Containers: []model.ContainerStatus{{Name: "old", State: "running"}},
		Leftovers: []string{"containers old of pod old (they may belong to another podcd configuration: identify the one that owns them before removing anything)"}}
	p, err := Build(desired(), actual(cur), rend(), Options{Prune: true})
	if err != nil {
		t.Fatal(err)
	}
	want := "ownership not verified: no podcd unit file of this configuration mentions it, only containers old of pod old (they may belong to another podcd configuration: identify the one that owns them before removing anything); podcd never prunes it"
	if len(p.Actions) != 1 || p.Actions[0].Type != model.ActionNoOp || p.Actions[0].Reason != want {
		t.Fatalf("want old reported as not verified, with how to remove it, never deleted, got %+v", p.Actions)
	}
}

func TestDeletesAreOrderedBeforeCreates(t *testing.T) {
	// Renaming an application must free its host port before the new one binds it.
	old := app("old", "img@sha256:a")
	p, err := Build(desired(app("new", "img@sha256:b")), actual(running(t, old)), rend(), Options{Prune: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Actions) != 2 {
		t.Fatalf("want two actions, got %+v", p.Actions)
	}
	if p.Actions[0].Type != model.ActionDelete || p.Actions[1].Type != model.ActionCreate {
		t.Fatalf("delete must come first, got %s then %s", p.Actions[0].Type, p.Actions[1].Type)
	}
}

func TestPlanIsStableAcrossRuns(t *testing.T) {
	d := desired(app("b", "img@sha256:b"), app("a", "img@sha256:a"))
	var first string
	for i := 0; i < 10; i++ {
		p, err := Build(d, actual(), rend(), Options{Prune: true})
		if err != nil {
			t.Fatal(err)
		}
		var sb strings.Builder
		for _, a := range p.Actions {
			sb.WriteString(string(a.Type) + " " + a.App + ";")
		}
		if i == 0 {
			first = sb.String()
			continue
		}
		if sb.String() != first {
			t.Fatalf("plan order is not stable: %q vs %q", first, sb.String())
		}
	}
}

func TestDriftedManifestIsReappliedEvenWhenTheUnitMatches(t *testing.T) {
	a := model.Application{Name: "api", Images: []string{"img@sha256:b"}, RestartPolicy: "always"}
	a.SetManifest([]byte("apiVersion: v1\nkind: Pod\nmetadata:\n  name: api\n"))
	r := &renderer.Renderer{UnitDir: "/units", KubeDir: "/kube"}
	u, err := r.Render(a)
	if err != nil {
		t.Fatal(err)
	}
	cur := model.ActualApp{
		Name: "api", Managed: true, UnitFile: u.Path, UnitContent: u.Content, SpecHash: u.SpecHash,
		UnitName: u.ServiceName, UnitState: model.UnitActive,
		// Inspect marks a unit whose manifest on disk no longer matches.
		UnitFileHash:    "manifest-drift:" + model.HashBytes(u.Content),
		ManifestContent: []byte("apiVersion: v1\nkind: Pod\nmetadata:\n  name: api\n  labels: {edited: byhand}\n"),
	}
	p, err := Build(desired(a), actual(cur), r, Options{Prune: true})
	if err != nil {
		t.Fatal(err)
	}
	changes := p.Changes()
	if len(changes) != 1 || changes[0].Type != model.ActionUpdate {
		t.Fatalf("want an update, got %+v", changes)
	}
	if details := strings.Join(changes[0].Details, "\n"); !strings.Contains(details, "edited") {
		t.Errorf("the manifest diff should show the hand edit:\n%s", details)
	}
}

func TestPlanNeverPrintsManifestSecretValues(t *testing.T) {
	// Secrets in manifests are corev1.Secret documents; the planner must redact them.
	a := model.Application{Name: "api", RestartPolicy: "always"}
	secret := "apiVersion: v1\nkind: Secret\nmetadata:\n  name: mysecret\ndata:\n  password: aHVudGVyMg==\n"
	pod := "apiVersion: v1\nkind: Pod\nmetadata:\n  name: api\n"
	a.SetManifest([]byte(pod + "\n---\n" + secret))
	cur := running(t, a)

	// rotate: change the secret
	rotated := model.Application{Name: "api", RestartPolicy: "always"}
	secret2 := "apiVersion: v1\nkind: Secret\nmetadata:\n  name: mysecret\ndata:\n  password: aHVudGVyMw==\n"
	rotated.SetManifest([]byte(pod + "\n---\n" + secret2))

	p, err := Build(desired(rotated), actual(cur), rend(), Options{Prune: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range p.Changes() {
		text := c.Reason + strings.Join(c.Details, "\n")
		if strings.Contains(text, "hunter") {
			t.Fatalf("a secret value reached the plan: %+v", c)
		}
	}
}

// An update cut short has the new spec on disk; its reason must not blame a hand edit (#63).
func TestAnInterruptedUpdateSaysSo(t *testing.T) {
	unit := renderer.Unit{SpecHash: "h"}
	got := updateReason(model.ActualApp{SpecHash: "h", UnitFileHash: model.InterruptedUpdate + "x"}, unit)
	if got != "an update was cut short; podcd restores the previous version first" {
		t.Errorf("reason %q", got)
	}
}

// The update reason names what moved: a missing or edited manifest on disk,
// or a secret value alone, is not a change in Git.
func TestUpdateReasonNamesWhatChanged(t *testing.T) {
	pod := "apiVersion: v1\nkind: Pod\nmetadata:\n  name: api\n"
	secret := func(v string) string {
		return "apiVersion: v1\nkind: Secret\nmetadata:\n  name: db\ndata:\n  password: " + v + "\n"
	}
	withManifest := func(m string) model.Application {
		a := model.Application{Name: "api", RestartPolicy: "always"}
		a.SetManifest([]byte(m))
		return a
	}
	onDisk := func(a model.Application, manifest []byte, drift bool) model.ActualApp {
		cur := running(t, a)
		cur.ManifestContent = manifest
		if drift {
			cur.UnitFileHash = "manifest-drift:" + cur.UnitFileHash
		}
		return cur
	}
	before := withManifest(pod + "\n---\n" + secret("YQ=="))
	rotated := withManifest(pod + "\n---\n" + secret("Yg=="))
	edited := withManifest(pod + "  labels: {tier: web}\n\n---\n" + secret("Yg=="))

	for _, tc := range []struct {
		name string
		want model.Application
		cur  model.ActualApp
		says string
	}{
		{"manifest deleted", before, onDisk(before, nil, true), "manifest is missing or empty"},
		{"secret added in Git", withManifest(pod + "\n---\n" + secret("YQ==") + "\n---\n" + strings.Replace(secret("Yg=="), "name: db", "name: cache", 1)), onDisk(before, before.Manifest, false), "configuration in Git changed"},
		{"manifest edited", before, onDisk(before, []byte(pod+"# edited\n"), true), "manifest changed on disk"},
		{"secret rotated", rotated, onDisk(before, before.Manifest, false), "a secret's value changed (in Git or in its store)"},
		{"pod and secret changed", edited, onDisk(before, before.Manifest, false), "configuration in Git changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := Build(desired(tc.want), actual(tc.cur), rend(), Options{Prune: true})
			if err != nil {
				t.Fatal(err)
			}
			if len(p.Actions) != 1 || p.Actions[0].Type != model.ActionUpdate || p.Actions[0].Reason != tc.says {
				t.Fatalf("want update %q, got %+v", tc.says, p.Actions)
			}
		})
	}
}

// A Secret's name comes from metadata only: a data key called "name" holds a value.
func TestSecretNameNeverComesFromItsData(t *testing.T) {
	// Sorted keys, as the renderer writes them: data before metadata.
	doc := "apiVersion: v1\ndata:\n  name: c3VwZXJzZWNyZXQ=\nkind: Secret\nmetadata:\n  name: db\n"
	got := strings.Join(manifestLines([]byte(doc)), "\n")
	if strings.Contains(got, "c3VwZXJzZWNyZXQ") || !strings.HasPrefix(got, "Secret db: ") {
		t.Fatalf("manifestLines = %q", got)
	}
}

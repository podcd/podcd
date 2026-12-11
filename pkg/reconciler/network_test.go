package reconciler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/podcd/podcd/pkg/config"
	"github.com/podcd/podcd/pkg/model"
	"github.com/podcd/podcd/pkg/planner"
	"github.com/podcd/podcd/pkg/renderer"
	"github.com/podcd/podcd/pkg/runtime"
)

const twoAppsOnANetwork = `apiVersion: gitops.podcd.io/v1
kind: Network
metadata: {name: backend}
spec:
  subnet: 10.90.0.0/24
---
apiVersion: v1
kind: Pod
metadata:
  name: api
  annotations: {io.podcd.networks: backend}
spec:
  containers:
    - name: api
      image: example.com/api@sha256:aaaa
---
apiVersion: v1
kind: Pod
metadata:
  name: web
  annotations: {io.podcd.networks: backend}
spec:
  containers:
    - name: web
      image: example.com/web@sha256:bbbb
---
apiVersion: gitops.podcd.io/v1
kind: Host
metadata: {name: vm-1}
spec:
  applications: [api, web]
`

// The same, with the subnet changed: a network Quadlet has to recreate.
const twoAppsOnAChangedNetwork = `apiVersion: gitops.podcd.io/v1
kind: Network
metadata: {name: backend}
spec:
  subnet: 10.91.0.0/24
---
apiVersion: v1
kind: Pod
metadata:
  name: api
  annotations: {io.podcd.networks: backend}
spec:
  containers:
    - name: api
      image: example.com/api@sha256:aaaa
---
apiVersion: v1
kind: Pod
metadata:
  name: web
  annotations: {io.podcd.networks: backend}
spec:
  containers:
    - name: web
      image: example.com/web@sha256:bbbb
---
apiVersion: gitops.podcd.io/v1
kind: Host
metadata: {name: vm-1}
spec:
  applications: [api, web]
`

func applied(res Result) string {
	var out []string
	for _, a := range res.Applied {
		out = append(out, string(a.Type)+" "+a.Subject())
	}
	return strings.Join(out, ", ")
}

func TestReconcileCreatesTheNetworkBeforeItsPodsAndRecordsBoth(t *testing.T) {
	rt := newFakeRuntime()
	e, _ := newTestEngine(t, rt, twoAppsOnANetwork)
	res, err := e.Reconcile(context.Background(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if got := applied(res); got != "create network backend, create api, create web" {
		t.Fatalf("got %q", got)
	}
	if len(rt.networksApplied) != 1 || rt.networksApplied[0] != "backend" {
		t.Fatalf("network not applied: %v", rt.networksApplied)
	}
	st, _ := e.store.Load()
	if got := strings.Join(st.LastSuccess.Actions, ", "); got != "create network backend, create api, create web" {
		t.Fatalf("state records %q", got)
	}

	// Nothing changed: nothing to do, network included.
	again, err := e.Reconcile(context.Background(), Options{})
	if err != nil || len(again.Applied) != 0 || !again.Plan.Empty() {
		t.Fatalf("second reconcile is not idempotent: %v %+v", err, again.Plan.Changes())
	}
}

func TestReconcileRecreatesAChangedNetworkAndRestartsItsPods(t *testing.T) {
	rt := newFakeRuntime()
	e, repoDir := newTestEngine(t, rt, twoAppsOnANetwork)
	if _, err := e.Reconcile(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}
	writeRepo(t, repoDir, twoAppsOnAChangedNetwork)
	res, err := e.Reconcile(context.Background(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if got := applied(res); got != "update network backend, restart api, restart web" {
		t.Fatalf("got %q", got)
	}
	if strings.Join(rt.restarts, ",") != "api,web" {
		t.Fatalf("restarts: %v", rt.restarts)
	}
}

func TestReconcileRemovesANetworkNobodyJoinsAnyMoreAfterItsPods(t *testing.T) {
	rt := newFakeRuntime()
	e, repoDir := newTestEngine(t, rt, twoAppsOnANetwork)
	if _, err := e.Reconcile(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}
	writeRepo(t, repoDir, oneApp) // api stays, off any network; web goes
	res, err := e.Reconcile(context.Background(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if got := applied(res); got != "delete web, update api, delete network backend" {
		t.Fatalf("got %q", got)
	}
	if strings.Join(rt.networksRemoved, ",") != "backend" {
		t.Fatalf("network not removed: %v", rt.networksRemoved)
	}
	actual, _ := rt.Inspect(context.Background())
	if len(actual.Networks) != 0 {
		t.Fatalf("network still there: %+v", actual.Networks)
	}
}

// An update moving off a network that rolls back still runs on it: a retried one does not stop the pass, and the
// network delete planned after it waits.
func TestARolledBackUpdateKeepsTheNetworkItLeaves(t *testing.T) {
	rt := newFakeRuntime()
	e, repoDir := newTestEngine(t, rt, twoAppsOnANetwork)
	if _, err := e.Reconcile(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}
	writeRepo(t, repoDir, oneApp) // api stays, off any network; web goes
	rt.applyErr = fmt.Errorf("failed: %w", runtime.ErrRolledBack)
	e.cfg.RetryLimit = 0
	if _, err := e.Reconcile(context.Background(), Options{}); err == nil {
		t.Fatal("want the rollback reported")
	}
	if _, err := e.Reconcile(context.Background(), Options{Manual: true}); err == nil || rt.tried != 4 {
		t.Fatalf("want api tried again and its rollback reported: tried %d, %v", rt.tried, err)
	}
	if len(rt.networksRemoved) != 0 {
		t.Fatalf("backend removed under api's previous version: %v", rt.networksRemoved)
	}
}

func TestRemoveAllAndPruneTakeNetworksWithThem(t *testing.T) {
	rt := newFakeRuntime()
	e, repoDir := newTestEngine(t, rt, twoAppsOnANetwork)
	if _, err := e.Reconcile(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}

	apps, nets, _, err := e.RemoveCandidates(context.Background(), nil, true)
	if err != nil || strings.Join(apps, ",") != "api,web" || strings.Join(nets, ",") != "backend" {
		t.Fatalf("candidates: %v %v %v", apps, nets, err)
	}
	// By name, networks are not up for removal: they go with --all or prune.
	if _, nets, _, _ := e.RemoveCandidates(context.Background(), []string{"api"}, false); len(nets) != 0 {
		t.Fatalf("a named removal must not touch networks: %v", nets)
	}

	// Prune sees the orphan network once Git drops the pods on it, and none of their versions on disk joins it.
	writeRepo(t, repoDir, oneApp)
	if _, nets, _, _ := e.PruneCandidates(context.Background()); len(nets) != 0 {
		t.Fatalf("api's version on disk still joins backend: %v", nets)
	}
	off := false
	e.cfg.Prune = &off
	if _, err := e.Reconcile(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}
	apps, nets, _, err = e.PruneCandidates(context.Background())
	if err != nil || strings.Join(apps, ",") != "web" || strings.Join(nets, ",") != "backend" {
		t.Fatalf("prune candidates: %v %v %v", apps, nets, err)
	}
	res, err := e.Prune(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.Removed, ",") != "web" || strings.Join(res.Networks, ",") != "backend" || !res.OK() {
		t.Fatalf("prune result: %+v", res)
	}
	if got := rt.removed; len(got) != 1 || len(rt.networksRemoved) != 1 || got[0] != "web" {
		t.Fatalf("pods before networks: removed %v networks %v", got, rt.networksRemoved)
	}

	// --all on what is left takes the application and would take any network.
	all, err := e.Remove(context.Background(), nil, true)
	if err != nil || strings.Join(all.Removed, ",") != "api" || len(all.Networks) != 0 {
		t.Fatalf("remove --all: %+v %v", all, err)
	}
	actual, _ := rt.Inspect(context.Background())
	if len(actual.Apps) != 0 || len(actual.Networks) != 0 {
		t.Fatalf("the host should be empty: %+v", actual)
	}
}

func TestRemoveResultEmptyCountsNetworks(t *testing.T) {
	if !(RemoveResult{}).Empty() {
		t.Fatal("nothing removed is empty")
	}
	if (RemoveResult{Networks: []string{"backend"}}).Empty() {
		t.Fatal("a removed network is a change")
	}
	if (RemoveResult{Failed: map[string]error{"network backend": context.Canceled}}).Err() == nil {
		t.Fatal("a failed network removal is a failure")
	}
}

// Two unit files for one network refuse the applications on it only; the network is left alone.
func TestAConflictingNetworkRefusesItsApplicationsOnly(t *testing.T) {
	rt := newFakeRuntime()
	rt.networks["backend"] = model.ActualNetwork{Name: "backend", Managed: true, Conflict: "two unit files: a and b. Remove one"}
	e, _ := newTestEngine(t, rt, strings.Replace(twoAppsOnANetwork, "  name: web\n  annotations: {io.podcd.networks: backend}\n", "  name: web\n", 1))

	_, err := e.Reconcile(context.Background(), Options{SkipHealth: true})
	if err == nil || !strings.Contains(err.Error(), `application "api": network "backend": two unit files: a and b`) {
		t.Fatalf("want api refused for its network, got %v", err)
	}
	if strings.Join(rt.applied, ",") != "web" || len(rt.networksApplied)+len(rt.networksRemoved) != 0 {
		t.Fatalf("applied %v, networks applied %v removed %v: want web only", rt.applied, rt.networksApplied, rt.networksRemoved)
	}
}

// An update cut short of an application refused only because its network is held says its recovery is pending.
func TestAHeldNetworkSaysTheRecoveryIsPending(t *testing.T) {
	rend := &renderer.Renderer{UnitDir: "/units", KubeDir: "/kube"}
	before, err := rend.RenderNetwork(model.Network{Name: "front", Subnet: "10.89.1.0/24"})
	if err != nil {
		t.Fatal(err)
	}
	on := []byte("Network=" + renderer.NetworkFileName("front") + "\n")
	actual := model.ActualState{
		Apps: map[string]model.ActualApp{
			"api":    {Name: "api", Managed: true, UnitFile: "/units/podcd-api.kube", UnitFileHash: model.InterruptedUpdate + "x", UnitContent: on, PreviousUnit: on},
			"legacy": {Name: "legacy", UnitFile: "/units/podcd-legacy.kube", UnitContent: on}, // not podcd's, not in Git
		},
		Networks: map[string]model.ActualNetwork{"front": {Name: "front", Managed: true, UnitFile: "/units/podcd-front.network",
			UnitFileHash: model.HashBytes(before.Content), UnitContent: before.Content, Exists: true}},
	}
	desired := model.DesiredState{
		Applications: []model.Application{{Name: "api", Networks: []string{"front"}}},
		Networks:     []model.Network{{Name: "front", Subnet: "10.89.5.0/24"}},
	}
	_, err = refuseConflicts(&desired, actual, rend, true, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "must be recreated, but refused or foreign application legacy uses it") ||
		!strings.Contains(err.Error(), "recovery pending: podcd restores the interrupted update's previous version once this is cleared") {
		t.Errorf("want api refused for the held network, its recovery pending, got %v", err)
	}

	// A marker that cannot be read, and no unit: nothing goes back, and the refusal does not promise it.
	actual.Apps["api"] = model.ActualApp{Name: "api", UnitFileHash: model.InterruptedUpdate,
		Leftovers: []string{"update marker /kube/.api.update: unexpected end of JSON input (podcd restores nothing from it. It may hold the only copy of the previous manifest and its secrets. Fix what stops podcd from reading it, or keep what you still need and delete it)"}}
	desired.Applications = []model.Application{{Name: "api", Networks: []string{"front"}}}
	_, err = refuseConflicts(&desired, actual, rend, true, nil, nil)
	if err == nil || strings.Contains(err.Error(), "recovery pending") ||
		!strings.Contains(err.Error(), `application "api": adoption conflict: ownership not verified: no podcd unit file of this configuration mentions it, only update marker /kube/.api.update: unexpected end of JSON input`) {
		t.Errorf("want api refused with the marker to delete and no recovery promised, got %v", err)
	}
}

// A network Git dropped hands its subnet to a network of Git only while nothing is on it: an application of any
// class or a container that is not podcd's holds the new network.
func TestASubnetIsHandedOverOnlyByANetworkNothingIsOn(t *testing.T) {
	rend := &renderer.Renderer{UnitDir: "/units", KubeDir: "/kube"}
	front, err := rend.RenderNetwork(model.Network{Name: "front", Subnet: "10.89.1.0/24"})
	if err != nil {
		t.Fatal(err)
	}
	on := []byte("Network=" + renderer.NetworkFileName("front") + "\n")
	network := model.ActualNetwork{Name: "front", Managed: true, UnitFile: "/units/podcd-front.network",
		UnitFileHash: model.HashBytes(front.Content), UnitContent: front.Content, Exists: true}
	for name, tc := range map[string]struct {
		app      model.ActualApp
		attached []string
		want     string
	}{
		"nothing on it":       {},
		"managed":             {app: model.ActualApp{Name: "api", Managed: true, UnitFile: "/units/podcd-api.kube", UnitContent: on}, want: `"api" uses it`},
		"recovering":          {app: model.ActualApp{Name: "api", Managed: true, UnitFile: "/units/podcd-api.kube", UnitFileHash: model.InterruptedUpdate + "x", PreviousUnit: on}, want: `"api" uses it`},
		"foreign":             {app: model.ActualApp{Name: "api", UnitFile: "/units/podcd-api.kube", UnitContent: on}, want: `"api" uses it`},
		"only labelled":       {app: model.ActualApp{Name: "api", Containers: []model.ContainerStatus{{Name: "c"}}}, attached: []string{"c"}, want: `container "c" is attached`},
		"labelled, not on it": {app: model.ActualApp{Name: "api", Containers: []model.ContainerStatus{{Name: "c"}}}},
		"a container":         {attached: []string{"stray"}, want: `container "stray" is attached`},
		"both":                {app: model.ActualApp{Name: "api", Managed: true, UnitFile: "/units/podcd-api.kube", UnitContent: on}, attached: []string{"stray"}, want: `"api" uses it and container "stray" is attached`},
		"on another one":      {app: model.ActualApp{Name: "api", Managed: true, UnitFile: "/units/podcd-api.kube", UnitContent: []byte("Network=podcd-back.network\n")}},
	} {
		t.Run(name, func(t *testing.T) {
			network.Attached = tc.attached
			actual := model.ActualState{Apps: map[string]model.ActualApp{}, Networks: map[string]model.ActualNetwork{"front": network}}
			if tc.app.Name != "" {
				actual.Apps[tc.app.Name] = tc.app
			}
			desired := model.DesiredState{Networks: []model.Network{{Name: "front2", Subnet: "10.89.1.0/24"}}}
			_, err := refuseConflicts(&desired, actual, rend, true, nil, nil)
			if tc.want == "" {
				if err != nil || len(desired.Networks) != 1 {
					t.Fatalf("want front2 planned, got %v, %v", err, desired.Networks)
				}
				return
			}
			want := `network "front2" is held: it needs subnet 10.89.1.0/24, which network "front" keeps while ` + tc.want + `; give "front2" another subnet`
			if err == nil || !strings.Contains(err.Error(), want) || len(desired.Networks) != 0 {
				t.Fatalf("want %s\ngot  %v, %v", want, err, desired.Networks)
			}
		})
	}
}

// A network Git dropped that stays says why. Under a foreign application a pruning pass holds it: in the pass error
// and the plan. Kept for another reason, an application whose removal is refused or pruning being off, the plan says
// which application still uses it.
func TestADroppedNetworkThatStaysSaysWhy(t *testing.T) {
	rend := &renderer.Renderer{UnitDir: "/units", KubeDir: "/kube"}
	front, err := rend.RenderNetwork(model.Network{Name: "front", Subnet: "10.89.1.0/24"})
	if err != nil {
		t.Fatal(err)
	}
	on := []byte("Network=" + renderer.NetworkFileName("front") + "\n")
	network := model.ActualNetwork{Name: "front", Managed: true, UnitFile: "/units/podcd-front.network",
		UnitFileHash: model.HashBytes(front.Content), UnitContent: front.Content, Exists: true}
	reason := func(actual model.ActualState, prune bool) (string, error) {
		desired := model.DesiredState{}
		protected, err := refuseConflicts(&desired, actual, rend, prune, nil, nil)
		plan, perr := planner.Build(desired, actual, rend, planner.Options{Prune: prune, Protected: protected, Held: heldNetworks(err)})
		if perr != nil || len(plan.Actions) == 0 {
			t.Fatalf("plan: %v, %+v", perr, plan.Actions)
		}
		for _, a := range plan.Actions {
			if a.Kind == model.KindNetwork && a.App == "front" && a.Type == model.ActionNoOp {
				return a.Reason, err
			}
		}
		t.Fatalf("want front kept in the plan, with why, got %+v", plan.Actions)
		return "", nil
	}
	foreign := model.ActualState{Apps: map[string]model.ActualApp{"legacy": {Name: "legacy", UnitFile: "/units/podcd-legacy.kube", UnitContent: on}},
		Networks: map[string]model.ActualNetwork{"front": network}}
	held := `Git dropped it, but foreign application legacy uses it, so podcd waits until it leaves`
	if got, err := reason(foreign, true); got != "held: "+held || err == nil || !strings.Contains(err.Error(), `network "front" is held: `+held) {
		t.Errorf("pruning, a foreign application: want front held in the plan and the pass error, got %q, %v", got, err)
	}
	kept := "kept: no longer needed by anything in Git, but application legacy on this host still uses it"
	if got, err := reason(foreign, false); got != kept || err != nil {
		t.Errorf("not pruning: want %q and no error, got %q, %v", kept, got, err)
	}
	refused := model.ActualState{Apps: map[string]model.ActualApp{"twice": {Name: "twice", Managed: true, UnitFile: "/units/podcd-twice.kube", Conflict: "two unit files", UnitContent: on}},
		Networks: map[string]model.ActualNetwork{"front": network}}
	kept = "kept: no longer needed by anything in Git, but application twice on this host still uses it"
	if got, err := reason(refused, true); got != kept || err == nil || !strings.Contains(err.Error(), "two unit files") {
		t.Errorf("pruning, a refused application: want %q beside its refusal, got %q, %v", kept, got, err)
	}
}

// A held network whose applications of Git were all refused already stays as it is, and says why on its own.
func TestAHeldNetworkWithoutAppsOfGitStays(t *testing.T) {
	rend := &renderer.Renderer{UnitDir: "/units", KubeDir: "/kube"}
	before, err := rend.RenderNetwork(model.Network{Name: "front", Subnet: "10.89.1.0/24"})
	if err != nil {
		t.Fatal(err)
	}
	actual := model.ActualState{
		Apps: map[string]model.ActualApp{"legacy": {Name: "legacy", UnitFile: "/units/podcd-legacy.kube",
			UnitContent: []byte("Network=" + renderer.NetworkFileName("front") + "\n")}},
		Networks: map[string]model.ActualNetwork{"front": {Name: "front", Managed: true, UnitFile: "/units/podcd-front.network",
			UnitFileHash: model.HashBytes(before.Content), UnitContent: before.Content, Exists: true}},
	}
	desired := model.DesiredState{Networks: []model.Network{{Name: "front", Subnet: "10.89.5.0/24"}}} // api refused by the pod policy
	policy := &config.ProvisioningError{Applications: map[string]error{"api": errors.New("refused by the pod policy")}}
	_, err = refuseConflicts(&desired, actual, rend, true, map[string]bool{"api": true}, policy)
	if len(desired.Networks) != 0 || !errors.As(err, new(*config.ProvisioningError)) ||
		!strings.Contains(fmt.Sprint(err), `network "front" is held: it must be recreated, but refused or foreign application legacy uses it, so podcd waits until it leaves`) {
		t.Errorf("want front held with its reason, api still refused; got networks %v, error %v", desired.Networks, err)
	}
}

// An application Git names that only containers name on the host: the refusal says what is left, and suggests no
// removal.
func TestAnAdoptionConflictNamesWhatIsLeft(t *testing.T) {
	got := adoptionConflict(model.ActualApp{Name: "api", Leftovers: []string{"containers api-api of pod api (they may belong to another podcd configuration. Find the one that owns them before you remove anything)"}}).Error()
	want := "adoption conflict: ownership not verified: no podcd unit file of this configuration mentions it, only containers api-api of pod api (they may belong to another podcd configuration. Find the one that owns them before you remove anything); podcd does not apply Git's version over it"
	if got != want {
		t.Fatalf("want %q, got %q", want, got)
	}
}

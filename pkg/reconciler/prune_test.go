package reconciler

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/podcd/podcd/pkg/model"
	"github.com/podcd/podcd/pkg/renderer"
)

func TestRemoveRemovesTheGivenNames(t *testing.T) {
	rt := newFakeRuntime()
	e, _ := newTestEngine(t, rt, twoApps)
	if _, err := e.Reconcile(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}

	res, err := e.Remove(context.Background(), []string{"web"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.Removed, ",") != "web" || !res.OK() || res.Empty() {
		t.Fatalf("got %+v", res)
	}
	if strings.Join(rt.removed, ",") != "web" {
		t.Fatalf("runtime.Remove was not called for web: %v", rt.removed)
	}
	if strings.Join(rt.applied, ",") != "api,web" {
		t.Fatalf("api should not have been touched: applied=%v", rt.applied)
	}

	st, _ := e.store.Load()
	if _, ok := st.Applications["web"]; ok {
		t.Error("the removed application is still in the local state")
	}
	if _, ok := st.Applications["api"]; !ok {
		t.Error("api should still be recorded; only web was removed")
	}
}

func TestRemoveAllRemovesEveryManagedApplication(t *testing.T) {
	rt := newFakeRuntime()
	e, _ := newTestEngine(t, rt, twoApps)
	if _, err := e.Reconcile(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}

	res, err := e.Remove(context.Background(), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.Removed, ",") != "api,web" {
		t.Fatalf("want both applications removed, got %+v", res.Removed)
	}
	actual, _ := rt.Inspect(context.Background())
	if len(actual.Apps) != 0 {
		t.Fatalf("the host should be empty, got %+v", actual.Apps)
	}
}

func TestRemoveNeverTouchesAnUnmanagedUnit(t *testing.T) {
	rt := newFakeRuntime()
	e, _ := newTestEngine(t, rt, twoApps)
	rt.apps["theirs"] = model.ActualApp{Name: "theirs", Managed: false, UnitFile: "/units/podcd-theirs.kube", UnitState: model.UnitActive}

	res, err := e.Remove(context.Background(), []string{"theirs"}, false)
	if err != nil {
		t.Fatalf("skipping an unmanaged unit is not a failure: %v", err)
	}
	if strings.Join(res.Skipped, ",") != "theirs" || len(res.Removed) != 0 {
		t.Fatalf("got %+v", res)
	}
	if len(rt.removed) != 0 {
		t.Fatalf("runtime.Remove must never be called for an unmanaged unit, got %v", rt.removed)
	}

	// --all must not sweep it up either.
	res, err = e.Remove(context.Background(), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range res.Removed {
		if name == "theirs" {
			t.Fatal("--all removed a unit podcd does not manage")
		}
	}
}

// Labels name no podcd instance: remove, remove --all and prune report an application only they name, and never
// remove it, nor a network: which ones its containers are on is unknown.
func TestRemoveAndPruneNeverTouchALabelledAppWithoutAUnit(t *testing.T) {
	rt := newFakeRuntime()
	e, _ := newTestEngine(t, rt, twoApps)
	rt.apps["old"] = model.ActualApp{Name: "old", UnitState: model.UnitMissing, Containers: []model.ContainerStatus{{Name: "old", State: "running"}}}
	rt.networks["front"] = model.ActualNetwork{Name: "front", Managed: true, UnitFile: "/units/podcd-front.network", Exists: true, Attached: []string{"old"}}

	named, err := e.Remove(context.Background(), []string{"old"}, false)
	if err != nil {
		t.Fatal(err)
	}
	all, err := e.Remove(context.Background(), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	pruned, err := e.Prune(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, res := range []RemoveResult{named, all, pruned} {
		if strings.Join(res.Unverified, ",") != "old" || slices.Contains(res.Removed, "old") {
			t.Fatalf("want old reported as not verified, got %+v", res)
		}
	}
	if slices.Contains(rt.removed, "old") {
		t.Fatalf("runtime.Remove was called for an application only labels name: %v", rt.removed)
	}
	for _, res := range []RemoveResult{all, pruned} {
		if len(rt.networksRemoved) > 0 || strings.Join(res.InUse, ",") != `front (container "old" is attached)` {
			t.Fatalf("want front left and reported as in use, with why, got removed %v, in use %v", rt.networksRemoved, res.InUse)
		}
	}
}

// remove --all leaves a network something that stays on the host uses: a hand-made unit, an application whose removal
// is refused, a container that is not podcd's. It removes the others.
func TestRemoveAllLeavesTheNetworksOfWhatStays(t *testing.T) {
	rt := newFakeRuntime()
	e, _ := newTestEngine(t, rt, twoApps)
	rt.onHost("api")
	for _, n := range []string{"byhand", "refused", "attached", "free"} {
		rt.networks[n] = model.ActualNetwork{Name: n, Managed: true, UnitFile: "/units/" + renderer.NetworkFileName(n), Exists: true}
	}
	rt.apps["legacy"] = model.ActualApp{Name: "legacy", UnitFile: "/units/podcd-legacy.kube", UnitContent: []byte("[Kube]\nNetwork=" + renderer.NetworkFileName("byhand") + "\n")}
	rt.apps["twice"] = model.ActualApp{Name: "twice", Managed: true, UnitFile: "/units/podcd-twice.kube", Conflict: "two unit files",
		UnitContent: []byte("[Kube]\nNetwork=" + renderer.NetworkFileName("refused") + "\n")}
	n := rt.networks["attached"]
	n.Attached = []string{"stray"}
	rt.networks["attached"] = n

	_, candidates, _, err := e.RemoveCandidates(context.Background(), nil, true)
	if err != nil || strings.Join(candidates, ",") != "free" {
		t.Fatalf("want only free offered for removal, got %v, %v", candidates, err)
	}
	res, err := e.Remove(context.Background(), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(rt.networksRemoved, ",") != "free" || strings.Join(res.Networks, ",") != "free" || strings.Join(res.InUse, ", ") != `attached (container "stray" is attached), byhand (application legacy uses it), refused (application twice uses it)` {
		t.Fatalf("want free removed and the others reported as in use, got removed %v, result %+v", rt.networksRemoved, res)
	}
}

func TestRemoveReportsNamesThatDoNotExist(t *testing.T) {
	rt := newFakeRuntime()
	e, _ := newTestEngine(t, rt, twoApps)

	res, err := e.Remove(context.Background(), []string{"never-existed"}, false)
	if err != nil {
		t.Fatalf("a name that is not there is not a failure: %v", err)
	}
	if strings.Join(res.NotFound, ",") != "never-existed" {
		t.Fatalf("got %+v", res)
	}
}

func TestRemoveContinuesPastAFailureAndReportsIt(t *testing.T) {
	rt := newFakeRuntime()
	e, _ := newTestEngine(t, rt, twoApps)
	if _, err := e.Reconcile(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}
	rt.removeErr = map[string]error{"api": errors.New("unit is busy")}

	res, err := e.Remove(context.Background(), []string{"api", "web"}, false)
	if err != nil {
		t.Fatalf("a per-application failure is reported on the result, not as a call error: %v", err)
	}
	if res.Err() == nil {
		t.Fatal("a failed removal must be reported as an error")
	}
	if res.OK() {
		t.Fatal("OK() must be false when something failed")
	}
	if res.Failed["api"] == nil || !strings.Contains(res.Failed["api"].Error(), "unit is busy") {
		t.Fatalf("api's failure was not recorded: %+v", res.Failed)
	}
	if strings.Join(res.Removed, ",") != "web" {
		t.Fatalf("web should still have been removed despite api failing: %+v", res.Removed)
	}

	st, _ := e.store.Load()
	if _, ok := st.Applications["api"]; !ok {
		t.Error("api failed to remove; it must still be in local state")
	}
	if _, ok := st.Applications["web"]; ok {
		t.Error("web was removed; it must be forgotten")
	}
}

func TestRemoveWithNothingToDoIsANoOp(t *testing.T) {
	rt := newFakeRuntime()
	e, _ := newTestEngine(t, rt, twoApps)

	res, err := e.Remove(context.Background(), nil, false)
	if err != nil || !res.Empty() {
		t.Fatalf("no names and all=false should do nothing: %+v, %v", res, err)
	}
}

func TestRemoveHoldsTheReconcileLock(t *testing.T) {
	rt := newFakeRuntime()
	e, _ := newTestEngine(t, rt, twoApps)

	lock, err := Acquire(e.cfg.LockPath())
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()

	if _, err := e.Remove(context.Background(), []string{"api"}, false); err == nil ||
		!strings.Contains(err.Error(), "another pass or podcd command") {
		t.Fatalf("remove must not run alongside a reconcile, got: %v", err)
	}
}

func TestRemoveCandidatesAllListsOnlyManagedNamesSorted(t *testing.T) {
	rt := newFakeRuntime()
	e, _ := newTestEngine(t, rt, twoApps)
	if _, err := e.Reconcile(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}
	rt.apps["theirs"] = model.ActualApp{Name: "theirs", Managed: false}

	got, _, _, err := e.RemoveCandidates(context.Background(), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "api,web" {
		t.Fatalf("got %v", got)
	}
}

// Prune consults Git: it removes what the repository no longer declares for
// this host, and only that.
func TestPruneRemovesOnlyWhatGitNoLongerDeclares(t *testing.T) {
	rt := newFakeRuntime()
	e, repoDir := newTestEngine(t, rt, twoApps)
	if _, err := e.Reconcile(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}

	// Git drops web; api stays.
	writeRepo(t, repoDir, oneApp)

	names, _, _, err := e.PruneCandidates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(names, ",") != "web" {
		t.Fatalf("only web is gone from Git, got candidates %v", names)
	}

	res, err := e.Prune(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.Removed, ",") != "web" || !res.OK() {
		t.Fatalf("got %+v", res)
	}
	if strings.Join(rt.removed, ",") != "web" {
		t.Fatalf("runtime.Remove should have been called for web only: %v", rt.removed)
	}
	actual, _ := rt.Inspect(context.Background())
	if _, ok := actual.Apps["api"]; !ok {
		t.Fatal("api is still declared in Git and must survive a prune")
	}
}

// An application Git still declares is never pruned, whatever state it is in.
func TestPruneLeavesEverythingStillInGitAlone(t *testing.T) {
	rt := newFakeRuntime()
	e, _ := newTestEngine(t, rt, twoApps)
	if _, err := e.Reconcile(context.Background(), Options{}); err != nil {
		t.Fatal(err)
	}
	// Even a stopped one.
	stopped := rt.apps["web"]
	stopped.UnitState = model.UnitInactive
	rt.apps["web"] = stopped

	res, err := e.Prune(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !res.Empty() || len(rt.removed) != 0 {
		t.Fatalf("nothing left Git, so nothing should be pruned: %+v removed=%v", res, rt.removed)
	}
}

// A unit podcd does not manage is invisible to prune, even though Git does
// not declare it either.
func TestPruneNeverTouchesAnUnmanagedUnit(t *testing.T) {
	rt := newFakeRuntime()
	e, _ := newTestEngine(t, rt, twoApps)
	rt.apps["theirs"] = model.ActualApp{Name: "theirs", Managed: false, UnitFile: "/units/podcd-theirs.kube", UnitState: model.UnitActive}

	names, _, _, err := e.PruneCandidates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if n == "theirs" {
			t.Fatal("an unmanaged unit must never be a prune candidate")
		}
	}
}

// Prune needs Git. Without it there is no way to know what is still wanted,
// so it must refuse rather than guess - that is what remove is for.
func TestPruneFailsWhenGitIsUnreachable(t *testing.T) {
	rt := newFakeRuntime()
	e, _ := newTestEngine(t, rt, twoApps)
	e.source.Repos[0].URL = "/nonexistent/repo"

	if _, _, _, err := e.PruneCandidates(context.Background()); err == nil {
		t.Fatal("prune must fail when the repository cannot be read")
	}
	if len(rt.removed) != 0 {
		t.Fatalf("nothing may be removed when Git is unknown: %v", rt.removed)
	}
}

// prune, remove --all and remove <app> refuse an application or network whose unit files conflict: the
// runtime would remove one file and leave the other. Nothing reaches the runtime's Remove.
func TestRemovePathsRefuseConflictingUnitFiles(t *testing.T) {
	rt := newFakeRuntime()
	rt.apps["gone"] = model.ActualApp{Name: "gone", Managed: true, Conflict: "two unit files: a and b; remove one"}
	rt.networks["oldnet"] = model.ActualNetwork{Name: "oldnet", Managed: true, Conflict: "two unit files: c and d; remove one"}
	e, _ := newTestEngine(t, rt, twoApps)

	for name, run := range map[string]func() (RemoveResult, error){
		"prune":       func() (RemoveResult, error) { return e.Prune(context.Background()) },
		"remove all":  func() (RemoveResult, error) { return e.Remove(context.Background(), nil, true) },
		"remove gone": func() (RemoveResult, error) { return e.Remove(context.Background(), []string{"gone"}, false) },
	} {
		res, err := run()
		if err != nil || res.Failed["gone"] == nil || len(rt.removed)+len(rt.networksRemoved) != 0 {
			t.Fatalf("%s: err %v, result %+v, removed %v %v", name, err, res, rt.removed, rt.networksRemoved)
		}
		if name != "remove gone" && res.Failed["network oldnet"] == nil {
			t.Fatalf("%s: oldnet not refused: %+v", name, res)
		}
	}
}

// A prune keeps a network Git dropped by what the units on the host reference, never by name.
func TestPruneKeepsANetworkByReferenceNotByName(t *testing.T) {
	for _, c := range []struct {
		name, unit string
		kept       bool
	}{
		{"front", "[Kube]\nYaml=/srv/front.yaml\n# podcd-front.network\n", false},                              // looks like front, not on it
		{"legacy", "[Kube]\nYaml=/srv/legacy.yaml\nNetwork=" + renderer.NetworkFileName("front") + "\n", true}, // on front
	} {
		rt := newFakeRuntime()
		e, _ := newTestEngine(t, rt, oneApp)
		rt.networks["front"] = model.ActualNetwork{Name: "front", Managed: true, UnitFile: "/units/podcd-front.network", Exists: true}
		rt.apps[c.name] = model.ActualApp{Name: c.name, UnitFile: "/units/" + renderer.KubeFileName(c.name), UnitContent: []byte(c.unit), UnitState: model.UnitActive}
		apps, networks, _, err := e.PruneCandidates(context.Background())
		if err != nil || len(apps) != 0 || slices.Contains(networks, "front") == c.kept {
			t.Errorf("foreign %s: want front kept %v, got apps %v, networks %v, %v", c.name, c.kept, apps, networks, err)
		}
	}
}

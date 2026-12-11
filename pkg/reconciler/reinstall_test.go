package reconciler

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/podcd/podcd/pkg/model"
)

// A reinstall keeps ownership: a fresh engine on the same unitDir and stateDir, state.json gone, knows every
// application by its unit file or its update marker. A healthy one is not stopped, a broken one is tried as podcd's
// own, and an interrupted update puts its previous version back first.
func TestAReinstallKeepsOwnership(t *testing.T) {
	fx := newMxFixture(t)
	reinstall := func(t *testing.T, r *mxRun) model.Plan {
		t.Helper()
		e := newMxEngine(t, fx, r.h, mxBranch(r.c.net, r.c.git))
		e.cfg.RetryLimit = r.c.limit
		r.e, r.store = e, e.store.(*mxStore) // an empty store: state.json is gone
		res, err := e.Plan(context.Background())
		if err != nil {
			t.Fatalf("plan after the reinstall: %v", err)
		}
		for _, name := range []string{"api", "cache", "web"} {
			if a := res.Actual.Apps[name]; !a.Managed || a.Conflict != "" {
				t.Fatalf("%s: want it managed after the reinstall, got %+v", name, a)
			}
		}
		return res.Plan
	}
	action := func(plan model.Plan, app string) model.Action {
		i := slices.IndexFunc(plan.Actions, func(a model.Action) bool { return a.Kind == model.KindApplication && a.App == app })
		if i < 0 {
			return model.Action{}
		}
		return plan.Actions[i]
	}
	for _, rt := range mxRuntimes {
		t.Run(rt+"/healthy", func(t *testing.T) {
			r := newMxRun(t, fx, mxCell{rt: rt, op: "reconcile", net: "none", host: "running", git: "none", out: "ok", limit: 1})
			h := r.h
			r.pass("reconcile") // the deploy
			api, cache, web := h.apps["api"].ctr, h.apps["cache"].ctr, h.apps["web"].ctr
			plan := reinstall(t, r)
			if slices.ContainsFunc(plan.Actions, func(a model.Action) bool { return a.Type != model.ActionNoOp }) {
				t.Fatalf("want nothing planned, got %+v", plan.Actions)
			}
			r.pass("reconcile")
			if r.lastErr != "" || len(h.calls) > 0 || h.apps["api"].ctr != api || h.apps["cache"].ctr != cache || h.apps["web"].ctr != web || len(r.violations) > 0 {
				t.Fatalf("want nothing touched, got calls %v, error %q, %v", h.calls, r.lastErr, r.violations)
			}
		})
		t.Run(rt+"/broken", func(t *testing.T) {
			r := newMxRun(t, fx, mxCell{rt: rt, op: "reconcile", net: "none", host: "degraded", git: "update", out: "rolled-back", limit: 1})
			h := r.h
			r.pass("reconcile") // degraded: skipped, its record kept
			if strings.Contains(strings.Join(h.calls, ","), "apply api") || r.records()["api"].Attempts == 0 {
				t.Fatalf("want api degraded and skipped before the reinstall, got calls %v, records %+v", h.calls, r.records())
			}
			old := h.apps["api"].ctr.spec
			if a := action(reinstall(t, r), "api"); a.Type != model.ActionUpdate {
				t.Fatalf("want api's update planned as for any managed application, got %+v", a)
			}
			r.pass("reconcile")
			if !strings.Contains(strings.Join(h.calls, ","), "apply api") || strings.Contains(r.lastErr, "conflict") || strings.Contains(r.lastErr, model.NotVerified) ||
				h.apps["api"].ctr == nil || h.apps["api"].ctr.spec != old || h.apps["api"].ctr.state != "running" || r.records()["api"].Attempts != 1 {
				t.Fatalf("want the update tried, rolled back to the running version and counted from one: calls %v, error %q, records %+v", h.calls, r.lastErr, r.records())
			}
		})
	}
	t.Run("podman/interrupted", func(t *testing.T) {
		r := newMxRun(t, fx, mxCell{rt: "podman", op: "reconcile", net: "none", host: "interrupted", git: "none", out: "ok", limit: 1})
		h := r.h
		plan := reinstall(t, r)
		res, _ := r.e.Plan(context.Background())
		if a := res.Actual.Apps["api"]; !strings.HasPrefix(a.UnitFileHash, model.InterruptedUpdate) || len(a.PreviousUnit) == 0 {
			t.Fatalf("want api recovering, its marker read, got %+v", a)
		}
		if a := action(plan, "api"); a.Type != model.ActionUpdate || a.Reason != "an update was cut short; podcd restores the previous version first" {
			t.Fatalf("want the recovery planned, got %+v", a)
		}
		r.pass("reconcile")
		if r.lastErr != "" || h.apps["api"].marker != nil || !r.runsGit("api") || !slices.Contains(h.calls, "apply api "+model.ShortRev(h.apps["api"].ctr.spec)) || len(r.violations) > 0 {
			t.Fatalf("want the previous version back and no marker left: %q, %v\n%s", r.lastErr, r.violations, strings.Join(r.log, "\n"))
		}
	})
}

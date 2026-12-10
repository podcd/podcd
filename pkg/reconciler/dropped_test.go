package reconciler

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/podcd/podcd/pkg/model"
)

// An application Git dropped while pruning is off: its interrupted update is put back once, then podcd leaves it
// alone, with or without state.json, its unit file or its labels. A later subnet change of its network is held: the
// network, and cache on it, wait with a reason in the pass error, the plan and the status, and the repository stays
// behind.
func TestADroppedAppIsLeftAlone(t *testing.T) {
	fx := newMxFixture(t)
	held := `network "front" must be recreated, but refused or foreign application api uses it; waiting until it leaves`
	for _, variant := range []string{"as-is", "state-gone", "labels-gone", "unit-gone", "unit-and-labels-gone"} {
		t.Run(variant, func(t *testing.T) {
			c := mxCell{rt: "podman", op: "reconcile", net: "none", host: "interrupted", git: "delete-keep", out: "ok", limit: 1}
			h := newMxHost(false)
			r := &mxRun{c: c, h: h, retriedAt: map[string]time.Duration{}}
			use := func(net string) {
				branch := mxBranch(net, "delete-keep")
				e := newMxEngine(t, fx, h, branch)
				if r.store != nil {
					e.store = r.store
				}
				prune := false
				e.cfg.Prune = &prune
				r.e, r.store, r.desired = e, e.store.(*mxStore), fx.after[branch]
				h.subnets = map[string]bool{}
				for _, n := range r.desired.Networks {
					h.subnets[n.Subnet] = true
				}
			}
			use("none")
			fx.seed(t, c, h, r.store)

			r.pass("reconcile") // the marker's version goes back
			if a := h.apps["api"]; a.marker != nil || a.ctr == nil || a.ctr.state != "running" || !r.recovered {
				t.Fatalf("want api's previous version back and its marker gone: %s", h.snapshot())
			}
			api := h.apps["api"]
			switch variant {
			case "state-gone":
				r.store.data = nil
			case "labels-gone": // no container says it is podcd's; touching it is a violation
				api.foreign = true
			case "unit-gone":
				api.unit, api.ctr.orphan = nil, true
			case "unit-and-labels-gone":
				api.unit, api.ctr.orphan, api.foreign = nil, true, true
			}
			for range 2 {
				r.pass("reconcile")
			}
			use("subnet") // Git changes front's subnet; api still runs on front
			r.pass("reconcile")
			first := r.lastErr
			for range 2 {
				r.pass("reconcile")
			}

			if variant == "unit-and-labels-gone" {
				// Invisible to podcd: the host refuses the recreate while api's container is on front, and api runs on.
				// cache, podcd's own, is stopped with the network service until the next pass restarts it.
				apiViolations := slices.DeleteFunc(slices.Clone(r.violations), func(v string) bool { return !strings.Contains(v, "api") })
				if api.ctr == nil || api.ctr.state != "running" || len(apiViolations) > 0 || !strings.Contains(first, "network front is being used by api") {
					t.Errorf("want api running, never touched, the recreate refused: %v, %s", apiViolations, first)
				}
				return
			}
			if api.ctr == nil || api.ctr.state != "running" || len(r.violations) > 0 {
				t.Fatalf("want api running, never touched: %v\n%s", r.violations, strings.Join(r.log, "\n"))
			}
			if !strings.Contains(r.lastErr, held) || !strings.Contains(r.lastErr, `application "cache": `+held) {
				t.Errorf("pass error: want front and cache held, got %s", r.lastErr)
			}
			res, err := r.e.Plan(context.Background())
			if err == nil || !strings.Contains(err.Error(), held) || slices.ContainsFunc(res.Plan.Actions, func(a model.Action) bool {
				return (a.App == "api" || a.App == "front") && a.Type != model.ActionNoOp
			}) {
				t.Errorf("plan: want front held and api left alone, got %v, %v", describeActions(res.Plan.Actions), err)
			}
			s, _ := r.e.Status(context.Background())
			if f := s.State.LastFailure; f == nil || !strings.Contains(f.Error, held) || !s.State.LastAttempt.At.Equal(f.At) {
				t.Errorf("status: want the last attempt failed with the hold, got %+v", f)
			}
			var b strings.Builder
			if err := r.e.WriteMetrics(&b, "test"); err != nil || !strings.Contains(b.String(), `podcd_repository_behind{repository="infra"} 1`) {
				t.Errorf("metrics: want behind 1: %v\n%s", err, b.String())
			}
		})
	}
}

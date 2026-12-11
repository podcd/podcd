package cli

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	sigyaml "sigs.k8s.io/yaml"

	"github.com/podcd/podcd/pkg/model"
	"github.com/podcd/podcd/pkg/reconciler"
	"github.com/podcd/podcd/pkg/state"
)

func printStatus(env *environment, st reconciler.Status) {
	w := table(env.out)
	fmt.Fprintf(w, "host\t%s\t(%s)\n", st.Identity.Host, st.Identity.Source)
	runtimeNote := "available"
	if !st.Available {
		runtimeNote = "UNAVAILABLE: " + st.Why
	}
	fmt.Fprintf(w, "runtime\t%s\t(%s)\n", st.Runtime, runtimeNote)
	fmt.Fprintf(w, "config\t%s\t\n", st.Config)
	fmt.Fprintf(w, "state\t%s\t\n", env.engine.Store().Path())
	w.Flush()

	fmt.Fprintln(env.out, "\nrepository")
	w = table(env.out)
	r := st.Repo
	rev := ""
	if st.State.LastSuccess != nil {
		rev = model.ShortRev(st.State.LastSuccess.Revisions[r.Name])
	}
	fmt.Fprintf(w, "  %s\t%s\t%s\t%s\n", r.Name, r.URL, r.Revision, rev)
	w.Flush()

	fmt.Fprintln(env.out, "\nlast reconcile")
	w = table(env.out)
	fmt.Fprintf(w, "  success\t%s\t%s\n", attemptTime(st.State.LastSuccess), attemptDetail(st.State.LastSuccess))
	fmt.Fprintf(w, "  failure\t%s\t%s\n", attemptTime(st.State.LastFailure), attemptDetail(st.State.LastFailure))
	if st.State.FailureCount > 0 {
		fmt.Fprintf(w, "  failing\t%d consecutive failure(s)\t\n", st.State.FailureCount)
	}
	w.Flush()

	fmt.Fprintln(env.out, "\napplications")
	if len(st.Actual.Apps) == 0 {
		fmt.Fprintln(env.out, "  (none)")
	} else {
		w = table(env.out)
		fmt.Fprintln(w, "  APP\tUNIT\tCONTAINERS\tRESTARTS\tIMAGE\tLAST HEALTH\tAPPLIED")
		for _, name := range st.Actual.Names() {
			a := st.Actual.Apps[name]
			rec := st.State.Applications[name]
			owner := ""
			switch {
			case a.Unverified():
				owner = " (ownership not verified)"
			case !a.Managed:
				owner = " (not managed by podcd)"
			}
			if a.Conflict != "" {
				owner += " (" + a.Conflict + ")"
			}
			fmt.Fprintf(w, "  %s\t%s%s\t%s\t%s\t%s\t%s\t%s\n",
				name, string(a.UnitState), owner, containerSummary(a),
				restartSummary(a),
				dash(shortImage(cmp.Or(rec.Image, a.ContainerImage))),
				dash(rec.Health), dash(rec.AppliedAt))
		}
		w.Flush()
	}

	printOutOfSync(env.out, st)

	if len(st.Actual.Networks) == 0 {
		return
	}
	fmt.Fprintln(env.out, "\nnetworks")
	w = table(env.out)
	fmt.Fprintln(w, "  NETWORK\tUNIT\tPODMAN")
	for _, name := range st.Actual.NetworkNames() {
		n := st.Actual.Networks[name]
		owner := ""
		if !n.Managed {
			owner = " (not managed by podcd)"
		}
		if n.Conflict != "" {
			owner += " (" + n.Conflict + ")"
		}
		if len(n.Attached) > 0 {
			owner += " (attached, not podcd's: " + strings.Join(n.Attached, ", ") + ")"
		}
		exists := "missing"
		if n.Exists {
			exists = "exists"
		}
		fmt.Fprintf(w, "  %s\t%s%s\t%s\n", name, string(n.UnitState), owner, exists)
	}
	w.Flush()
	printRetained(env.out, st.State.Retained)
}

// printRetained lists the networks the last pass left as they are, held or kept, with why, as podcd plan does.
func printRetained(w io.Writer, retained map[string]string) {
	for _, name := range slices.Sorted(maps.Keys(retained)) {
		fmt.Fprintf(w, "  = network %s - %s\n", name, retained[name])
	}
}

// printOutOfSync lists applications whose update to the version in Git failed and was rolled back.
func printOutOfSync(out io.Writer, st reconciler.Status) {
	var w *tabwriter.Writer
	for _, name := range slices.Sorted(maps.Keys(st.State.Applications)) {
		rec := st.State.Applications[name]
		o := rec.OutOfSync
		if o == nil {
			continue
		}
		if w == nil {
			fmt.Fprintln(out, "\nout of sync")
			w = table(out)
		}
		verdict := "retrying"
		if reconciler.Degraded(rec, st.RetryLimit) {
			verdict = "DEGRADED, previous version runs"
		}
		if _, ok := st.Actual.Apps[name]; !ok && st.Actual.Apps != nil {
			verdict = "not on this host: created every pass"
		}
		lines := strings.Split(o.Error, "\n")
		fmt.Fprintf(w, "  %s\t%s\t%d failed of 1+%d\t%s\t%s (%s)\n", name, verdict, o.Attempts, st.RetryLimit,
			model.ShortRev(o.SpecHash), lines[0], lines[len(lines)-1])
	}
	if w != nil {
		_ = w.Flush()
	}
}

func printPlan(w io.Writer, res reconciler.Result) {
	fmt.Fprintf(w, "plan for %s at %s\n", res.Desired.Host, res.Desired.RevisionString())
	for _, r := range res.Offline {
		fmt.Fprintf(w, "  warning: podcd could not refresh repository %q and uses the commit already on disk\n", r)
	}
	for _, a := range res.Plan.Actions {
		if a.Type == model.ActionNoOp && a.Kind == model.KindApplication && res.Actual.Apps[a.App].UnitState == model.UnitRestarting {
			fmt.Fprintf(w, "  warning: %s %s\n", a.App, a.Reason)
		}
	}
	// What Git does not name and podcd leaves alone: extraneous and unverified applications, held networks.
	for _, a := range res.Plan.Actions {
		if a.Type == model.ActionNoOp && !inGit(res.Desired, a) {
			fmt.Fprintf(w, "  = %s - %s\n", a.Subject(), a.Reason)
		}
	}
	changes := res.Plan.Changes()
	degraded := 0
	for _, a := range res.Plan.Actions {
		if a.Type == model.ActionNoOp && a.Degraded != "" {
			degraded++
			fmt.Fprintf(w, "  ! degraded %s - %s\n", a.App, a.Degraded)
		}
	}
	if len(changes) == 0 && degraded == 0 {
		fmt.Fprintf(w, "  no changes (%d application(s) and %d network(s) already match Git)\n", len(res.Desired.Applications), len(res.Desired.Networks))
		return
	}
	for _, a := range changes {
		destructive := ""
		if a.Destructive {
			destructive = "  [destructive]"
		}
		fmt.Fprintf(w, "  %s %s - %s%s\n", actionSymbol(a.Type), a.Subject(), a.Reason, destructive)
		if a.Degraded != "" {
			fmt.Fprintf(w, "      degraded: %s\n", a.Degraded)
		}
		for _, d := range a.Details {
			fmt.Fprintf(w, "      %s\n", d)
		}
	}
	fmt.Fprintf(w, "%d change(s)\n", len(changes))
}

func printHealth(w io.Writer, results []model.Health) {
	if len(results) == 0 {
		return
	}
	sorted := slices.Clone(results)
	slices.SortFunc(sorted, func(a, b model.Health) int { return cmp.Compare(a.App, b.App) })
	fmt.Fprintln(w, "health")
	tw := table(w)
	for _, h := range sorted {
		fmt.Fprintf(tw, "  %s\t%s\t%s\n", h.App, h.Status, h.Message)
	}
	tw.Flush()
}

// table is the aligned two-space-gap writer every listing uses.
func table(w io.Writer) *tabwriter.Writer { return tabwriter.NewWriter(w, 0, 0, 2, ' ', 0) }

func actionSymbol(t model.ActionType) string {
	switch t {
	case model.ActionCreate:
		return "+ create"
	case model.ActionUpdate:
		return "~ update"
	case model.ActionDelete:
		return "- delete"
	case model.ActionRestart:
		return "> restart"
	default:
		return "= noop"
	}
}

type outputFormat string

func (o *outputFormat) String() string { return string(*o) }
func (o *outputFormat) Type() string   { return "format" }

func (o *outputFormat) Set(v string) error {
	switch v {
	case "json", "yaml":
		*o = outputFormat(v)
		return nil
	}
	return fmt.Errorf("must be json or yaml")
}

func (o *outputFormat) addFlag(cmd *cobra.Command) {
	cmd.Flags().VarP(o, "output", "o", "output format: json or yaml")
}

// write encodes v; yaml goes through JSON so json tags (and secret redaction) apply.
func (o outputFormat) write(w io.Writer, v any) error {
	switch o {
	case "yaml":
		j, err := json.Marshal(v)
		if err != nil {
			return err
		}
		y, err := sigyaml.JSONToYAML(j)
		if err != nil {
			return err
		}
		_, err = w.Write(y)
		return err
	default:
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
}

func attemptTime(a *state.Attempt) string {
	if a == nil || a.At.IsZero() {
		return "never"
	}
	return fmt.Sprintf("%s (%s ago)", a.At.Format(time.RFC3339), time.Since(a.At).Round(time.Second))
}

func attemptDetail(a *state.Attempt) string {
	switch {
	case a == nil:
		return ""
	case a.Error != "":
		return firstLine(a.Error)
	case len(a.Actions) > 0:
		return strings.Join(a.Actions, ", ")
	default:
		return "no changes"
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i] + " ..."
	}
	return s
}

func shortImage(s string) string {
	if i := strings.Index(s, "@sha256:"); i > 0 && len(s) > i+20 {
		return s[:i+20] + "..."
	}
	return s
}

func portList(ports []model.Port) string {
	if len(ports) == 0 {
		return "-"
	}
	parts := make([]string, 0, len(ports))
	for _, p := range ports {
		parts = append(parts, fmt.Sprintf("%d→%d", p.Host, p.Container))
	}
	return strings.Join(parts, ",")
}

func countUnhealthy(results []model.Health) int {
	n := 0
	for _, h := range results {
		if !h.OK() {
			n++
		}
	}
	return n
}

func dash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// containerSummary: "2/2", "1/2", "2/2 (starting)".
func containerSummary(a model.ActualApp) string {
	if len(a.Containers) == 0 {
		return dash(a.ContainerState)
	}
	running := 0
	var flagged []string
	for _, c := range a.Containers {
		if c.State == "running" {
			running++
		}
		if c.Health == "unhealthy" || c.Health == "starting" {
			flagged = append(flagged, c.Health)
		}
	}
	out := fmt.Sprintf("%d/%d", running, len(a.Containers))
	if len(flagged) > 0 {
		out += " (" + strings.Join(slices.Compact(slices.Sorted(slices.Values(flagged))), ", ") + ")"
	}
	return out
}

// restartSummary is the total restart count across the workload's containers.
func restartSummary(a model.ActualApp) string {
	out := "-"
	if len(a.Containers) > 0 {
		n := 0
		for _, c := range a.Containers {
			n += c.Restarts
		}
		out = strconv.Itoa(n)
	}
	if a.UnitRestarts > 0 {
		out += fmt.Sprintf(" (unit %d)", a.UnitRestarts)
	}
	return out
}

// inGit reports whether the action's application or network is in the desired state.
func inGit(d model.DesiredState, a model.Action) bool {
	if a.Kind == model.KindNetwork {
		return slices.ContainsFunc(d.Networks, func(n model.Network) bool { return n.Name == a.App })
	}
	_, ok := d.App(a.App)
	return ok
}

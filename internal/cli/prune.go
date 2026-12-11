package cli

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/podcd/podcd/pkg/reconciler"
)

func newRemoveCommand(f *configFlags) *cobra.Command {
	var all, yes bool
	cmd := &cobra.Command{
		Use:     "remove [name...]",
		Aliases: []string{"rm"},
		Short:   "stop and remove applications directly, without consulting Git",
		Long: "Stops and removes applications right now, by name or with --all, whether or not the\n" +
			"repository is reachable. remove does not read Git, so an application Git still declares\n" +
			"comes back on the next reconcile. To remove only what Git no longer declares, use prune.",
		Args: cobra.ArbitraryArgs,
		RunE: withEngineArgs(f, func(ctx context.Context, env *environment, cmd *cobra.Command, names []string) error {
			if len(names) == 0 && !all {
				return fmt.Errorf("name one or more applications, or pass --all")
			}
			candidates, networks, _, err := env.engine.RemoveCandidates(ctx, names, all)
			if err != nil {
				return err
			}
			if len(candidates) == 0 && len(networks) == 0 {
				fmt.Fprintln(env.out, "nothing to remove")
				return nil
			}
			fmt.Fprintln(env.out, "will stop and remove:")
			printCandidates(env.out, candidates, networks)
			if !yes && !confirm(cmd, fmt.Sprintf("Remove %s?", countItems(candidates, networks))) {
				fmt.Fprintln(cmd.ErrOrStderr(), "aborted")
				return nil
			}

			res, err := env.engine.Remove(ctx, names, all)
			printRemoveResult(env.out, res)
			if err != nil {
				return err
			}
			return res.Err()
		}),
	}
	cmd.Flags().BoolVar(&all, "all", false, "remove every application podcd manages")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "remove without asking")
	return cmd
}

func newPruneCommand(f *configFlags) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "prune",
		Short: "remove what podcd manages here but Git no longer declares",
		Long: "Fetches the repository, compares it with the host, and removes the managed applications\n" +
			"Git no longer declares for this host. That is the same set a reconcile would delete, but\n" +
			"prune changes nothing else. prune never touches applications still in Git or units podcd\n" +
			"does not manage. To remove an application regardless of Git, use remove.",
		Args: cobra.NoArgs,
		RunE: withEngineArgs(f, func(ctx context.Context, env *environment, cmd *cobra.Command, _ []string) error {
			candidates, networks, actual, err := env.engine.PruneCandidates(ctx)
			if err != nil {
				return err
			}
			if len(candidates) == 0 && len(networks) == 0 {
				fmt.Fprintln(env.out, "nothing to prune: everything podcd manages here is still declared in Git")
				printRemoveResult(env.out, reconciler.RemoveResult{Unverified: reconciler.Unverified(actual)})
				return nil
			}
			fmt.Fprintln(env.out, "no longer declared in Git, will stop and remove:")
			printCandidates(env.out, candidates, networks)
			if !yes && !confirm(cmd, fmt.Sprintf("Remove %s?", countItems(candidates, networks))) {
				fmt.Fprintln(cmd.ErrOrStderr(), "aborted")
				return nil
			}

			res, err := env.engine.Prune(ctx)
			printRemoveResult(env.out, res)
			if err != nil {
				return err
			}
			return res.Err()
		}),
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "prune without asking")
	return cmd
}

// printCandidates lists what a removal would act on, networks marked as such.
func printCandidates(w io.Writer, apps, networks []string) {
	for _, n := range apps {
		fmt.Fprintln(w, "  "+n)
	}
	for _, n := range networks {
		fmt.Fprintln(w, "  network "+n)
	}
}

// countItems phrases "3 application(s) and 1 network(s)" for a prompt.
func countItems(apps, networks []string) string {
	s := fmt.Sprintf("%d application(s)", len(apps))
	if len(networks) > 0 {
		s += fmt.Sprintf(" and %d network(s)", len(networks))
	}
	return s
}

func printRemoveResult(w io.Writer, res reconciler.RemoveResult) {
	if len(res.Removed) > 0 {
		fmt.Fprintln(w, "removed: "+strings.Join(res.Removed, ", "))
	}
	if len(res.Networks) > 0 {
		fmt.Fprintln(w, "removed networks: "+strings.Join(res.Networks, ", "))
	}
	if len(res.Skipped) > 0 {
		fmt.Fprintln(w, "not managed by podcd, left alone: "+strings.Join(res.Skipped, ", "))
	}
	if len(res.Unverified) > 0 {
		fmt.Fprintln(w, "ownership not verified, left alone: "+strings.Join(res.Unverified, ", ")+" (podcd plan lists what is left of each)")
	}
	if len(res.InUse) > 0 {
		fmt.Fprintln(w, "networks in use, left alone: "+strings.Join(res.InUse, ", "))
	}
	if len(res.NotFound) > 0 {
		fmt.Fprintln(w, "not found: "+strings.Join(res.NotFound, ", "))
	}
	names := make([]string, 0, len(res.Failed))
	for name := range res.Failed {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Fprintf(w, "failed: %s: %v\n", name, res.Failed[name])
	}
}

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/podcd/podcd/pkg/config"
	"github.com/podcd/podcd/pkg/reconciler"
)

func newStatusCommand(f *configFlags) *cobra.Command {
	var out outputFormat
	cmd := &cobra.Command{
		Use:   "status",
		Short: "show what this host runs and when it last reconciled",
		Args:  cobra.NoArgs,
		RunE: withEngine(f, func(ctx context.Context, env *environment) error {
			st, err := env.engine.Status(ctx)
			// Conflicting unit files still leave a status; show it, then fail.
			if err != nil && !errors.As(err, new(*reconciler.ConflictError)) {
				return err
			}
			if out != "" {
				return errors.Join(out.write(env.out, st), err)
			}
			printStatus(env, st)
			return err
		}),
	}
	out.addFlag(cmd)
	return cmd
}

func newPlanCommand(f *configFlags) *cobra.Command {
	var out outputFormat
	cmd := &cobra.Command{
		Use:   "plan",
		Short: "show what a reconcile would change, without changing anything",
		Args:  cobra.NoArgs,
		RunE: withEngine(f, func(ctx context.Context, env *environment) error {
			res, err := env.engine.Plan(ctx)
			// Applications refused on their own still leave a plan for the others; show it, then fail.
			if err != nil && !errors.As(err, new(*config.ProvisioningError)) {
				return err
			}
			if out != "" {
				return errors.Join(out.write(env.out, res.Plan), err)
			}
			printPlan(env.out, res)
			return err
		}),
	}
	out.addFlag(cmd)
	return cmd
}

func newReconcileCommand(f *configFlags) *cobra.Command {
	var out outputFormat
	var dryRun, noPrune bool
	cmd := &cobra.Command{
		Use:     "reconcile",
		Aliases: []string{"apply"},
		Short:   "make this host match Git",
		Args:    cobra.NoArgs,
		RunE: withEngine(f, func(ctx context.Context, env *environment) error {
			opts := reconciler.Options{DryRun: dryRun, Manual: true}
			if noPrune {
				off := false
				opts.Prune = &off
			}
			res, err := env.engine.Reconcile(ctx, opts)
			if out != "" {
				_ = out.write(env.out, map[string]any{
					"plan":    res.Plan,
					"applied": res.Applied,
					"health":  res.Health,
					"offline": res.Offline,
					"error":   errString(err),
				})
				return err
			}
			if err != nil {
				// Show what was attempted before reporting why it stopped.
				if len(res.Applied) > 0 {
					fmt.Fprintln(env.out, "applied before failing:")
					for _, a := range res.Applied {
						fmt.Fprintf(env.out, "  %s %s\n", a.Type, a.App)
					}
				}
				return err
			}
			if dryRun {
				printPlan(env.out, res)
				return nil
			}
			if len(res.Applied) == 0 {
				fmt.Fprintf(env.out, "nothing to do (%d application(s), %s)\n",
					len(res.Desired.Applications), res.Desired.RevisionString())
			} else {
				fmt.Fprintf(env.out, "applied %d change(s) at %s\n", len(res.Applied), res.Desired.RevisionString())
				for _, a := range res.Applied {
					fmt.Fprintf(env.out, "  %s %s - %s\n", actionSymbol(a.Type), a.App, a.Reason)
				}
			}
			printHealth(env.out, res.Health)
			return nil
		}),
	}
	out.addFlag(cmd)
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "show the plan without changing anything")
	cmd.Flags().BoolVar(&noPrune, "no-prune", false, "keep applications Git no longer declares")
	return cmd
}

func newHealthCommand(f *configFlags) *cobra.Command {
	var out outputFormat
	cmd := &cobra.Command{
		Use:   "health",
		Short: "report what the container runtime says about the applications this host runs",
		Args:  cobra.NoArgs,
		RunE: withEngine(f, func(ctx context.Context, env *environment) error {
			// With results, err names the applications left out; the others are still reported.
			results, err := env.engine.Health(ctx)
			if err != nil && results == nil {
				return err
			}
			if out != "" {
				return errors.Join(out.write(env.out, results), err)
			}
			printHealth(env.out, results)
			if n := countUnhealthy(results); n > 0 {
				err = errors.Join(err, fmt.Errorf("%d application(s) are not healthy", n))
			}
			return err
		}),
	}
	out.addFlag(cmd)
	return cmd
}

func newLogsCommand(f *configFlags) *cobra.Command {
	var tail int
	app := "agent" // the agent's own unit is podcd-agent.service, the same shape as an application's
	cmd := &cobra.Command{
		Use:   "logs [application]",
		Short: "show recent log output from the agent or from one application",
		Args:  cobra.MaximumNArgs(1),
		PreRun: func(_ *cobra.Command, args []string) {
			if len(args) == 1 {
				app = args[0]
			}
		},
		RunE: withEngine(f, func(ctx context.Context, env *environment) error {
			text, err := env.engine.Logs(ctx, app, tail)
			if err != nil {
				return err
			}
			fmt.Fprint(env.out, text)
			return nil
		}),
	}
	cmd.Flags().IntVar(&tail, "tail", 50, "number of recent lines to show")
	return cmd
}

func newValidateCommand(f *configFlags) *cobra.Command {
	var out outputFormat
	cmd := &cobra.Command{
		Use:   "validate",
		Short: "fetch Git and compile the configuration for this host",
		Args:  cobra.NoArgs,
		RunE: withEngine(f, func(ctx context.Context, env *environment) error {
			res, err := env.engine.Plan(ctx)
			if err != nil {
				return err
			}
			if out != "" {
				return out.write(env.out, res.Desired)
			}
			d := res.Desired
			fmt.Fprintf(env.out, "host %s (environment %s, groups %s) at %s\n",
				d.Host, dash(d.Environment), dash(strings.Join(d.Groups, ",")), d.RevisionString())
			w := table(env.out)
			fmt.Fprintln(w, "  APP\tIMAGE\tPORTS\tFROM")
			for _, a := range d.Applications {
				image := fmt.Sprintf("%d image(s): %s", len(a.ImageList()), shortImage(a.Image))
				fmt.Fprintf(w, "  %s\t%s\t%s\t%s\n", a.Name, image, portList(a.Ports), strings.Join(a.Origins, " → "))
			}
			w.Flush()
			fmt.Fprintf(env.out, "%d application(s); configuration is valid\n", len(d.Applications))
			return nil
		}),
	}
	out.addFlag(cmd)
	return cmd
}

func newRunCommand(f *configFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "run",
		Aliases: []string{"agent"},
		Short:   "reconcile in a loop (this is what the systemd service runs)",
		Args:    cobra.NoArgs,
		RunE: withEngine(f, func(ctx context.Context, env *environment) error {
			if env.cfg.MetricsEnabled {
				startMetrics(ctx, env)
			}
			printBanner(os.Stderr, env.cfg.LogFormat) // set up: the agent runs from here
			return env.engine.Run(ctx)
		}),
	}
	f.addConfigFlag(cmd)
	return cmd
}

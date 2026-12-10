package cli

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/podcd/podcd/pkg/identity"
)

func newIdentityCommand(f *configFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "identity",
		Short: "this installation's identity",
		Args:  cobra.NoArgs,
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "reset",
		Short: "give this host a new installation ID, for a cloned machine",
		Args:  cobra.NoArgs,
		RunE: withEngine(f, func(_ context.Context, env *environment) error {
			id, err := identity.ResetInstallationID(env.engine.Config().StateDir)
			if err != nil {
				return err
			}
			fmt.Fprintf(env.out, "installation ID %s; it takes effect at the next agent start\n", id)
			return nil
		}),
	})
	return cmd
}

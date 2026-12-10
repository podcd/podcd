package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/podcd/podcd/pkg/config"
)

func newLintCommand() *cobra.Command {
	var out outputFormat
	var hosts []string
	var valuesFiles []string
	cmd := &cobra.Command{
		Use:   "lint [PATH...]",
		Short: "check repository files without fetching or touching the host",
		Long: "Loads the given directories and files (default: the current directory) with the agent's\n" +
			"loader and compiles them for every Host they define, applying the same rules a reconcile\n" +
			"would: known fields, unique names, references that exist, no host port\n" +
			"conflicts. Secret references are checked for syntax, not looked up, so this runs anywhere.\n" +
			"*.tpl files are rendered per host against that host's Environment/Group/Host values;\n" +
			"--values adds the lowest-precedence layer beneath them, the same way a host's own\n" +
			"agent.yaml repository.values would.\n" +
			"Exits non-zero on any finding other than a warning.",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			paths := args
			if len(paths) == 0 {
				paths = []string{"."}
			}
			values, err := config.LoadValuesFiles(valuesFiles...)
			if err != nil {
				return err
			}
			ix, findings, err := config.LintPaths(context.Background(), hosts, values, paths...)
			if err != nil {
				if errors.Is(err, config.ErrNoHosts) {
					fmt.Fprintf(cmd.OutOrStdout(), "ok: %s loaded, but %v\n", loaded(ix), err)
					return nil
				}
				return err
			}
			if out != "" {
				return out.write(cmd.OutOrStdout(), map[string]any{"documents": countDocs(ix), "templates": len(ix.Templates()), "hosts": ix.HostNames(), "findings": findings})
			}
			w := cmd.OutOrStdout()
			fmt.Fprintf(w, "ok: %s loaded\n", loaded(ix))
			if len(findings) == 0 {
				n := len(hosts) // --host narrows what was compiled
				if n == 0 {
					n = len(ix.Hosts)
				}
				fmt.Fprintf(w, "ok: %d host(s) compile cleanly\n", n)
				return nil
			}
			failed := 0
			for _, f := range findings {
				if f.Warning {
					fmt.Fprintf(w, "host %s: warning: %s\n", f.Host, f.Err)
					continue
				}
				failed++
				fmt.Fprintf(w, "host %s: %s\n", f.Host, f.Err)
			}
			if failed > 0 {
				return fmt.Errorf("%d finding(s)", failed)
			}
			return nil
		},
	}
	out.addFlag(cmd)
	cmd.Flags().StringArrayVar(&hosts, "host", nil, "only compile for this host (repeatable; default: every Host defined)")
	cmd.Flags().StringArrayVar(&valuesFiles, "values", nil, "a values file for {{ .Values }} in *.tpl files, beneath what Git declares (repeatable; later files win)")
	return cmd
}

// loaded says what was read, in the units a user thinks in.
func loaded(ix *config.Index) string {
	s := fmt.Sprintf("%d document(s)", countDocs(ix))
	if ix != nil && len(ix.Templates()) > 0 {
		s += fmt.Sprintf(" and %d template(s)", len(ix.Templates()))
	}
	return s
}

func countDocs(ix *config.Index) int {
	if ix == nil {
		return 0
	}
	return len(ix.Pods) + len(ix.Hosts) + len(ix.Groups) + len(ix.Environments) + len(ix.Networks) +
		len(ix.ConfigMaps) + len(ix.Secrets) + len(ix.SecretStores) + len(ix.ExternalSecrets)
}

package main

import (
	"github.com/spf13/cobra"

	"github.com/WeakNonsense/runpiper/internal/runner"
)

func newRemoveCommand(opts *rootOptions) *cobra.Command {
	var options runner.RemoveOptions
	cmd := &cobra.Command{
		Use:   "remove <instance_id>",
		Short: "Remove a configured runner or its orphaned managed unit",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := opts.manager(cmd, nil)
			if err != nil {
				return err
			}
			options.Hosts, options.InstanceID = opts.hosts, args[0]
			return m.Remove(cmd.Context(), options)
		},
	}
	addIdleFlags(cmd, &options.IdleOptions)
	flags := cmd.Flags()
	flags.BoolVar(&options.LocalOnly, "local-only", false, "Clear local registration without contacting GitHub")
	flags.BoolVar(&options.PurgeDir, "purge-dir", false, "Delete the runner directory after removal")
	flags.BoolVar(&options.DryRun, "dry-run", false, "Print planned actions without making changes")
	flags.BoolVar(&options.TokenStdin, "token-stdin", false, "Read a single removal token from stdin")
	return cmd
}

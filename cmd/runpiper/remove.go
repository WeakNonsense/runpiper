package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/WeakNonsense/runpiper/internal/runner"
)

func newRemoveCommand(opts *rootOptions) *cobra.Command {
	var options runner.RemoveOptions
	cmd := &cobra.Command{
		Use:   "remove [instance_id...]",
		Short: "Remove configured runners or orphaned managed units",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			onlySet := cmd.Flags().Changed("only")
			modes := 0
			if len(args) > 0 {
				modes++
			}
			if onlySet {
				modes++
			}
			if options.Orphans {
				modes++
			}
			switch {
			case modes == 0:
				return fmt.Errorf("specify one or more instance IDs, --only, or --orphans")
			case modes > 1:
				return fmt.Errorf("instance IDs, --only, and --orphans are mutually exclusive")
			}
			m, err := opts.manager(cmd, options.Only)
			if err != nil {
				return err
			}
			options.Hosts, options.InstanceIDs = opts.hosts, args
			_, err = m.Remove(cmd.Context(), options)
			return err
		},
	}
	addOnlyFlag(cmd, &options.Only)
	addIdleFlags(cmd, &options.IdleOptions)
	flags := cmd.Flags()
	flags.BoolVar(&options.Orphans, "orphans", false, "Remove all orphan runpiper units on selected hosts")
	flags.BoolVar(&options.LocalOnly, "local-only", false, "Clear local registration without contacting GitHub")
	flags.BoolVar(&options.PurgeDir, "purge-dir", false, "Delete the runner directory after removal")
	flags.BoolVar(&options.DryRun, "dry-run", false, "Print planned actions without making changes")
	flags.BoolVar(&options.TokenStdin, "token-stdin", false, "Read a single removal token from stdin")
	return cmd
}

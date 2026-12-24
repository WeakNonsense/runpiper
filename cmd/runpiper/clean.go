package main

import (
	"github.com/spf13/cobra"

	"github.com/WeakNonsense/runpiper/internal/runner"
)

func newCleanCommand(opts *rootOptions) *cobra.Command {
	var options runner.CleanOptions
	cmd := &cobra.Command{
		Use:   "clean",
		Short: "Clean runner work directories, diagnostic logs, or caches",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := opts.manager(cmd, options.Only)
			if err != nil {
				return err
			}
			options.Hosts = opts.hosts
			_, err = m.Clean(cmd.Context(), options)
			return err
		},
	}
	addOnlyFlag(cmd, &options.Only)
	addWaitFlags(cmd, &options.WaitIdle, &options.WaitTimeout)
	flags := cmd.Flags()
	flags.BoolVar(&options.Work, "work", false, "Clear the configured work directory")
	flags.BoolVar(&options.Diag, "diag", false, "Delete old diagnostic logs")
	flags.BoolVar(&options.Cache, "cache", false, "Delete unused runner packages and stale cache files")
	flags.BoolVar(&options.All, "all", false, "Clean work directories, diagnostic logs, and caches")
	flags.IntVar(&options.DiagDays, "diag-days", 7, "Delete diagnostic logs older than this many days")
	flags.BoolVar(&options.DryRun, "dry-run", false, "Print planned actions without making changes")
	return cmd
}

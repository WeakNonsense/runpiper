package main

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/WeakNonsense/runpiper/internal/runner"
)

func newApplyCommand(opts *rootOptions) *cobra.Command {
	var options runner.ApplyOptions
	cmd := &cobra.Command{
		Use:   "apply",
		Short: "Converge runner installations and services",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if options.Upgrade && options.ReinstallBinary {
				return fmt.Errorf("--upgrade and --reinstall-binary are mutually exclusive")
			}
			m, err := opts.manager(cmd, options.Only)
			if err != nil {
				return err
			}
			options.Hosts = opts.hosts
			report, applyErr := m.Apply(cmd.Context(), options)
			var orphanErr error
			if cmd.Context().Err() == nil && len(report.Orphans) > 0 {
				orphanErr = printApplyOrphans(cmd.ErrOrStderr(), report.Orphans, configFlagArg(cmd, opts), len(report.Summaries) > 0)
			}
			return errors.Join(applyErr, orphanErr)
		},
	}
	addOnlyFlag(cmd, &options.Only)
	addIdleFlags(cmd, &options.IdleOptions)
	flags := cmd.Flags()
	flags.BoolVar(&options.DryRun, "dry-run", false, "Print planned actions without making changes")
	flags.BoolVar(&options.Diff, "diff", false, "Print unified diffs for planned unit, .path, and .env changes")
	flags.BoolVar(&options.Upgrade, "upgrade", false, "Upgrade runner binaries when installed version is older than target")
	flags.BoolVar(&options.Reconfigure, "reconfigure", false, "Register the runner again with the configured settings")
	flags.BoolVar(&options.ReinstallBinary, "reinstall-binary", false, "Reinstall the runner package")
	flags.BoolVar(&options.Replace, "replace", false, "Replace an existing GitHub runner with the same name during registration")
	flags.BoolVar(&options.CreateUsers, "create-users", false, "Create missing runner users")
	flags.StringVar(&options.Tarball, "tarball", "", "Install from a local runner tarball")
	flags.BoolVar(&options.TokenStdin, "token-stdin", false, "Read a single token from stdin")
	return cmd
}

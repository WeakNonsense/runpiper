package main

import (
	"github.com/spf13/cobra"

	"github.com/WeakNonsense/runpiper/internal/runner"
)

func newServiceCommand(opts *rootOptions) *cobra.Command {
	var options runner.ServiceOptions
	cmd := &cobra.Command{
		Use:       "service <start|stop|restart>",
		Short:     "Start, stop, or restart runner services",
		ValidArgs: []string{string(runner.ServiceStart), string(runner.ServiceStop), string(runner.ServiceRestart)},
		Args:      cobra.MatchAll(cobra.ExactArgs(1), cobra.OnlyValidArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := opts.manager(cmd, options.Only)
			if err != nil {
				return err
			}
			options.Hosts, options.Action = opts.hosts, runner.ServiceAction(args[0])
			_, err = m.Service(cmd.Context(), options)
			return err
		},
	}
	addOnlyFlag(cmd, &options.Only)
	addIdleFlags(cmd, &options.IdleOptions)
	return cmd
}

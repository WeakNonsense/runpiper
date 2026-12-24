package main

import (
	"github.com/spf13/cobra"

	"github.com/WeakNonsense/runpiper/internal/runner"
)

func newLogsCommand(opts *rootOptions) *cobra.Command {
	var options runner.LogsOptions
	cmd := &cobra.Command{
		Use:   "logs <instance_id>",
		Short: "Stream runner service logs from journald",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := opts.manager(cmd, nil)
			if err != nil {
				return err
			}
			options.Hosts, options.InstanceID = opts.hosts, args[0]
			return m.Logs(cmd.Context(), options)
		},
	}
	flags := cmd.Flags()
	flags.BoolVarP(&options.Follow, "follow", "f", false, "Follow new log entries")
	flags.IntVarP(&options.Lines, "lines", "n", 100, "Number of recent log lines")
	flags.StringVar(&options.Since, "since", "", "Show entries since a journalctl time specification")
	return cmd
}

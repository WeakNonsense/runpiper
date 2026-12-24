package main

import (
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/WeakNonsense/runpiper/internal/config"
)

func newValidateCommand(opts *rootOptions) *cobra.Command {
	var only []string
	cmd := &cobra.Command{
		Use:   "validate",
		Short: "Validate configuration and print the expanded topology",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := opts.loadConfig(cmd, only)
			if err != nil {
				return err
			}
			return printTopology(cmd, cfg, opts.hosts, only)
		},
	}
	addOnlyFlag(cmd, &only)
	return cmd
}

func printTopology(cmd *cobra.Command, cfg *config.Config, hostFilter, only []string) error {
	hosts, filtered, err := selectTopology(cfg, hostFilter, only)
	if err != nil {
		return err
	}

	out := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(out, "HOST\tINSTANCE\tGROUP ID\tRUNNER\tTARGET\tVERSION\tARCH\tDIR"); err != nil {
		return err
	}
	for _, host := range hosts {
		if err := cmd.Context().Err(); err != nil {
			return err
		}
		if len(host.Instances) == 0 {
			if _, err := fmt.Fprintf(out, "%s\t-\t-\t-\t-\t-\t-\t-\n", host.Name); err != nil {
				return err
			}
		}
		for _, r := range host.Instances {
			if filtered != nil && !filtered[host.Name][r.InstanceID] {
				continue
			}
			if _, err := fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				host.Name, r.InstanceID, r.GroupID, r.RunnerName, r.TargetURL(), r.Version, r.Arch, r.RunnerDir); err != nil {
				return err
			}
		}
	}
	return out.Flush()
}

func selectTopology(cfg *config.Config, hostFilter, only []string) ([]config.HostSpec, map[string]map[string]bool, error) {
	hosts, err := cfg.SelectHosts(hostFilter)
	if err != nil || len(only) == 0 {
		return hosts, nil, err
	}
	instances, err := cfg.SelectInstances(hostFilter, only)
	if err != nil {
		return nil, nil, err
	}
	filtered := make(map[string]map[string]bool)
	for _, spec := range instances {
		if filtered[spec.Host] == nil {
			filtered[spec.Host] = make(map[string]bool)
		}
		filtered[spec.Host][spec.InstanceID] = true
	}
	selected := make([]config.HostSpec, 0, len(filtered))
	for _, host := range hosts {
		if len(filtered[host.Name]) != 0 {
			selected = append(selected, host)
		}
	}
	return selected, filtered, nil
}

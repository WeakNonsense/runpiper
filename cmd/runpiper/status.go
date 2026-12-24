package main

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/WeakNonsense/runpiper/internal/runner"
)

func newStatusCommand(opts *rootOptions) *cobra.Command {
	var only []string
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Inspect runner configuration, services, and work directories",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := opts.manager(cmd, only)
			if err != nil {
				return err
			}
			hosts, filtered, err := selectTopology(m.Config, opts.hosts, only)
			if err != nil {
				return err
			}
			probes := m.InspectHosts(cmd.Context(), hosts, runner.ProbeOptions{IncludeWorkSize: true})
			return printStatus(cmd.OutOrStdout(), probes, filtered, configFlagArg(cmd, opts))
		},
	}
	addOnlyFlag(cmd, &only)
	return cmd
}

func printStatus(w io.Writer, probes []runner.HostProbe, filtered map[string]map[string]bool, configArg string) error {
	out := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(out, "HOST\tINSTANCE\tCONFIG\tVER\tBUSY\tSERVICE\t_WORK"); err != nil {
		return err
	}
	var probeErrors []error
	for _, host := range probes {
		if host.Err != nil {
			probeErrors = append(probeErrors, fmt.Errorf("%s: %w", host.Host.Name, host.Err))
			continue
		}
		if len(host.Instances) == 0 {
			if _, err := fmt.Fprintf(out, "%s\t-\t-\t-\t-\t-\t-\n", host.Host.Name); err != nil {
				return err
			}
		}
		for _, p := range host.Instances {
			if filtered != nil && !filtered[host.Host.Name][p.Spec.InstanceID] {
				continue
			}
			if err := printInstanceStatus(out, p); err != nil {
				return err
			}
		}
	}
	if err := out.Flush(); err != nil {
		return errors.Join(errors.Join(probeErrors...), err)
	}
	for _, host := range probes {
		if host.Err == nil {
			if err := printDiscoveredUnits(w, host, configArg); err != nil {
				return errors.Join(errors.Join(probeErrors...), err)
			}
		}
	}
	return errors.Join(probeErrors...)
}

func printInstanceStatus(w io.Writer, p runner.InstanceProbe) error {
	installed := "-"
	if p.ListenerExists && p.InstalledVersion != "" {
		installed = p.InstalledVersion
		if p.Spec.Version != "latest" && p.Spec.Version != installed {
			installed += " (cfg " + p.Spec.Version + ")"
		}
	}
	busy := "no"
	if p.Busy {
		busy = "yes"
	}
	service := serviceStatus(p.Unit.ActiveState, p.Unit.UnitFileState)
	if _, err := fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
		p.Spec.Host, p.Spec.InstanceID, p.State, installed, busy, service, cmp.Or(p.WorkSize, "-")); err != nil {
		return err
	}
	if p.State == runner.StateDrifted || p.State == runner.StateConflict {
		for _, diff := range p.Diffs {
			if _, err := fmt.Fprintf(w, "  -> diff: %s\n", diff); err != nil {
				return err
			}
		}
	}
	return nil
}

func serviceStatus(active, enabled string) string {
	if active != "" && enabled != "" {
		return active + "/" + enabled
	}
	return cmp.Or(active, enabled, "-")
}

func printDiscoveredUnits(w io.Writer, host runner.HostProbe, configArg string) error {
	if len(host.OrphanUnits) > 0 {
		if _, err := fmt.Fprintf(w, "\n%s: Orphan runpiper units\n", host.Host.Name); err != nil {
			return err
		}
		for _, unit := range host.OrphanUnits {
			id, detail, removable := orphanDetail(unit)
			if _, err := fmt.Fprintf(w, "  %s  %s  %s\n", unit.UnitName, orphanState(unit), detail); err != nil {
				return err
			}
			if removable {
				if _, err := fmt.Fprintf(w, "    remove: %s\n", removeOrphanCommand(host.Host.Name, id, configArg)); err != nil {
					return err
				}
			}
		}
	}
	if len(host.UnmanagedUnits) > 0 {
		if _, err := fmt.Fprintf(w, "\n%s: Unmanaged runner services\n", host.Host.Name); err != nil {
			return err
		}
		for _, unit := range host.UnmanagedUnits {
			if _, err := fmt.Fprintf(w, "  %s  %s\n", unit.UnitName, serviceStatus(unit.ActiveState, unit.UnitFileState)); err != nil {
				return err
			}
		}
	}
	return nil
}

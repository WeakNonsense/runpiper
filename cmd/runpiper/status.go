package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/WeakNonsense/runpiper/internal/runner"
)

type statusJSON struct {
	Hosts []statusHostJSON `json:"hosts"`
}

type statusHostJSON struct {
	Host           string                `json:"host"`
	Arch           string                `json:"arch,omitempty"`
	Error          string                `json:"error,omitempty"`
	Instances      []statusInstanceJSON  `json:"instances"`
	OrphanUnits    []statusOrphanJSON    `json:"orphan_units"`
	UnmanagedUnits []statusUnmanagedJSON `json:"unmanaged_units"`
}

type statusInstanceJSON struct {
	InstanceID        string            `json:"instance_id"`
	GroupID           string            `json:"group_id"`
	RunnerName        string            `json:"runner_name"`
	Platform          string            `json:"platform"`
	Scope             string            `json:"scope"`
	Target            string            `json:"target"`
	TargetURL         string            `json:"target_url"`
	Arch              string            `json:"arch"`
	RunnerDir         string            `json:"runner_dir"`
	User              string            `json:"user"`
	ConfigState       string            `json:"config_state"`
	Diffs             []string          `json:"diffs"`
	ConfiguredVersion string            `json:"configured_version"`
	InstalledVersion  string            `json:"installed_version"`
	VersionMismatch   bool              `json:"version_mismatch"`
	Busy              bool              `json:"busy"`
	Service           statusServiceJSON `json:"service"`
	WorkSize          string            `json:"work_size"`
}

type statusServiceJSON struct {
	Exists           bool   `json:"exists"`
	ActiveState      string `json:"active_state"`
	SubState         string `json:"sub_state"`
	UnitFileState    string `json:"unit_file_state"`
	NeedDaemonReload bool   `json:"need_daemon_reload"`
	PendingRestart   bool   `json:"pending_restart"`
}

type statusOrphanJSON struct {
	UnitName      string `json:"unit_name"`
	InstanceID    string `json:"instance_id,omitempty"`
	User          string `json:"user,omitempty"`
	RunnerDir     string `json:"runner_dir,omitempty"`
	ActiveState   string `json:"active_state"`
	UnitFileState string `json:"unit_file_state"`
	Busy          bool   `json:"busy"`
	Removable     bool   `json:"removable"`
	HeaderError   string `json:"header_error,omitempty"`
}

type statusUnmanagedJSON struct {
	UnitName      string `json:"unit_name"`
	ActiveState   string `json:"active_state"`
	UnitFileState string `json:"unit_file_state"`
}

func newStatusCommand(opts *rootOptions) *cobra.Command {
	var only []string
	var jsonOutput bool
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
			if jsonOutput {
				return printStatusJSON(cmd.OutOrStdout(), probes, filtered)
			}
			return printStatus(cmd.OutOrStdout(), probes, filtered, configFlagArg(cmd, opts))
		},
	}
	addOnlyFlag(cmd, &only)
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output status as JSON")
	return cmd
}

func printStatusJSON(w io.Writer, probes []runner.HostProbe, filtered map[string]map[string]bool) error {
	payload := statusJSON{Hosts: make([]statusHostJSON, 0, len(probes))}
	var probeErrors []error
	for _, host := range probes {
		item := statusHostJSON{
			Host:           host.Host.Name,
			Instances:      []statusInstanceJSON{},
			OrphanUnits:    []statusOrphanJSON{},
			UnmanagedUnits: []statusUnmanagedJSON{},
		}
		if host.Err != nil {
			item.Error = host.Err.Error()
			probeErrors = append(probeErrors, fmt.Errorf("%s: %w", host.Host.Name, host.Err))
			payload.Hosts = append(payload.Hosts, item)
			continue
		}
		item.Arch = host.Capabilities.Arch
		for _, p := range host.Instances {
			if filtered != nil && !filtered[host.Host.Name][p.Spec.InstanceID] {
				continue
			}
			installed := ""
			if p.ListenerExists {
				installed = p.InstalledVersion
			}
			versionMismatch := p.ListenerExists && p.InstalledVersion != "" && p.Spec.Version != "latest" && p.Spec.Version != p.InstalledVersion
			arch := p.Spec.Arch
			if arch == "auto" {
				arch = host.Capabilities.Arch
			}
			diffs := p.Diffs
			if diffs == nil {
				diffs = []string{}
			}
			item.Instances = append(item.Instances, statusInstanceJSON{
				InstanceID:        p.Spec.InstanceID,
				GroupID:           p.Spec.GroupID,
				RunnerName:        p.Spec.RunnerName,
				Platform:          p.Spec.Platform,
				Scope:             p.Spec.Scope,
				Target:            p.Spec.Target,
				TargetURL:         p.Spec.TargetURL(),
				Arch:              arch,
				RunnerDir:         p.Spec.RunnerDir,
				User:              p.Spec.User,
				ConfigState:       string(p.State),
				Diffs:             diffs,
				ConfiguredVersion: p.Spec.Version,
				InstalledVersion:  installed,
				VersionMismatch:   versionMismatch,
				Busy:              p.Busy,
				Service: statusServiceJSON{
					Exists:           p.Unit.Exists,
					ActiveState:      p.Unit.ActiveState,
					SubState:         p.Unit.SubState,
					UnitFileState:    p.Unit.UnitFileState,
					NeedDaemonReload: p.Unit.NeedDaemonReload == "yes",
					PendingRestart:   p.Unit.PendingRestart,
				},
				WorkSize: p.WorkSize,
			})
		}
		for _, unit := range host.OrphanUnits {
			id, err := unit.RemovableID()
			if err == nil {
				item.OrphanUnits = append(item.OrphanUnits, statusOrphanJSON{
					UnitName:      unit.UnitName,
					InstanceID:    id,
					User:          unit.Metadata.User,
					RunnerDir:     unit.Metadata.RunnerDir,
					ActiveState:   unit.ActiveState,
					UnitFileState: unit.UnitFileState,
					Busy:          unit.Busy,
					Removable:     true,
				})
			} else {
				item.OrphanUnits = append(item.OrphanUnits, statusOrphanJSON{
					UnitName:      unit.UnitName,
					ActiveState:   unit.ActiveState,
					UnitFileState: unit.UnitFileState,
					Busy:          unit.Busy,
					Removable:     false,
					HeaderError:   unit.SanitizedError(),
				})
			}
		}
		for _, unit := range host.UnmanagedUnits {
			item.UnmanagedUnits = append(item.UnmanagedUnits, statusUnmanagedJSON{
				UnitName:      unit.UnitName,
				ActiveState:   unit.ActiveState,
				UnitFileState: unit.UnitFileState,
			})
		}
		payload.Hosts = append(payload.Hosts, item)
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	encodeErr := enc.Encode(payload)
	return errors.Join(errors.Join(probeErrors...), encodeErr)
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
		removableCount := 0
		for _, unit := range host.OrphanUnits {
			id, detail, removable := orphanDetail(unit)
			if _, err := fmt.Fprintf(w, "  %s  %s  %s\n", unit.UnitName, orphanState(unit), detail); err != nil {
				return err
			}
			if removable {
				removableCount++
				if _, err := fmt.Fprintf(w, "    remove: %s\n", removeOrphanCommand(host.Host.Name, id, configArg)); err != nil {
					return err
				}
			}
		}
		if removableCount >= 2 {
			if _, err := fmt.Fprintf(w, "  remove all: %s\n", removeOrphansBulkCommand([]string{host.Host.Name}, configArg)); err != nil {
				return err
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

package main

import (
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	"github.com/WeakNonsense/runpiper/internal/runner"
	"github.com/WeakNonsense/runpiper/internal/transport"
)

var safeShellArgPattern = regexp.MustCompile(`^[A-Za-z0-9._/@:+-]+$`)

func configFlagArg(cmd *cobra.Command, opts *rootOptions) string {
	flag := cmd.Flag("config")
	if flag == nil || !flag.Changed {
		return ""
	}
	return opts.configPath
}

func shellArg(value string) string {
	if safeShellArgPattern.MatchString(value) {
		return value
	}
	return transport.ShellQuote(value)
}

func removeOrphanCommand(host, instanceID, configArg string) string {
	var b strings.Builder
	b.WriteString("runpiper")
	if configArg != "" {
		if strings.HasPrefix(configArg, "-") {
			b.WriteString(" -c=")
		} else {
			b.WriteString(" -c ")
		}
		b.WriteString(shellArg(configArg))
	}
	b.WriteString(" remove ")
	b.WriteString(shellArg(instanceID))
	b.WriteString(" --host ")
	b.WriteString(shellArg(host))
	b.WriteString(" --wait-idle")
	return b.String()
}

func orphanState(unit runner.OrphanUnit) string {
	state := serviceStatus(unit.ActiveState, unit.UnitFileState)
	if unit.Busy {
		return state + "  busy"
	}
	return state
}

func orphanDetail(unit runner.OrphanUnit) (id, detail string, removable bool) {
	id, err := unit.RemovableID()
	if err != nil {
		msg := strings.TrimPrefix(err.Error(), unit.UnitName+": ")
		msg = strings.TrimSuffix(msg, " in "+unit.UnitName)
		return "", msg, false
	}
	return id, fmt.Sprintf("user=%s dir=%s", unit.Metadata.User, unit.Metadata.RunnerDir), true
}

func printApplyOrphans(w io.Writer, orphans []runner.HostOrphans, configArg string, leadingBlank bool) error {
	total := 0
	for _, host := range orphans {
		total += len(host.Units)
	}
	if total == 0 {
		return nil
	}
	if leadingBlank {
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "warning: found %d orphan runpiper unit(s) not declared in config (apply does not delete them):\n", total); err != nil {
		return err
	}
	var commands []string
	var manual []string
	for _, host := range orphans {
		for _, unit := range host.Units {
			id, detail, ok := orphanDetail(unit)
			if _, err := fmt.Fprintf(w, "  %s  %s  %s  %s\n", host.Host, unit.UnitName, orphanState(unit), detail); err != nil {
				return err
			}
			if ok {
				commands = append(commands, removeOrphanCommand(host.Host, id, configArg))
			} else {
				manual = append(manual, fmt.Sprintf("%s on %s", unit.UnitName, host.Host))
			}
		}
	}
	if len(commands) > 0 {
		heading := "To remove them, run:"
		switch {
		case len(manual) > 0 && len(commands) == 1:
			heading = "To remove the removable unit, run:"
		case len(manual) > 0:
			heading = "To remove the removable units, run:"
		case len(commands) == 1:
			heading = "To remove it, run:"
		}
		if _, err := fmt.Fprintf(w, "\n%s\n", heading); err != nil {
			return err
		}
		for _, command := range commands {
			if _, err := fmt.Fprintf(w, "  %s\n", command); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintln(w, "(Add --purge-dir to also delete the runner directory, or --local-only if already removed in GitHub.)"); err != nil {
			return err
		}
	}
	if len(manual) > 0 {
		verb := "lack"
		if len(manual) == 1 {
			verb = "lacks"
		}
		if _, err := fmt.Fprintf(w, "\nNote: %s %s valid runpiper ownership metadata and must be inspected/removed manually.\n", strings.Join(manual, ", "), verb); err != nil {
			return err
		}
	}
	return nil
}

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/WeakNonsense/runpiper/internal/runner"
)

func newDoctorCommand(opts *rootOptions) *cobra.Command {
	var only []string
	var jsonOutput, strict, skipNetwork bool
	var minWarn, minFail string
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check target host readiness without making changes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			warn, err := runner.ParseByteSize(minWarn)
			if err != nil {
				return fmt.Errorf("--min-disk-warn: %w", err)
			}
			fail, err := runner.ParseByteSize(minFail)
			if err != nil {
				return fmt.Errorf("--min-disk-fail: %w", err)
			}
			if warn > 0 && fail > warn {
				return fmt.Errorf("--min-disk-fail must be less than or equal to --min-disk-warn when both are enabled")
			}
			m, err := opts.manager(cmd, only)
			if err != nil {
				return err
			}
			hosts, selected, err := selectTopology(m.Config, opts.hosts, only)
			if err != nil {
				return err
			}
			configArg := configFlagArg(cmd, opts)
			report := m.Doctor(cmd.Context(), hosts, selected, runner.DoctorOptions{
				MinDiskWarn: warn, MinDiskFail: fail, SkipNetwork: skipNetwork,
				OrphanRemove: func(host string, ids []string) string { return doctorRemoveCommand(host, ids, configArg) },
			})
			var outputErr error
			if jsonOutput {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetEscapeHTML(false)
				enc.SetIndent("", "  ")
				outputErr = enc.Encode(report)
			} else {
				outputErr = printDoctor(cmd.OutOrStdout(), report)
			}
			var checkErr error
			switch {
			case report.Summary.Fail > 0 && strict && report.Summary.Warn > 0:
				checkErr = fmt.Errorf("doctor found %d failed check(s) and %d warning(s) with --strict", report.Summary.Fail, report.Summary.Warn)
			case report.Summary.Fail > 0:
				checkErr = fmt.Errorf("doctor found %d failed check(s)", report.Summary.Fail)
			case strict && report.Summary.Warn > 0:
				checkErr = fmt.Errorf("doctor found %d warning(s) with --strict", report.Summary.Warn)
			}
			return errors.Join(outputErr, checkErr)
		},
	}
	addOnlyFlag(cmd, &only)
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output the doctor report as JSON")
	cmd.Flags().BoolVar(&strict, "strict", false, "Exit nonzero on warnings")
	cmd.Flags().BoolVar(&skipNetwork, "skip-network", false, "Skip HTTP probes on the target host")
	cmd.Flags().StringVar(&minWarn, "min-disk-warn", "10GiB", "Warn below this available disk space (0 disables)")
	cmd.Flags().StringVar(&minFail, "min-disk-fail", "2GiB", "Fail below this available disk space (0 disables)")
	return cmd
}

func doctorRemoveCommand(host string, ids []string, configArg string) string {
	// The shared Windows quoting helper is for paths without shell expansion.
	if runtime.GOOS == "windows" && strings.ContainsAny(configArg, "%!$\x60\"") {
		return ""
	}
	if len(ids) == 1 {
		return removeOrphanCommand(host, ids[0], configArg)
	}
	var b strings.Builder
	writeConfigPrefix(&b, configArg)
	b.WriteString(" remove")
	for _, id := range ids {
		b.WriteByte(' ')
		b.WriteString(shellArg(id))
	}
	b.WriteString(" --host ")
	b.WriteString(shellArg(host))
	b.WriteString(" --wait-idle")
	return b.String()
}

func printDoctor(w io.Writer, report runner.DoctorReport) error {
	var out bytes.Buffer
	for _, host := range report.Hosts {
		if host.Error != "" {
			fmt.Fprintf(&out, "Host: %s (PREFLIGHT FAILED)\n", host.Host)
		} else {
			uid, sudo := "unknown", "unknown"
			if host.RemoteUID != nil {
				uid = strconv.Itoa(*host.RemoteUID)
			}
			if host.CanSudo != nil {
				sudo = "no"
				if *host.CanSudo {
					sudo = "yes"
				}
			}
			fmt.Fprintf(&out, "Host: %s (%s %s, uid=%s %s, sudo=%s)\n",
				host.Host, host.OS, host.Arch, uid, host.RemoteUser, sudo)
		}
		for _, check := range host.Checks {
			fmt.Fprintf(&out, "  [%s] %s  %s\n", check.Status, check.ID, check.Summary)
			if check.Detail != "" {
				fmt.Fprintln(&out, "         "+check.Detail)
			}
			if check.Hint != "" {
				fmt.Fprintln(&out, "         hint: "+check.Hint)
			}
		}
	}
	s := report.Summary
	fmt.Fprintf(&out, "\nSummary: %d host(s) checked (%d failed preflight) — %d pass, %d warn, %d fail, %d skip\n",
		s.Hosts, s.PreflightFailed, s.Pass, s.Warn, s.Fail, s.Skip)
	_, err := out.WriteTo(w)
	return err
}

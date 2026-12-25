package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/WeakNonsense/runpiper/internal/config"
	"github.com/WeakNonsense/runpiper/internal/runner"
)

var version = "dev"

const defaultWaitTimeout = 30 * time.Minute

type rootOptions struct {
	configPath     string
	hosts          []string
	managerFactory func() *runner.Manager
}

func newRootCommand(stdout, stderr io.Writer, managerFactory func() *runner.Manager) *cobra.Command {
	opts := rootOptions{managerFactory: managerFactory}
	cmd := &cobra.Command{
		Use:           "runpiper",
		Short:         "Manage self-hosted GitHub Actions runners",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	cmd.CompletionOptions.DisableDefaultCmd = true
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	cmd.PersistentFlags().StringVarP(&opts.configPath, "config", "c", "config/config.yaml", "Config file (overrides RUNPIPER_CONFIG)")
	cmd.PersistentFlags().StringSliceVar(&opts.hosts, "host", nil, "Select host by name (repeatable)")
	cmd.AddCommand(newValidateCommand(&opts), newStatusCommand(&opts), newDoctorCommand(&opts), newApplyCommand(&opts), newRemoveCommand(&opts),
		newServiceCommand(&opts), newLogsCommand(&opts), newCleanCommand(&opts), &cobra.Command{
			Use:   "version",
			Short: "Print the build version",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "runpiper", buildVersion())
				return err
			},
		})
	return cmd
}

func buildVersion() string {
	if version != "" && version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

func (opts *rootOptions) configFile(cmd *cobra.Command) string {
	if !cmd.Flag("config").Changed {
		if filename := os.Getenv("RUNPIPER_CONFIG"); filename != "" {
			return filename
		}
	}
	return opts.configPath
}

func (opts *rootOptions) loadConfig(cmd *cobra.Command, only []string) (*config.Config, error) {
	if err := cmd.Context().Err(); err != nil {
		return nil, err
	}
	if cmd.Flag("host").Changed && len(opts.hosts) == 0 {
		return nil, fmt.Errorf("--host requires a host name")
	}
	if cmd.Flags().Changed("only") && len(only) == 0 {
		return nil, fmt.Errorf("--only requires an instance or group ID")
	}
	return config.Load(opts.configFile(cmd))
}

func (opts *rootOptions) manager(cmd *cobra.Command, only []string) (*runner.Manager, error) {
	cfg, err := opts.loadConfig(cmd, only)
	if err != nil {
		return nil, err
	}
	m := &runner.Manager{}
	if opts.managerFactory != nil {
		m = opts.managerFactory()
	}
	m.Config, m.Stdout, m.Stderr = cfg, cmd.OutOrStdout(), cmd.ErrOrStderr()
	m.TokenOptions.Stdin = cmd.InOrStdin()
	return m, nil
}

func addOnlyFlag(cmd *cobra.Command, only *[]string) {
	cmd.Flags().StringSliceVar(only, "only", nil, "Select instance or group by ID (repeatable)")
}

func addWaitFlags(cmd *cobra.Command, waitIdle *bool, waitTimeout *time.Duration) {
	cmd.Flags().BoolVar(waitIdle, "wait-idle", false, "Wait for active jobs to finish")
	cmd.Flags().DurationVar(waitTimeout, "wait-timeout", defaultWaitTimeout, "Maximum time to wait for an idle runner")
}

func addIdleFlags(cmd *cobra.Command, options *runner.IdleOptions) {
	addWaitFlags(cmd, &options.WaitIdle, &options.WaitTimeout)
	cmd.Flags().BoolVar(&options.Force, "force", false, "Proceed even if the runner is busy")
}

func run(stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return runCommand(ctx, newRootCommand(stdout, stderr, nil))
}

func runCommand(ctx context.Context, cmd *cobra.Command) int {
	if err := cmd.ExecuteContext(ctx); err != nil {
		cmd.PrintErrln("Error:", err)
		return 1
	}
	return 0
}

func main() {
	os.Exit(run(os.Stdout, os.Stderr))
}

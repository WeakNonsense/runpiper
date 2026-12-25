package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/WeakNonsense/runpiper/internal/config"
	"github.com/WeakNonsense/runpiper/internal/runner"
	"github.com/WeakNonsense/runpiper/internal/systemd"
	"github.com/WeakNonsense/runpiper/internal/transport"
)

const cliFixture = `
defaults:
  base_dir: /srv/actions
  user: bot
  arch: auto
  work_folder: _work
  path: /usr/bin:/bin
  env: {https_proxy: "http://proxy.example:3128", HTTPS_PROXY: null}
platforms:
  public: {host: https://github.com/, version: v2.339.1}
hosts:
  zeta:
    ssh: nonexistent-host.invalid
    runners:
      - {id: worker, platform: public, scope: org, target: Zeta, replicas: 2, name_prefix: linux}
  empty: {local: true, runners: []}
  alpha:
    local: true
    runners:
      - {id: single, platform: public, scope: repo, target: Team/Repo, name: Repo Runner}
`

func writeConfig(t *testing.T, filename, data string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), filename)
	if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func execute(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := newRootCommand(&stdout, &stderr, func() *runner.Manager {
		t.Fatal("local command created a runner manager")
		return nil
	})
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(t.Context())
	if stderr.Len() != 0 {
		t.Errorf("unexpected stderr: %s", &stderr)
	}
	return stdout.String(), err
}

func TestVersion(t *testing.T) {
	t.Setenv("RUNPIPER_CONFIG", "/nonexistent/config.yaml")
	out, err := execute(t, "version")
	if err != nil || out != "runpiper "+buildVersion()+"\n" {
		t.Fatalf("version output=%q error=%v", out, err)
	}
}

func TestValidate(t *testing.T) {
	filename := writeConfig(t, "topology.yaml", cliFixture)
	tests := []struct {
		name               string
		args, want, absent []string
		err                string
	}{
		{
			name: "all hosts",
			want: []string{"HOST", "INSTANCE", "GROUP ID", "RUNNER", "TARGET", "VERSION", "ARCH", "DIR",
				"alpha", "single", "Repo Runner", "https://github.com/Team/Repo", "2.339.1", "/srv/actions/single",
				"empty", "zeta", "worker-01", "linux-01", "https://github.com/Zeta", "worker-02", "linux-02"},
		},
		{name: "repeat host", args: []string{"--host", "zeta", "--host", "alpha"}, want: []string{"alpha", "single", "zeta", "worker-01", "worker-02"}, absent: []string{"empty"}},
		{name: "comma-separated hosts", args: []string{"--host", "zeta,alpha"}, want: []string{"alpha", "single", "zeta", "worker-01"}, absent: []string{"empty"}},
		{name: "host with zero runners", args: []string{"--host", "empty"}, want: []string{"empty", "-"}, absent: []string{"alpha", "zeta"}},
		{name: "group", args: []string{"--only", "worker"}, want: []string{"zeta", "worker-01", "worker-02"}, absent: []string{"single", "empty"}},
		{name: "exact instance", args: []string{"--host", "zeta", "--only", "worker-02"}, want: []string{"zeta", "worker-02"}, absent: []string{"worker-01", "single"}},
		{name: "repeated only", args: []string{"--only", "worker-01", "--only", "single"}, want: []string{"alpha", "single", "zeta", "worker-01"}, absent: []string{"empty", "worker-02"}},
		{name: "unknown host", args: []string{"--host", "zeta,missing"}, err: `--host "missing" matches no host`},
		{name: "unknown only", args: []string{"--only", "worker,nope"}, err: `--only "nope" matches no instance`},
		{name: "filtered out", args: []string{"--host", "alpha", "--only", "worker"}, err: `--only "worker" matches no instance`},
		{name: "empty host flag", args: []string{"--host="}, err: "--host requires a host name"},
		{name: "empty only flag", args: []string{"--only="}, err: "--only requires an instance or group ID"},
		{name: "positional argument", args: []string{"worker"}, err: "unknown command"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := execute(t, append([]string{"-c", filename, "validate"}, tc.args...)...)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) || out != "" {
					t.Fatalf("validate output=%q error=%v, want %q", out, err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			rest := out
			for _, item := range tc.want {
				before, after, found := strings.Cut(rest, item)
				if !found {
					t.Fatalf("expected %q after %q in output:\n%s", item, strings.TrimSuffix(out, rest)+before, out)
				}
				rest = after
			}
			for _, item := range tc.absent {
				if strings.Contains(out, item) {
					t.Errorf("unexpected %q in output:\n%s", item, out)
				}
			}
		})
	}
}

func TestConfigPath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	defaultPath := "config/config.yaml"
	if err := os.MkdirAll("config", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(defaultPath, []byte(cliFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	alternate := writeConfig(t, "alternate.yaml", strings.ReplaceAll(cliFixture, "zeta", "envhost"))
	tests := []struct {
		name, env, want string
		args            []string
	}{
		{"default", "", "zeta", nil},
		{"environment", alternate, "envhost", nil},
		{"short flag", alternate, "zeta", []string{"-c", defaultPath}},
		{"long flag", alternate, "zeta", []string{"--config=config/config.yaml"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("RUNPIPER_CONFIG", tc.env)
			out, err := execute(t, append([]string{"validate"}, tc.args...)...)
			if err != nil || !strings.Contains(out, tc.want) {
				t.Fatalf("validate output=%q error=%v, want %q", out, err, tc.want)
			}
		})
	}
	t.Setenv("RUNPIPER_CONFIG", alternate)
	out, err := execute(t, "validate", "--config=")
	if !errors.Is(err, os.ErrNotExist) || out != "" {
		t.Fatalf("explicit empty config output=%q error=%v, want missing-file error", out, err)
	}
}

func TestCommandErrors(t *testing.T) {
	badYAML := writeConfig(t, "bad.yaml", cliFixture+"unexpected: true\n")
	badTopology := writeConfig(t, "duplicate.yaml", strings.Replace(cliFixture,
		"id: single, platform: public, scope: repo, target: Team/Repo, name: Repo Runner",
		"id: single, platform: public, scope: org, target: zeta, name: Linux-01", 1))
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"unknown command", []string{"unknown"}, "unknown command"},
		{"unknown flag", []string{"validate", "--unknown"}, "unknown flag"},
		{"completion disabled", []string{"completion"}, "unknown command"},
		{"version args", []string{"version", "unused"}, "unknown command"},
		{"invalid YAML", []string{"validate", "-c", badYAML}, "field unexpected"},
		{"invalid host outside filter", []string{"--host", "empty", "validate", "-c", badTopology}, "duplicate runner_name"},
		{"missing config", []string{"validate", "-c", filepath.Join(t.TempDir(), "missing.yaml")}, "missing.yaml"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := execute(t, tc.args...)
			if err == nil || !strings.Contains(err.Error(), tc.want) || out != "" {
				t.Fatalf("output=%q error=%v, want %q", out, err, tc.want)
			}
		})
	}
}

func TestValidateCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var stdout, stderr bytes.Buffer
	cmd := newRootCommand(&stdout, &stderr, nil)
	cmd.SetArgs([]string{"validate"})
	if err := cmd.ExecuteContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("validate returned %v, want %v", err, context.Canceled)
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("stdout=%q stderr=%q", &stdout, &stderr)
	}
}

func fakeManager(fakes ...*transport.FakeTransport) *runner.Manager {
	return &runner.Manager{TransportFactory: func(host config.HostSpec) (transport.Transport, error) {
		for _, fake := range fakes {
			if fake.Name == host.Name {
				return fake, nil
			}
		}
		return nil, fmt.Errorf("unexpected connection to %s", host.Name)
	}}
}

func executeManaged(t *testing.T, filename string, m *runner.Manager, stdin io.Reader, args ...string) (string, string, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := newRootCommand(&stdout, &stderr, func() *runner.Manager { return m })
	cmd.SetIn(stdin)
	cmd.SetArgs(append([]string{"-c", filename}, args...))
	code := runCommand(t.Context(), cmd)
	return stdout.String(), stderr.String(), code
}

func fakeHost(name string, frames map[string]string, exec func(transport.ExecRequest) (transport.ExecResult, error)) *transport.FakeTransport {
	return &transport.FakeTransport{
		Name: name, Capabilities: transport.HostCapabilities{OS: "Linux", Arch: "x64", CanSudo: true},
		ExecFunc: func(_ context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
			if strings.Contains(req.Script, "declared=$5") {
				var out strings.Builder
				for tag, content := range frames {
					fmt.Fprintf(&out, "---RP-%s-BEGIN %s---\n%s\n---RP-%s-END %s---\n", req.Args[0], tag, content, req.Args[0], tag)
				}
				fmt.Fprintf(&out, "---RP-%s-BEGIN done---\n\n---RP-%s-END done---\n", req.Args[0], req.Args[0])
				return transport.ExecResult{Stdout: out.String()}, nil
			}
			if exec != nil {
				return exec(req)
			}
			return transport.ExecResult{}, errors.New("unexpected command after probe")
		},
	}
}

func configuredCLIFrames(t *testing.T, filename, workFolder, active string) map[string]string {
	t.Helper()
	cfg, err := config.Load(filename)
	if err != nil {
		t.Fatal(err)
	}
	spec := cfg.Hosts[0].Instances[0]
	meta, err := runner.MarshalDeployMeta(spec)
	if err != nil {
		t.Fatal(err)
	}
	unit, err := systemd.RenderUnit(spec, "bot")
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"i.0.state": "directory=yes\nreadable=yes\n.runner=yes\n.credentials=yes\n.runpiper-meta.json=yes\nbin/Runner.Listener=yes\n" +
			"runsvc=yes\nrunsvc_owner=bot:bot\nversion=2.338.2\nsize=24M\n" +
			"dotenv_regular=yes\ndotenv_readable=yes\ndotenv_mode=644\ndotenv_owner=bot:bot\n" +
			"dotpath_regular=yes\ndotpath_readable=yes\ndotpath_mode=644\ndotpath_owner=bot:bot\n",
		"i.0.unit":    "exists=yes\nUnitFileState=enabled\nActiveState=" + active,
		"i.0.runner":  fmt.Sprintf(`{"gitHubUrl":%q,"agentName":%q,"workFolder":%q}`, spec.TargetURL(), spec.RunnerName, workFolder),
		"i.0.meta":    string(meta),
		"i.0.content": unit,
		"i.0.dotenv":  "",
		"i.0.dotpath": spec.Path + "\n",
	}
}

func requireCLIResult(t *testing.T, out, stderr string, code, wantCode int, fragments ...string) {
	t.Helper()
	if code != wantCode {
		t.Fatalf("exit = %d, want %d\nstdout:\n%s\nstderr:\n%s", code, wantCode, out, stderr)
	}
	for _, fragment := range fragments {
		if !strings.Contains(out+stderr, fragment) {
			t.Errorf("missing %q\nstdout:\n%s\nstderr:\n%s", fragment, out, stderr)
		}
	}
}

func TestStatus(t *testing.T) {
	filename := writeConfig(t, "status.yaml", cliFixture)
	frames := configuredCLIFrames(t, filename, "actual_work", "inactive")
	alpha := fakeHost("alpha", frames, nil)
	alpha.Capabilities.CanSudo = false
	zeta := fakeHost("zeta", map[string]string{
		"i.0.state":  "directory=yes\nreadable=yes\n.runner=yes\n.credentials=yes\nbin/Runner.Listener=yes\nversion=2.339.1",
		"i.0.unit":   "ActiveState=active\nUnitFileState=enabled\nbusy=yes",
		"i.0.runner": `{"gitHubUrl":"https://github.com/Zeta","agentName":"other"}`,
		"i.1.state":  "version=2.339.1", "i.1.unit": "",
	}, nil)
	empty := fakeHost("empty", map[string]string{
		"u.runpiper-retired.service.unit":      "ActiveState=inactive\nUnitFileState=disabled",
		"u.runpiper-retired.service.content":   "# Managed by runpiper\n# instance_id=retired\n# runner_dir=/srv/actions/retired\n# user=bot\n[Unit]\n",
		"u.actions.runner.legacy.service.unit": "ActiveState=active",
	}, nil)
	out, stderr, code := executeManaged(t, filename, fakeManager(alpha, zeta, empty), nil, "status")
	requireCLIResult(t, out, stderr, code, 0, "  -> diff: work_folder:", "  -> diff: agentName:",
		"empty: Orphan runpiper units", "user=bot dir=/srv/actions/retired",
		"remove: runpiper -c "+shellArg(filename)+" remove retired --host empty --wait-idle",
		"empty: Unmanaged runner services", "actions.runner.legacy.service")
	var rows []string
	for _, line := range strings.Split(out, "\n") {
		if line != "" && !strings.HasPrefix(line, " ") && !strings.Contains(line, ":") {
			rows = append(rows, strings.Join(strings.Fields(line), " "))
		}
	}
	if want := []string{
		"HOST INSTANCE CONFIG VER BUSY SERVICE _WORK",
		"alpha single drifted 2.338.2 (cfg 2.339.1) no inactive/enabled 24M",
		"empty - - - - - -", "zeta worker-01 conflict 2.339.1 yes active/enabled -",
		"zeta worker-02 unconfigured - no - -",
	}; !slices.Equal(rows, want) || stderr != "" {
		t.Fatalf("status rows = %q, stderr = %q", rows, stderr)
	}
	for _, fake := range []*transport.FakeTransport{alpha, empty, zeta} {
		calls := fake.Calls()
		if len(calls) != 3 || calls[0].RequirePrivilege || calls[1].Request.Args[1] != "true" ||
			calls[1].Request.AsRoot != fake.Capabilities.CanSudo || calls[2].Method != "Close" {
			t.Fatalf("%s received an unexpected status probe", fake.Name)
		}
	}

	out, stderr, code = executeManaged(t, filename, fakeManager(zeta), nil, "status", "--only", "worker-02")
	requireCLIResult(t, out, stderr, code, 0, "worker-02")
	if strings.Contains(out, "worker-01") || !strings.Contains(zeta.Calls()[4].Request.Args[4], "|runpiper-worker-01.service|") {
		t.Fatalf("filtered status should keep all declared units in the host scan:\n%s", out)
	}

	zeta.PreflightFunc = func(context.Context, bool) (transport.HostCapabilities, error) {
		return transport.HostCapabilities{}, errors.New("host unreachable")
	}
	out, stderr, code = executeManaged(t, filename, fakeManager(alpha, zeta), nil, "status", "--host", "zeta,alpha")
	requireCLIResult(t, out, stderr, code, 1, "alpha", "Error: zeta: host unreachable")
}

func TestApply(t *testing.T) {
	filename := writeConfig(t, "apply.yaml", cliFixture)
	frames := configuredCLIFrames(t, filename, "actual_work", "active")
	alpha := fakeHost("alpha", frames, func(req transport.ExecRequest) (transport.ExecResult, error) {
		if strings.Contains(req.Script, "id -gn") {
			return transport.ExecResult{Stdout: "missing\n"}, nil
		}
		return transport.ExecResult{}, errors.New("unexpected write in dry-run")
	})
	m := fakeManager(alpha)
	m.TokenOptions.IsTerminal = func() bool { t.Error("dry-run attempted to prompt"); return false }
	out, stderr, code := executeManaged(t, filename, m, nil, "apply", "--only", "single", "--dry-run", "--force",
		"--reconfigure", "--create-users", "--reinstall-binary", "--wait-idle", "--wait-timeout", "150ms")
	requireCLIResult(t, out, stderr, code, 0, "alpha/single: create user bot", "alpha/single: stop runpiper-single.service",
		"request removal token at https://github.com/Team/Repo/settings/actions/runners",
		"request registration token at https://github.com/Team/Repo/settings/actions/runners/new?arch=x64&os=linux",
		"verify cache or acquire runner release 2.339.1 (x64)", "mark pending, sync .env, sync .path")
	if calls := alpha.Calls(); len(calls) != 4 || !calls[0].RequirePrivilege || calls[1].Request.Args[1] != "false" {
		t.Fatal("apply dry-run should probe with privilege, skip work size, and resolve the user")
	}

	tarball := writeConfig(t, "actions-runner-linux-x64-2.339.1.tar.gz", "package bytes")
	var registered bool
	alpha = fakeHost("alpha", map[string]string{"i.0.state": "", "i.0.unit": ""}, func(req transport.ExecRequest) (transport.ExecResult, error) {
		switch {
		case strings.Contains(req.Script, "id -gn"):
			return transport.ExecResult{Stdout: "group=bot\n"}, nil
		case strings.Contains(req.Script, "exec ./config.sh"):
			secret, err := io.ReadAll(req.Stdin)
			if err != nil || string(secret) != "cli-test-token\n" || !slices.Contains(req.Args, "--replace") ||
				req.Env["https_proxy"] != "http://proxy.example:3128" || !slices.Equal(req.UnsetEnv, []string{"HTTPS_PROXY"}) {
				t.Error("apply did not forward stdin, --replace and the resolved environment to registration")
			}
			registered = true
		}
		return transport.ExecResult{}, nil
	})
	out, stderr, code = executeManaged(t, filename, fakeManager(alpha), strings.NewReader("cli-test-token\n"),
		"apply", "--host", "alpha", "--tarball", tarball, "--replace", "--token-stdin")
	requireCLIResult(t, out, stderr, code, 0, "verify cache or acquire "+tarball, "alpha/single: register runner")
	if !registered || !slices.ContainsFunc(alpha.Calls(), func(call transport.FakeCall) bool {
		return call.Method == "UploadFile" && call.LocalPath == tarball && call.RemotePath == "/srv/actions/.cache/"+filepath.Base(tarball)
	}) || strings.Contains(out+stderr, "cli-test-token") {
		t.Fatal("apply did not install the supplied tarball and register securely")
	}
}

func TestApplyReportsTargetErrorsOnce(t *testing.T) {
	filename := writeConfig(t, "apply.yaml", cliFixture)
	alpha := fakeHost("alpha", configuredCLIFrames(t, filename, "_work", "active"), func(req transport.ExecRequest) (transport.ExecResult, error) {
		if !strings.Contains(req.Script, "id -gn") {
			t.Fatalf("unexpected apply request: %+v", req)
		}
		return transport.ExecResult{Stdout: "missing\n"}, nil
	})
	zeta := fakeHost("zeta", nil, nil)
	zeta.PreflightFunc = func(context.Context, bool) (transport.HostCapabilities, error) {
		return transport.HostCapabilities{}, errors.New("host unreachable")
	}
	out, stderr, code := executeManaged(t, filename, fakeManager(alpha, zeta), nil, "apply", "--host", "alpha,zeta", "--dry-run")
	const want = "alpha/single: user \"bot\" does not exist; use --create-users\nzeta: host unreachable\nError: 2 target(s) failed\n"
	if out != "" || stderr != want || code != 1 {
		t.Fatalf("exit=%d stdout=%q stderr=%q; want exit=1, empty stdout, stderr=%q", code, out, stderr, want)
	}
}

func TestRemove(t *testing.T) {
	filename := writeConfig(t, "remove.yaml", cliFixture)
	frames := configuredCLIFrames(t, filename, "_work", "active")
	frames["i.0.unit"] += "\nbusy=yes"
	alpha := fakeHost("alpha", frames, func(req transport.ExecRequest) (transport.ExecResult, error) {
		if !req.AsRoot || !slices.Equal(req.Args, []string{"/srv/actions/single", "bot"}) || strings.Contains(req.Script, "rm -rf") {
			t.Fatal("dry-run should only verify the purge target")
		}
		return transport.ExecResult{}, nil
	})
	out, stderr, code := executeManaged(t, filename, fakeManager(alpha), nil, "remove", "single", "--purge-dir", "--local-only", "--dry-run")
	requireCLIResult(t, out, stderr, code, 0, "alpha/single: check idle, stop and disable unit", "clear local registration", "purge /srv/actions/single")
	if len(alpha.Calls()) != 4 || strings.Contains(out, "token") {
		t.Fatalf("unexpected local-only plan: %s", out)
	}

	var removed bool
	alpha = fakeHost("alpha", frames, func(req transport.ExecRequest) (transport.ExecResult, error) {
		if strings.Contains(req.Script, "exec ./config.sh") {
			secret, err := io.ReadAll(req.Stdin)
			if err != nil || string(secret) != "cli-test-token\n" || !slices.Equal(req.Args, []string{"remove", "--unattended"}) ||
				req.Env["https_proxy"] != "http://proxy.example:3128" || !slices.Equal(req.UnsetEnv, []string{"HTTPS_PROXY"}) {
				t.Error("remove did not forward stdin, arguments and the resolved environment to unregistration")
			}
			removed = true
		}
		return transport.ExecResult{}, nil
	})
	out, stderr, code = executeManaged(t, filename, fakeManager(alpha), strings.NewReader("cli-test-token\n"),
		"remove", "single", "--token-stdin", "--force", "--wait-idle", "--wait-timeout=1s")
	requireCLIResult(t, out, stderr, code, 0, "alpha/single: stop and disable unit", "alpha/single: unregister runner")
	if !removed || !slices.ContainsFunc(alpha.Calls(), func(call transport.FakeCall) bool {
		return slices.Equal(call.Request.Command, []string{"systemctl", "stop", "--", "runpiper-single.service"})
	}) || strings.Contains(out+stderr, "cli-test-token") {
		t.Fatal("forced remove did not stop the busy unit and unregister its runner")
	}
}

func TestService(t *testing.T) {
	filename := writeConfig(t, "service.yaml", cliFixture)
	frames := configuredCLIFrames(t, filename, "_work", "active")
	frames["i.0.unit"] += "\nbusy=yes"
	for _, action := range []string{"start", "stop", "restart"} {
		t.Run(action, func(t *testing.T) {
			var changed bool
			alpha := fakeHost("alpha", frames, func(req transport.ExecRequest) (transport.ExecResult, error) {
				changed = req.AsRoot && slices.Equal(req.Command, []string{"systemctl", action, "--", "runpiper-single.service"})
				return transport.ExecResult{}, nil
			})
			args := []string{"service", action, "--only", "single"}
			if action != "start" {
				args = append(args, "--force")
			}
			out, stderr, code := executeManaged(t, filename, fakeManager(alpha), nil, args...)
			requireCLIResult(t, out, stderr, code, 0, "alpha/single: "+action)
			if !changed {
				t.Fatalf("service did not forward action %q", action)
			}
		})
	}
	alpha := fakeHost("alpha", frames, func(req transport.ExecRequest) (transport.ExecResult, error) {
		if !slices.Equal(req.Args, []string{"runpiper-single.service"}) {
			t.Fatal("service should poll for idle before restart")
		}
		return transport.ExecResult{Stdout: "busy\n"}, nil
	})
	m := fakeManager(alpha)
	now := time.Unix(0, 0)
	m.Clock = func() time.Time { return now }
	m.Sleep = func(_ context.Context, duration time.Duration) error {
		if duration != 120*time.Millisecond {
			t.Fatalf("wait timeout = %s, want 120ms", duration)
		}
		now = now.Add(duration)
		return nil
	}
	out, stderr, code := executeManaged(t, filename, m, nil, "service", "restart", "--only", "single", "--wait-idle", "--wait-timeout", "120ms")
	requireCLIResult(t, out, stderr, code, 1, "waiting for Runner.Worker to exit", "timed out waiting for runpiper-single.service to become idle")

	frames["i.0.content"] = "[Unit]\nDescription=Manual service\n"
	unmanaged := fakeHost("alpha", frames, nil)
	zeta := fakeHost("zeta", nil, nil)
	zeta.PreflightFunc = func(context.Context, bool) (transport.HostCapabilities, error) {
		return transport.HostCapabilities{}, errors.New("host unreachable")
	}
	out, stderr, code = executeManaged(t, filename, fakeManager(unmanaged, zeta), nil,
		"service", "stop", "--host", "alpha,zeta", "--force")
	requireCLIResult(t, out, stderr, code, 1, "alpha/single: runpiper-single.service is not a managed unit", "zeta: host unreachable")
	if len(unmanaged.Calls()) != 3 {
		t.Fatal("service attempted to stop an unmanaged unit")
	}
}

func TestLogs(t *testing.T) {
	filename := writeConfig(t, "logs.yaml", cliFixture)
	for _, tc := range []struct {
		args, journalArgs []string
		wantCode          int
	}{
		{nil, []string{"-n", "100"}, 0},
		{[]string{"-f", "-n", "21", "--since", "2 hours ago"}, []string{"-n", "21", "-f", "--since", "2 hours ago"}, 0},
		{[]string{"--follow", "--lines=0"}, []string{"-n", "0", "-f"}, 1},
	} {
		alpha := fakeHost("alpha", nil, nil)
		alpha.ExecStreamFunc = func(_ context.Context, req transport.ExecRequest, stdout, stderr io.Writer) error {
			want := append([]string{"journalctl", "--no-pager", "-u", "runpiper-single.service"}, tc.journalArgs...)
			if !slices.Equal(req.Command, want) || !req.AsRoot {
				t.Fatalf("journal request = %+v, want %q as root", req, want)
			}
			if tc.wantCode != 0 {
				_, _ = fmt.Fprintln(stderr, "journal stderr")
				return errors.New("journal stream failed")
			}
			_, err := fmt.Fprintln(stdout, "journal stdout")
			return err
		}
		out, stderr, code := executeManaged(t, filename, fakeManager(alpha), nil, append([]string{"logs", "single"}, tc.args...)...)
		if tc.wantCode == 0 {
			requireCLIResult(t, out, stderr, code, 0, "journal stdout")
		} else {
			requireCLIResult(t, out, stderr, code, 1, "journal stderr", "Error: journal stream failed")
		}
		if calls := alpha.Calls(); len(calls) != 3 || calls[0].RequirePrivilege || calls[2].Method != "Close" {
			t.Fatal("logs should preflight, stream, and close the connection")
		}
	}
}

func TestClean(t *testing.T) {
	filename := writeConfig(t, "clean.yaml", cliFixture)
	frames := configuredCLIFrames(t, filename, "_work", "active")
	alpha := fakeHost("alpha", frames, func(req transport.ExecRequest) (transport.ExecResult, error) {
		if !req.AsRoot || !strings.Contains(req.Script, "dry_run=$5") || req.Args[0] != "/srv/actions/.cache" || req.Args[4] != "true" {
			t.Fatal("clean dry-run should only inspect the cache after probing")
		}
		return transport.ExecResult{Stdout: "remove /srv/actions/.cache/actions-runner-linux-x64-2.330.0.tar.gz\n"}, nil
	})
	out, stderr, code := executeManaged(t, filename, fakeManager(alpha), nil,
		"clean", "--only", "single", "--all", "--dry-run", "--wait-idle", "--wait-timeout=3s")
	requireCLIResult(t, out, stderr, code, 0, "alpha/single: check idle and stop unit", "clean work directory", "restore active unit",
		"alpha/single: clean diagnostic logs", "alpha: remove /srv/actions/.cache/")
	if len(alpha.Calls()) != 4 {
		t.Fatal("clean --all dry-run attempted a write")
	}

	empty := fakeHost("empty", nil, func(req transport.ExecRequest) (transport.ExecResult, error) {
		if !req.AsRoot || !strings.Contains(req.Script, "dry_run=$5") || req.Args[0] != "/srv/actions/.cache" || req.Args[4] != "false" {
			t.Fatal("clean --cache did not target the empty host's cache")
		}
		return transport.ExecResult{Stdout: "remove expired package\n"}, nil
	})
	out, stderr, code = executeManaged(t, filename, fakeManager(empty), nil, "clean", "--host", "empty", "--cache")
	requireCLIResult(t, out, stderr, code, 0, "empty: remove expired package")

	for _, tc := range []struct {
		args []string
		days string
	}{
		{nil, "7"}, {[]string{"--diag-days=0"}, "0"}, {[]string{"--diag-days", "14"}, "14"},
	} {
		alpha := fakeHost("alpha", frames, func(req transport.ExecRequest) (transport.ExecResult, error) {
			want := []string{"/srv/actions/single", "/srv/actions/single/_diag", tc.days}
			if req.AsRoot || req.AsUser != "bot" || !slices.Equal(req.Args, want) {
				t.Fatalf("unexpected diagnostic cleanup request: %+v", req)
			}
			return transport.ExecResult{}, nil
		})
		out, stderr, code := executeManaged(t, filename, fakeManager(alpha), nil,
			append([]string{"clean", "--host", "alpha", "--diag"}, tc.args...)...)
		requireCLIResult(t, out, stderr, code, 0, "alpha/single: clean diagnostic logs")
		if len(alpha.Calls()) != 4 {
			t.Fatal("clean --diag did not run exactly one cleanup command")
		}
	}
}

func TestManagedCommandErrors(t *testing.T) {
	filename := writeConfig(t, "errors.yaml", cliFixture+`
  another:
    ssh: nonexistent-host.invalid
    runners:
      - {id: single, platform: public, scope: org, target: Another}
`)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"status", "--host", "missing"}, `--host "missing" matches no host`},
		{[]string{"status", "--only="}, "--only requires an instance or group ID"},
		{[]string{"apply", "--only", "missing"}, `--only "missing" matches no instance`},
		{[]string{"apply", "--wait-timeout", "eventually"}, "invalid argument"},
		{[]string{"apply", "--upgrade", "--reinstall-binary"}, "--upgrade and --reinstall-binary are mutually exclusive"},
		{[]string{"apply", "--tarball", filepath.Join(t.TempDir(), "absent.tar.gz")}, "absent.tar.gz"},
		{[]string{"remove"}, "specify one or more instance IDs, --only, or --orphans"},
		{[]string{"remove", "single", "--only", "worker"}, "mutually exclusive"},
		{[]string{"remove", "single", "--orphans"}, "mutually exclusive"},
		{[]string{"remove", "--only", "worker", "--orphans"}, "mutually exclusive"},
		{[]string{"remove", "--only="}, "--only requires an instance or group ID"},
		{[]string{"remove", "worker-01", "worker-01"}, `duplicate instance ID "worker-01"`},
		{[]string{"remove", "single"}, `instance "single" matches hosts alpha, another`},
		{[]string{"remove", "retired"}, "specify one --host to look for its managed unit"},
		{[]string{"service"}, "accepts 1 arg(s), received 0"},
		{[]string{"service", "reload"}, `invalid argument "reload"`},
		{[]string{"service", "restart", "extra"}, "accepts 1 arg(s), received 2"},
		{[]string{"logs"}, "accepts 1 arg(s), received 0"},
		{[]string{"logs", "single"}, `instance "single" matches hosts alpha, another`},
		{[]string{"logs", "single", "--host", "alpha", "-n", "-1"}, "log line count must be non-negative"},
		{[]string{"clean"}, "select at least one of --work, --diag, --cache or --all"},
		{[]string{"clean", "--diag", "--diag-days=-1"}, "--diag-days must be non-negative"},
		{[]string{"clean", "--work", "--force"}, "unknown flag: --force"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			out, stderr, code := executeManaged(t, filename, fakeManager(), nil, tc.args...)
			requireCLIResult(t, out, stderr, code, 1, tc.want)
			if out != "" || strings.Contains(stderr, "unexpected connection") || strings.Contains(stderr, "Usage:") {
				t.Fatalf("expected early validation failure, stdout=%q stderr=%q", out, stderr)
			}
		})
	}
}

func TestApplyOrphanReminders(t *testing.T) {
	filename := writeConfig(t, "orphans.yaml", cliFixture)
	frames := configuredCLIFrames(t, filename, "_work", "active")
	frames["u.runpiper-old-01.service.unit"] = "ActiveState=active\nUnitFileState=enabled\nbusy=yes"
	frames["u.runpiper-old-01.service.content"] = "# Managed by runpiper\n# instance_id=old-01\n# runner_dir=/srv/actions/old-01\n# user=bot\n[Unit]\n"

	emptyFrames := map[string]string{
		"u.runpiper-retired.service.unit":    "ActiveState=inactive\nUnitFileState=disabled",
		"u.runpiper-retired.service.content": "# Managed by runpiper\n# instance_id=retired\n# runner_dir=/srv/actions/retired\n# user=bot\n[Unit]\n",
	}

	resolveBot := func(req transport.ExecRequest) (transport.ExecResult, error) {
		if strings.Contains(req.Script, "id -gn") {
			return transport.ExecResult{Stdout: "group=bot\n"}, nil
		}
		return transport.ExecResult{}, errors.New("unexpected write in dry-run")
	}

	t.Run("full apply dry-run reports orphans and commands", func(t *testing.T) {
		alpha := fakeHost("alpha", frames, resolveBot)
		empty := fakeHost("empty", emptyFrames, nil)
		out, stderr, code := executeManaged(t, filename, fakeManager(alpha, empty), nil, "apply", "--host", "alpha,empty", "--dry-run")
		requireCLIResult(t, out, stderr, code, 0,
			"alpha/single: no changes",
			"warning: found 2 orphan runpiper unit(s) not declared in config (apply does not delete them):",
			"alpha  runpiper-old-01.service  active/enabled  busy  user=bot dir=/srv/actions/old-01",
			"empty  runpiper-retired.service  inactive/disabled  user=bot dir=/srv/actions/retired",
			"To remove them, run:",
			"runpiper -c "+shellArg(filename)+" remove old-01 --host alpha --wait-idle",
			"runpiper -c "+shellArg(filename)+" remove retired --host empty --wait-idle",
			"Or remove all removable orphans across these hosts at once:",
			"runpiper -c "+shellArg(filename)+" remove --orphans --host alpha --host empty --wait-idle",
			"--purge-dir", "--local-only",
		)
		if !strings.HasPrefix(stderr, "\nwarning:") {
			t.Fatalf("expected leading blank line before warning when summaries were printed, got:\n%q", stderr)
		}
		if strings.Contains(out, "warning:") {
			t.Fatalf("orphan warning should be written to stderr, not stdout:\n%s", out)
		}
	})

	t.Run("only flag suppresses orphan reminders", func(t *testing.T) {
		alpha := fakeHost("alpha", frames, resolveBot)
		out, stderr, code := executeManaged(t, filename, fakeManager(alpha), nil, "apply", "--host", "alpha", "--only", "single", "--dry-run")
		requireCLIResult(t, out, stderr, code, 0, "alpha/single: no changes")
		if stderr != "" {
			t.Fatalf("expected empty stderr with --only, got:\n%s", stderr)
		}
	})

	t.Run("empty host has no leading blank line", func(t *testing.T) {
		empty := fakeHost("empty", emptyFrames, nil)
		out, stderr, code := executeManaged(t, filename, fakeManager(empty), nil, "apply", "--host", "empty", "--dry-run")
		requireCLIResult(t, out, stderr, code, 0,
			"warning: found 1 orphan runpiper unit(s)",
			"To remove it, run:",
			"runpiper -c "+shellArg(filename)+" remove retired --host empty --wait-idle",
		)
		if out != "" || strings.HasPrefix(stderr, "\n") {
			t.Fatalf("unexpected stdout=%q stderr=%q", out, stderr)
		}
	})

	t.Run("invalid and tampered metadata omit remove commands and raw user", func(t *testing.T) {
		badFrames := map[string]string{
			"u.runpiper-noheader.service.unit":    "ActiveState=inactive\nUnitFileState=disabled",
			"u.runpiper-noheader.service.content": "[Unit]\nDescription=custom\n",
			"u.runpiper-tampered.service.unit":    "ActiveState=active\nUnitFileState=enabled",
			"u.runpiper-tampered.service.content": "# Managed by runpiper\n# instance_id=tampered\n# runner_dir=/srv/actions/tampered\n# user=bot\x1b[31m\n[Unit]\n",
			"u.runpiper-rootunit.service.unit":    "ActiveState=inactive\nUnitFileState=disabled",
			"u.runpiper-rootunit.service.content": "# Managed by runpiper\n# instance_id=rootunit\n# runner_dir=/srv/actions/rootunit\n# user=root\n[Unit]\n",
		}
		empty := fakeHost("empty", badFrames, nil)
		out, stderr, code := executeManaged(t, filename, fakeManager(empty), nil, "apply", "--host", "empty", "--dry-run")
		requireCLIResult(t, out, stderr, code, 0,
			"warning: found 3 orphan runpiper unit(s)",
			"runpiper-noheader.service  inactive/disabled  unit lacks a runpiper ownership header",
			"runpiper-tampered.service  active/enabled  invalid ownership metadata\n",
			"runpiper-rootunit.service  inactive/disabled  invalid ownership metadata\n",
			"lack valid runpiper ownership metadata and must be inspected/removed manually.",
		)
		for _, forbidden := range []string{"To remove", "--purge-dir", "\x1b[31m", "user=root", "runpiper-noheader.service: runpiper-noheader.service", "in runpiper-tampered.service"} {
			if strings.Contains(stderr, forbidden) {
				t.Fatalf("stderr unexpectedly contained %q:\n%s", forbidden, stderr)
			}
		}
	})

	t.Run("mixed valid and single invalid orphan", func(t *testing.T) {
		mixedFrames := map[string]string{
			"u.runpiper-retired.service.unit":     "ActiveState=inactive\nUnitFileState=disabled",
			"u.runpiper-retired.service.content":  "# Managed by runpiper\n# instance_id=retired\n# runner_dir=/srv/actions/retired\n# user=bot\n[Unit]\n",
			"u.runpiper-noheader.service.unit":    "ActiveState=active\nUnitFileState=enabled\nbusy=yes",
			"u.runpiper-noheader.service.content": "[Unit]\nDescription=custom\n",
		}
		empty := fakeHost("empty", mixedFrames, nil)
		_, stderr, code := executeManaged(t, filename, fakeManager(empty), nil, "apply", "--host", "empty", "--dry-run")
		requireCLIResult(t, "", stderr, code, 0,
			"To remove the removable unit, run:",
			"runpiper -c "+shellArg(filename)+" remove retired --host empty --wait-idle",
			"--purge-dir",
			"Note: runpiper-noheader.service on empty lacks valid runpiper ownership metadata and must be inspected/removed manually.",
		)
	})

	t.Run("partial host failure still reports orphans on healthy host", func(t *testing.T) {
		zeta := fakeHost("zeta", nil, nil)
		zeta.PreflightFunc = func(context.Context, bool) (transport.HostCapabilities, error) {
			return transport.HostCapabilities{}, errors.New("host unreachable")
		}
		empty := fakeHost("empty", emptyFrames, nil)
		_, stderr, code := executeManaged(t, filename, fakeManager(zeta, empty), nil, "apply", "--host", "zeta,empty", "--dry-run")
		requireCLIResult(t, "", stderr, code, 1,
			"zeta: host unreachable",
			"warning: found 1 orphan runpiper unit(s)",
			"To remove it, run:",
			"runpiper -c "+shellArg(filename)+" remove retired --host empty --wait-idle",
			"Error: 1 target(s) failed",
		)
	})

	t.Run("status shows busy and sanitizes tampered orphan metadata", func(t *testing.T) {
		statusFrames := map[string]string{
			"u.runpiper-busyold.service.unit":     "ActiveState=active\nUnitFileState=enabled\nbusy=yes",
			"u.runpiper-busyold.service.content":  "# Managed by runpiper\n# instance_id=busyold\n# runner_dir=/srv/actions/busyold\n# user=bot\n[Unit]\n",
			"u.runpiper-tampered.service.unit":    "ActiveState=active\nUnitFileState=enabled",
			"u.runpiper-tampered.service.content": "# Managed by runpiper\n# instance_id=tampered\n# runner_dir=/srv/actions/tampered\n# user=bot\x1b[31m\n[Unit]\n",
		}
		empty := fakeHost("empty", statusFrames, nil)
		out, stderr, code := executeManaged(t, filename, fakeManager(empty), nil, "status", "--host", "empty")
		requireCLIResult(t, out, stderr, code, 0,
			"empty: Orphan runpiper units",
			"runpiper-busyold.service  active/enabled  busy  user=bot dir=/srv/actions/busyold",
			"remove: runpiper -c "+shellArg(filename)+" remove busyold --host empty --wait-idle",
			"runpiper-tampered.service  active/enabled  invalid ownership metadata\n",
		)
		for _, forbidden := range []string{"\x1b[31m", "remove tampered"} {
			if strings.Contains(out, forbidden) {
				t.Fatalf("status stdout unexpectedly contained %q:\n%s", forbidden, out)
			}
		}
	})

	t.Run("config flag quoting and RUNPIPER_CONFIG omission", func(t *testing.T) {
		spaced := writeConfig(t, "my config.yaml", cliFixture)
		empty := fakeHost("empty", emptyFrames, nil)
		_, stderr, code := executeManaged(t, spaced, fakeManager(empty), nil, "apply", "--host", "empty", "--dry-run")
		if code != 0 || !strings.Contains(stderr, "runpiper -c "+shellArg(spaced)+" remove retired --host empty --wait-idle") {
			t.Fatalf("spaced config command mismatch (code=%d):\n%s", code, stderr)
		}

		if got := removeOrphanCommand("empty", "retired", "-dash.yaml"); got != "runpiper -c=-dash.yaml remove retired --host empty --wait-idle" {
			t.Fatalf("dash config command = %q", got)
		}

		t.Setenv("RUNPIPER_CONFIG", filename)
		var stdout, envStderr bytes.Buffer
		cmd := newRootCommand(&stdout, &envStderr, func() *runner.Manager { return fakeManager(fakeHost("empty", emptyFrames, nil)) })
		cmd.SetArgs([]string{"apply", "--host", "empty", "--dry-run"})
		if gotCode := runCommand(t.Context(), cmd); gotCode != 0 {
			t.Fatalf("RUNPIPER_CONFIG apply failed: code=%d stderr=%s", gotCode, envStderr.String())
		}
		if !strings.Contains(envStderr.String(), "  runpiper remove retired --host empty --wait-idle\n") {
			t.Fatalf("expected command without -c when RUNPIPER_CONFIG is used, got:\n%s", envStderr.String())
		}
	})

	t.Run("bulk orphan hint excludes host with only malformed orphan", func(t *testing.T) {
		alphaFrames := configuredCLIFrames(t, filename, "_work", "active")
		alphaFrames["u.runpiper-old-01.service.unit"] = "ActiveState=inactive\nUnitFileState=disabled"
		alphaFrames["u.runpiper-old-01.service.content"] = "# Managed by runpiper\n# instance_id=old-01\n# runner_dir=/srv/actions/old-01\n# user=bot\n[Unit]\n"
		alphaFrames["u.runpiper-old-02.service.unit"] = "ActiveState=inactive\nUnitFileState=disabled"
		alphaFrames["u.runpiper-old-02.service.content"] = "# Managed by runpiper\n# instance_id=old-02\n# runner_dir=/srv/actions/old-02\n# user=bot\n[Unit]\n"
		badEmpty := map[string]string{
			"u.runpiper-broken.service.unit":    "ActiveState=inactive\nUnitFileState=disabled",
			"u.runpiper-broken.service.content": "[Unit]\nDescription=manual\n",
		}
		alpha := fakeHost("alpha", alphaFrames, resolveBot)
		empty := fakeHost("empty", badEmpty, nil)
		_, stderr, code := executeManaged(t, filename, fakeManager(alpha, empty), nil, "apply", "--host", "alpha,empty", "--dry-run")
		requireCLIResult(t, "", stderr, code, 0,
			"Or remove all removable orphans on alpha at once:",
			"runpiper -c "+shellArg(filename)+" remove --orphans --host alpha --wait-idle",
		)
		if strings.Contains(stderr, "--orphans --host alpha --host empty") {
			t.Fatalf("bulk hint should exclude host with only malformed orphan:\n%s", stderr)
		}
	})
}

func TestFormatShellArg(t *testing.T) {
	for _, tc := range []struct {
		value   string
		posix   string
		windows string
	}{
		{`./config-prod.yaml`, `./config-prod.yaml`, `./config-prod.yaml`},
		{`C:\work\config.yaml`, `'C:\work\config.yaml'`, `C:\work\config.yaml`},
		{`C:\my work\config.yaml`, `'C:\my work\config.yaml'`, `"C:\my work\config.yaml"`},
		{`C:\my work\`, `'C:\my work\'`, `"C:\my work\\"`},
		{`@config.yaml`, `@config.yaml`, `"@config.yaml"`},
		{``, `''`, `""`},
		{`a'b"c`, `'a'"'"'b"c'`, `"a'b\"c"`},
		{`a\\"b`, `'a\\"b'`, `"a\\\\\"b"`},
	} {
		if got := formatShellArg(tc.value, false); got != tc.posix {
			t.Errorf("formatShellArg(%q, false) = %q; want %q", tc.value, got, tc.posix)
		}
		if got := formatShellArg(tc.value, true); got != tc.windows {
			t.Errorf("formatShellArg(%q, true) = %q; want %q", tc.value, got, tc.windows)
		}
	}
}

func TestStatusJSON(t *testing.T) {
	filename := writeConfig(t, "status-json.yaml", cliFixture)
	frames := configuredCLIFrames(t, filename, "actual_work", "inactive")
	frames["i.0.unit"] += "\nSubState=dead\nNeedDaemonReload=yes\npending=yes"
	alpha := fakeHost("alpha", frames, nil)
	zeta := fakeHost("zeta", map[string]string{
		"i.0.state":  "directory=yes\nreadable=yes\n.runner=yes\n.credentials=yes\nbin/Runner.Listener=yes\nversion=2.339.1",
		"i.0.unit":   "exists=yes\nActiveState=active\nSubState=running\nUnitFileState=enabled\nbusy=yes",
		"i.0.runner": `{"gitHubUrl":"https://github.com/Zeta","agentName":"other <x&y>"}`,
		"i.1.state":  "directory=yes\nreadable=yes\n.runner=yes\nversion=2.339.1",
		"i.1.unit":   "",
	}, nil)
	empty := fakeHost("empty", map[string]string{
		"u.runpiper-retired-01.service.unit":    "ActiveState=inactive\nUnitFileState=disabled",
		"u.runpiper-retired-01.service.content": "# Managed by runpiper\n# instance_id=retired-01\n# runner_dir=/srv/actions/retired-01\n# user=bot\n[Unit]\n",
		"u.runpiper-retired-02.service.unit":    "ActiveState=active\nUnitFileState=enabled\nbusy=yes",
		"u.runpiper-retired-02.service.content": "# Managed by runpiper\n# instance_id=retired-02\n# runner_dir=/srv/actions/retired-02\n# user=bot\n[Unit]\n",
		"u.runpiper-tampered.service.unit":      "ActiveState=active\nUnitFileState=enabled",
		"u.runpiper-tampered.service.content":   "# Managed by runpiper\n# instance_id=tampered\n# runner_dir=/srv/actions/tampered\n# user=bot\x1b[31m\n[Unit]\n",
		"u.actions.runner.legacy.service.unit":  "ActiveState=active\nUnitFileState=enabled",
	}, nil)

	// Table mode also prints per-host remove-all hint when >=2 removable orphans exist.
	tableOut, tableErr, tableCode := executeManaged(t, filename, fakeManager(empty), nil, "status", "--host", "empty")
	requireCLIResult(t, tableOut, tableErr, tableCode, 0,
		"remove all: runpiper -c "+shellArg(filename)+" remove --orphans --host empty --wait-idle",
	)

	out, stderr, code := executeManaged(t, filename, fakeManager(alpha, empty, zeta), nil, "status", "--json")
	if code != 0 || stderr != "" {
		t.Fatalf("status --json exit=%d stderr=%q\nout:\n%s", code, stderr, out)
	}
	if strings.Contains(out, `\u003c`) || strings.Contains(out, `\u0026`) || strings.Contains(out, `\u001b`) || strings.Contains(out, "bot\x1b") {
		t.Fatalf("unexpected escaping or tampered metadata leak in JSON:\n%s", out)
	}
	var parsed statusJSON
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if len(parsed.Hosts) != 3 {
		t.Fatalf("expected 3 hosts, got %d", len(parsed.Hosts))
	}
	// Verify alpha (drifted, version mismatch, daemon-reload + pending).
	hAlpha := parsed.Hosts[0]
	if hAlpha.Host != "alpha" || hAlpha.Arch != "x64" || len(hAlpha.Instances) != 1 {
		t.Fatalf("unexpected alpha host: %+v", hAlpha)
	}
	inst := hAlpha.Instances[0]
	if inst.ConfigState != "drifted" || !inst.VersionMismatch || inst.InstalledVersion != "2.338.2" ||
		inst.ConfiguredVersion != "2.339.1" || inst.Arch != "x64" || !inst.Service.NeedDaemonReload || !inst.Service.PendingRestart ||
		inst.WorkSize != "24M" || len(inst.Diffs) == 0 {
		t.Fatalf("unexpected alpha instance: %+v", inst)
	}
	// Verify empty host has non-null slices and sanitized tampered orphan.
	hEmpty := parsed.Hosts[1]
	if hEmpty.Instances == nil || len(hEmpty.Instances) != 0 || len(hEmpty.OrphanUnits) != 3 || len(hEmpty.UnmanagedUnits) != 1 {
		t.Fatalf("unexpected empty host: %+v", hEmpty)
	}
	tampered := hEmpty.OrphanUnits[2]
	if tampered.Removable || tampered.InstanceID != "" || tampered.User != "" || tampered.RunnerDir != "" || tampered.HeaderError != "invalid ownership metadata" {
		t.Fatalf("tampered orphan not sanitized: %+v", tampered)
	}
	// Verify zeta broken instance includes diffs and empty installed_version when listener absent.
	hZeta := parsed.Hosts[2]
	if len(hZeta.Instances) != 2 || hZeta.Instances[1].ConfigState != "broken" || len(hZeta.Instances[1].Diffs) == 0 || hZeta.Instances[1].InstalledVersion != "" {
		t.Fatalf("unexpected zeta instances: %+v", hZeta.Instances)
	}

	// Verify --only filtering parity with --json and version: latest => version_mismatch: false.
	latestCfg := writeConfig(t, "status-latest.yaml", strings.Replace(cliFixture, "version: v2.339.1", "version: latest", 1))
	zetaWithOrphan := fakeHost("zeta", map[string]string{
		"i.0.state":                            "directory=yes\nreadable=yes\n.runner=yes\n.credentials=yes\nbin/Runner.Listener=yes\nversion=2.338.2",
		"i.0.unit":                             "exists=yes\nActiveState=active\nUnitFileState=enabled",
		"i.0.runner":                           `{"gitHubUrl":"https://github.com/Zeta","agentName":"linux-01","workFolder":"_work"}`,
		"i.1.state":                            "directory=yes\nreadable=yes\nbin/Runner.Listener=yes\nversion=2.338.2",
		"i.1.unit":                             "",
		"u.runpiper-old.service.unit":          "ActiveState=inactive\nUnitFileState=disabled",
		"u.runpiper-old.service.content":       "# Managed by runpiper\n# instance_id=old\n# runner_dir=/srv/actions/old\n# user=bot\n[Unit]\n",
		"u.actions.runner.legacy.service.unit": "ActiveState=active\nUnitFileState=enabled",
	}, nil)
	out, stderr, code = executeManaged(t, latestCfg, fakeManager(zetaWithOrphan), nil, "status", "--only", "worker-01", "--json")
	if code != 0 || stderr != "" {
		t.Fatalf("filtered status --json exit=%d stderr=%q", code, stderr)
	}
	var filteredJSON statusJSON
	if err := json.Unmarshal([]byte(out), &filteredJSON); err != nil {
		t.Fatalf("filtered JSON invalid: %v\n%s", err, out)
	}
	if len(filteredJSON.Hosts) != 1 || filteredJSON.Hosts[0].Host != "zeta" ||
		len(filteredJSON.Hosts[0].Instances) != 1 || filteredJSON.Hosts[0].Instances[0].InstanceID != "worker-01" ||
		filteredJSON.Hosts[0].Instances[0].VersionMismatch ||
		len(filteredJSON.Hosts[0].OrphanUnits) != 1 || len(filteredJSON.Hosts[0].UnmanagedUnits) != 1 {
		t.Fatalf("unexpected filtered status JSON: %+v", filteredJSON)
	}

	// Verify partial host failure keeps stdout valid JSON and exits 1.
	zeta.PreflightFunc = func(context.Context, bool) (transport.HostCapabilities, error) {
		return transport.HostCapabilities{}, errors.New("host unreachable")
	}
	out, stderr, code = executeManaged(t, filename, fakeManager(alpha, zeta), nil, "status", "--host", "alpha,zeta", "--json")
	if code != 1 || !strings.Contains(stderr, "Error: zeta: host unreachable") {
		t.Fatalf("partial failure exit=%d stderr=%q", code, stderr)
	}
	var partial statusJSON
	if err := json.Unmarshal([]byte(out), &partial); err != nil {
		t.Fatalf("partial failure stdout is not valid JSON: %v\n%s", err, out)
	}
	if len(partial.Hosts) != 2 || partial.Hosts[1].Host != "zeta" || partial.Hosts[1].Error != "host unreachable" || partial.Hosts[1].Arch != "" ||
		partial.Hosts[1].Instances == nil || partial.Hosts[1].OrphanUnits == nil || partial.Hosts[1].UnmanagedUnits == nil {
		t.Fatalf("unexpected partial failure host JSON: %+v", partial.Hosts)
	}
}

func TestApplyDiffAndUpgradeCLI(t *testing.T) {
	filename := writeConfig(t, "apply-diff.yaml", cliFixture)
	frames := configuredCLIFrames(t, filename, "_work", "active")
	frames["i.0.dotenv"] = "SUPER_SECRET=123\n"
	frames["i.0.dotpath"] = "/usr/bin\n"
	alpha := fakeHost("alpha", frames, func(req transport.ExecRequest) (transport.ExecResult, error) {
		if strings.Contains(req.Script, "id -gn") {
			return transport.ExecResult{Stdout: "group=bot\n"}, nil
		}
		return transport.ExecResult{}, errors.New("unexpected write in dry-run")
	})
	out, stderr, code := executeManaged(t, filename, fakeManager(alpha), nil, "apply", "--host", "alpha", "--upgrade", "--diff", "--dry-run")
	requireCLIResult(t, out, stderr, code, 0,
		"alpha/single: upgrade runner release 2.338.2 -> 2.339.1 (x64)",
		"# /srv/actions/single/.env: clear existing non-empty content (content redacted) -> empty (0644 bot:bot)",
		"--- a/srv/actions/single/.path",
		"-/usr/bin",
		"+/usr/bin:/bin",
	)
	if strings.Contains(out+stderr, "SUPER_SECRET") {
		t.Fatalf("diff leaked .env secret:\n%s\n%s", out, stderr)
	}

	// Mutual exclusivity fails fast even before loading a missing config file.
	missingCfg := filepath.Join(t.TempDir(), "missing.yaml")
	out, stderr, code = executeManaged(t, missingCfg, fakeManager(), nil, "apply", "--upgrade", "--reinstall-binary")
	requireCLIResult(t, out, stderr, code, 1, "--upgrade and --reinstall-binary are mutually exclusive")
}

func TestRemoveBatchAndOrphansCLI(t *testing.T) {
	filename := writeConfig(t, "remove-batch.yaml", cliFixture)
	zetaFrames := map[string]string{
		"i.0.state":   "directory=yes\nreadable=yes\n.runner=yes\n.credentials=yes",
		"i.0.unit":    "exists=yes\nActiveState=inactive\nUnitFileState=disabled",
		"i.0.runner":  `{"gitHubUrl":"https://github.com/Zeta","agentName":"linux-01","workFolder":"_work"}`,
		"i.0.content": "# Managed by runpiper\n# instance_id=worker-01\n# runner_dir=/srv/actions/worker-01\n# user=bot\n[Unit]\n",
		"i.1.state":   "directory=yes\nreadable=yes\n.runner=yes\n.credentials=yes",
		"i.1.unit":    "exists=yes\nActiveState=inactive\nUnitFileState=disabled",
		"i.1.runner":  `{"gitHubUrl":"https://github.com/Zeta","agentName":"linux-02","workFolder":"_work"}`,
		"i.1.content": "# Managed by runpiper\n# instance_id=worker-02\n# runner_dir=/srv/actions/worker-02\n# user=bot\n[Unit]\n",
	}
	zeta := fakeHost("zeta", zetaFrames, func(transport.ExecRequest) (transport.ExecResult, error) {
		return transport.ExecResult{}, nil
	})
	out, stderr, code := executeManaged(t, filename, fakeManager(zeta), nil, "remove", "--only", "worker", "--local-only")
	requireCLIResult(t, out, stderr, code, 0, "zeta/worker-01: clear local registration", "zeta/worker-02: clear local registration")

	// Multi-positional remove across alpha and zeta.
	alpha := fakeHost("alpha", configuredCLIFrames(t, filename, "_work", "inactive"), func(transport.ExecRequest) (transport.ExecResult, error) {
		return transport.ExecResult{}, nil
	})
	zeta2 := fakeHost("zeta", zetaFrames, func(transport.ExecRequest) (transport.ExecResult, error) {
		return transport.ExecResult{}, nil
	})
	out, stderr, code = executeManaged(t, filename, fakeManager(alpha, zeta2), nil, "remove", "single", "worker-02", "--local-only")
	requireCLIResult(t, out, stderr, code, 0, "alpha/single: clear local registration", "zeta/worker-02: clear local registration")

	// --orphans end-to-end CLI execution.
	empty := fakeHost("empty", map[string]string{
		"u.runpiper-old-01.service.unit":    "ActiveState=inactive\nUnitFileState=disabled",
		"u.runpiper-old-01.service.content": "# Managed by runpiper\n# instance_id=old-01\n# runner_dir=/srv/actions/old-01\n# user=bot\n[Unit]\n",
	}, func(req transport.ExecRequest) (transport.ExecResult, error) {
		if strings.Contains(req.Script, `runner_section "o.$index"`) {
			return transport.ExecResult{Stdout: fmt.Sprintf(
				"---RP-%s-BEGIN o.0.state---\ndirectory=yes\nreadable=yes\n---RP-%s-END o.0.state---\n---RP-%s-BEGIN done---\n\n---RP-%s-END done---\n",
				req.Args[0], req.Args[0], req.Args[0], req.Args[0],
			)}, nil
		}
		return transport.ExecResult{}, nil
	})
	out, stderr, code = executeManaged(t, filename, fakeManager(empty), nil, "remove", "--orphans", "--host", "empty", "--local-only")
	requireCLIResult(t, out, stderr, code, 0, "empty/old-01: clear local registration")
}

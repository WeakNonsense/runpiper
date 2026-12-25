package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/WeakNonsense/runpiper/internal/config"
	"github.com/WeakNonsense/runpiper/internal/systemd"
	"github.com/WeakNonsense/runpiper/internal/token"
	"github.com/WeakNonsense/runpiper/internal/transport"
)

func testSpec() config.RunnerSpec {
	return config.RunnerSpec{
		Host: "a", InstanceID: "alpha", GroupID: "alpha", RunnerName: "alpha", RunnerDir: "/mnt/runner/alpha",
		BaseDir: "/mnt/runner", CacheDir: "/mnt/runner/.cache", PlatformHost: "github.com", Scope: "org",
		Target: "Example", Version: "2.338.2", User: "bot", WorkFolder: "_work", RunnerGroup: "Default",
		Arch: "auto", Labels: []string{"build"},
	}
}

func testUnit(t *testing.T, spec config.RunnerSpec) string {
	t.Helper()
	content, err := systemd.RenderUnit(spec, "bot")
	if err != nil {
		t.Fatal(err)
	}
	return content
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func configuredFrames(t *testing.T, spec config.RunnerSpec, extra string) map[string]string {
	t.Helper()
	frames := map[string]string{
		"i.0.state": "directory=yes\nreadable=yes\n.runner=yes\n.credentials=yes\n" +
			MetaFilename + "=yes\nbin/Runner.Listener=yes\nrunsvc=yes\nrunsvc_owner=bot:bot\nversion=2.338.2\n" +
			"dotenv_regular=yes\ndotenv_readable=yes\ndotenv_mode=644\ndotenv_owner=" + spec.User + ":bot\n",
		"i.0.runner": "\xef\xbb\xbf" + asJSON(t, DotRunner{
			GitHubURL: " HTTPS://GITHUB.COM/" + spec.Target + "/ ", AgentName: spec.RunnerName,
			PoolName: spec.RunnerGroup, WorkFolder: spec.WorkFolder,
		}),
		"i.0.meta":    "\xef\xbb\xbf" + asJSON(t, BuildDeployMeta(spec)),
		"i.0.unit":    "exists=yes\nActiveState=active\nSubState=running\nUnitFileState=enabled\nMainPID=123\nControlGroup=/system.slice/" + spec.UnitName() + "\n" + extra,
		"i.0.content": testUnit(t, spec),
		"i.0.dotenv":  "",
	}
	if spec.Path != "" {
		frames["i.0.state"] += "dotpath_regular=yes\ndotpath_readable=yes\ndotpath_mode=644\ndotpath_owner=" + spec.User + ":bot\n"
		frames["i.0.dotpath"] = spec.Path + "\n"
	}
	return frames
}

func probeReply(nonce string, sections map[string]string) transport.ExecResult {
	var out strings.Builder
	for tag, data := range sections {
		_, _ = fmt.Fprintf(&out, "---RP-%s-BEGIN %s---\n%s\n---RP-%s-END %s---\n", nonce, tag, data, nonce, tag)
	}
	_, _ = fmt.Fprintf(&out, "---RP-%s-BEGIN done---\n\n---RP-%s-END done---\n", nonce, nonce)
	return transport.ExecResult{Stdout: out.String()}
}

func fixture(t *testing.T, hosts []config.HostSpec, frames map[string]map[string]string) (*Manager, map[string]*transport.FakeTransport, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	t.Setenv("RUNNER_TOKEN", "")
	if err := os.Unsetenv("RUNNER_TOKEN"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RUNNER_DOWNLOAD_TOKEN", "")
	fakes := make(map[string]*transport.FakeTransport)
	for _, host := range hosts {
		f := &transport.FakeTransport{Name: host.Name, Capabilities: transport.HostCapabilities{Arch: "x64", CanSudo: true}}
		f.ExecFunc = func(_ context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
			switch req.Script {
			case probeScript:
				sections := maps.Clone(frames[host.Name])
				if req.Args[5] == "true" {
					if sections == nil {
						sections = make(map[string]string)
					}
					if _, ok := sections["users"]; !ok {
						var users strings.Builder
						for user := range strings.SplitSeq(req.Args[6], ",") {
							if user != "" {
								fmt.Fprintf(&users, "%s=exists:bot\n", user)
							}
						}
						sections["users"] = users.String()
					}
				}
				return probeReply(req.Args[0], sections), nil
			case teardownUnitScript:
				return transport.ExecResult{Stdout: "unit_removed=yes\n"}, nil
			case stopAndConfirmStoppedScript:
				if req.Args[3] == "true" {
					return transport.ExecResult{Stdout: "unit_stopped=yes\n"}, nil
				}
			case cleanCacheBatchScript:
				sections := make(map[string]string)
				for i := range (len(req.Args) - 3) / 3 {
					sections[fmt.Sprintf("c.%d.out", i)] = ""
					sections[fmt.Sprintf("c.%d.rc", i)] = "0"
				}
				return probeReply(req.Args[0], sections), nil
			}
			return transport.ExecResult{}, nil
		}
		fakes[host.Name] = f
	}
	var out, stderr bytes.Buffer
	return &Manager{
		Config: &config.Config{Hosts: hosts}, Stdout: &out, Stderr: &stderr,
		TransportFactory: func(host config.HostSpec) (transport.Transport, error) { return fakes[host.Name], nil },
	}, fakes, &out, &stderr
}

func oneHost(spec config.RunnerSpec) []config.HostSpec {
	return []config.HostSpec{{Name: spec.Host, BaseDir: spec.BaseDir, CacheDir: spec.CacheDir, Instances: []config.RunnerSpec{spec}}}
}

func fixtureSingle(t *testing.T, spec config.RunnerSpec, frames map[string]string) (*Manager, *transport.FakeTransport, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	m, fakes, out, stderr := fixture(t, oneHost(spec), map[string]map[string]string{spec.Host: frames})
	return m, fakes[spec.Host], out, stderr
}

func execTrace(f *transport.FakeTransport) []string {
	var actions []string
	for _, call := range f.Calls() {
		if call.Method != "Exec" {
			continue
		}
		req := call.Request
		switch req.Script {
		case probeScript:
			continue
		case guardedServiceScript:
			actions = append(actions, req.Args[1])
		case checkWorkerScript:
			actions = append(actions, "busy probe")
		case stopAndConfirmStoppedScript:
			actions = append(actions, "stop and confirm")
		case runnerConfigScript:
			if req.Args[0] == "remove" {
				actions = append(actions, "unregister")
			} else {
				actions = append(actions, "register")
			}
		case checksumScript + checkCacheScript:
			actions = append(actions, "check cache")
		case prepareRunnerDirScript:
			actions = append(actions, "prepare runner directory")
		case extractRunnerScript:
			actions = append(actions, "extract")
		case writeRunnerFileScript:
			actions = append(actions, "write "+path.Base(req.Args[0]))
		case syncRunnerFilesScript:
			actions = append(actions, "sync runner files")
		case preparePendingScript:
			actions = append(actions, "prepare pending")
		case convergeUnitRootScript:
			actions = append(actions, "converge "+req.Args[0])
		case finishUnitConvergeScript:
			actions = append(actions, "finish "+req.Args[0])
		case ensureUnitStateScript:
			actions = append(actions, "ensure "+req.Args[0])
		case teardownUnitScript:
			actions = append(actions, "teardown "+req.Args[0])
		default:
			if len(req.Command) != 0 {
				actions = append(actions, strings.Join(req.Command, " "))
			} else {
				actions = append(actions, req.Script)
			}
		}
	}
	return actions
}

func expectTrace(t *testing.T, f *transport.FakeTransport, expected ...string) {
	t.Helper()
	if trace := execTrace(f); !slices.Equal(trace, expected) {
		t.Fatalf("execution order\ngot  %q\nwant %q", trace, expected)
	}
}

func TestInspectStates(t *testing.T) {
	spec := testSpec()
	cases := []struct {
		name string
		edit func(map[string]string)
		want ConfigState
		diff string
	}{
		{"matched BOM", func(map[string]string) {}, StateMatched, ""},
		{"missing meta", func(f map[string]string) {
			f["i.0.state"] = strings.ReplaceAll(f["i.0.state"], MetaFilename+"=yes\n", "")
		}, StateDrifted, MetaFilename + " is missing"},
		{"label drift", func(f map[string]string) { f["i.0.meta"] = `{"labels":["other"]}` }, StateDrifted, `labels: actual ["other"], want ["build"]`},
		{"work drift", func(f map[string]string) { f["i.0.runner"] = strings.ReplaceAll(f["i.0.runner"], "_work", "jobs") }, StateDrifted, `work_folder: actual "jobs", want "_work"`},
		{"group drift", func(f map[string]string) { f["i.0.runner"] = strings.ReplaceAll(f["i.0.runner"], "Default", "Other") }, StateDrifted, `runner_group: actual "Other", want "Default"`},
		{"conflict", func(f map[string]string) {
			f["i.0.runner"] = `{"gitHubUrl":"https://github.com/example","agentName":"other"}`
		}, StateConflict, `agentName: actual "other", want "alpha"`},
		{"unconfigured", func(f map[string]string) { f["i.0.state"] = "directory=yes\nreadable=yes\n" }, StateUnconfigured, ""},
		{"broken", func(f map[string]string) { f["i.0.state"] = "directory=yes\nreadable=yes\n.credentials=yes\n" }, StateBroken, ".runner is missing"},
		{"invalid runner", func(f map[string]string) { f["i.0.runner"] = "invalid JSON" }, StateBroken, ".runner is invalid"},
		{"unreadable", func(f map[string]string) { f["i.0.state"] = "directory=yes\n" }, StateUnreadable, "runner directory is unreadable"},
		{"unreadable runner in readable directory", func(f map[string]string) {
			f["i.0.state"] += "runner_readable=no\n"
			delete(f, "i.0.runner")
		}, StateUnreadable, ".runner is unreadable"},
		{"unreadable meta in readable directory", func(f map[string]string) {
			f["i.0.state"] += "meta_readable=no\n"
			delete(f, "i.0.meta")
		}, StateUnreadable, MetaFilename + " is unreadable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := configuredFrames(t, spec, "busy=yes\npending=yes\nNeedDaemonReload=yes\n")
			tc.edit(f)
			m, fake, _, _ := fixtureSingle(t, spec, f)
			fake.Capabilities.CanSudo = tc.want != StateUnreadable
			got := m.InspectHosts(t.Context(), m.Config.Hosts, ProbeOptions{IncludeWorkSize: true})[0]
			if got.Err != nil || len(got.Instances) != 1 {
				t.Fatalf("probe: %+v", got)
			}
			p := got.Instances[0]
			if p.State != tc.want || (tc.diff != "" && !slices.Contains(p.Diffs, tc.diff)) {
				t.Fatalf("state = %s, diffs = %q", p.State, p.Diffs)
			}
			if tc.want == StateUnreadable && (p.RunnerError != nil || p.MetaError != nil) {
				t.Fatalf("unreadable files were parsed: runner=%v meta=%v", p.RunnerError, p.MetaError)
			}
			if !p.Busy || p.Unit.MainPID != 123 || !p.Unit.PendingRestart || p.Unit.NeedDaemonReload != "yes" ||
				p.Unit.Content != testUnit(t, spec) {
				t.Fatalf("unit probe: %+v", p)
			}
			calls := fake.Calls()
			if len(calls) != 2 || calls[0].Method != "PreflightExec" || calls[0].RequirePrivilege || calls[0].Request.AsRoot != fake.Capabilities.CanSudo || calls[0].Request.Args[1] != "true" {
				t.Fatalf("expected one status probe with optional sudo and work size: %+v", calls)
			}
		})
	}
}

func TestInspectUnitScanAndConcurrentHostOrder(t *testing.T) {
	a, b := testSpec(), testSpec()
	b.Host = "b"
	orphan := a
	orphan.InstanceID = "removed"
	aFrames := configuredFrames(t, a, "")
	aFrames["u."+orphan.UnitName()+".unit"] = "ActiveState=active\nUnitFileState=enabled\nbusy=yes\n"
	aFrames["u."+orphan.UnitName()+".content"] = testUnit(t, orphan)
	aFrames["u.actions.runner.test.service.unit"] = "ActiveState=active"
	aFrames["u.gh-runner-test.service.unit"] = "ActiveState=inactive"
	hosts := append(oneHost(a), oneHost(b)...)
	m, fakes, _, _ := fixture(t, hosts, map[string]map[string]string{"a": aFrames, "b": configuredFrames(t, b, "")})
	started := make(chan string, len(hosts))
	release := make(chan struct{})
	for name, f := range fakes {
		f.PreflightFunc = func(ctx context.Context, privileged bool) (transport.HostCapabilities, error) {
			started <- name
			select {
			case <-release:
				return f.Capabilities, nil
			case <-ctx.Done():
				return transport.HostCapabilities{}, ctx.Err()
			}
		}
	}
	done := make(chan []HostProbe, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go func() { done <- m.InspectHosts(ctx, hosts, ProbeOptions{}) }()
	for range hosts {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("host probes were not concurrent")
		}
	}
	close(release)
	probes := <-done
	if probes[0].Host.Name != "a" || probes[1].Host.Name != "b" || probes[0].Err != nil || probes[1].Err != nil {
		t.Fatalf("probes out of order or failed: %+v", probes)
	}
	orphans := probes[0].OrphanUnits
	if len(orphans) != 1 || orphans[0].Metadata.InstanceID != orphan.InstanceID || orphans[0].HeaderError != nil || !orphans[0].Busy {
		t.Fatalf("invalid orphan discovery: %+v", orphans)
	}
	unmanaged := probes[0].UnmanagedUnits
	if len(unmanaged) != 2 || unmanaged[0].UnitName != "actions.runner.test.service" || unmanaged[1].UnitName != "gh-runner-test.service" {
		t.Fatalf("unmanaged discovery: %+v", unmanaged)
	}
}

func TestWorkerDetectionAndImmediateServiceGuard(t *testing.T) {
	requirePOSIXShell(t)
	for _, mode := range []string{"cgroup v2", "cgroup v1", "descendants", "idle"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			bin := filepath.Join(root, "bin")
			writeTestFile(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\n"+`
if [ "$1" = show ]; then
	printf '%s\n' LoadState=loaded ActiveState=active MainPID=10 ControlGroup=/unit
else
	printf '%s\n' "$*"
fi
`, 0o755)
			writeTestFile(t, filepath.Join(bin, "ps"), "#!/bin/sh\nprintf '%s\\n' '10 1 runsvc.sh' '11 10 Runner.Listener' '12 11 Runner.Worker' '14 4 Runner.Worker'\n", 0o755)
			switch mode {
			case "cgroup v2":
				writeTestFile(t, filepath.Join(root, "cgroups/unit/cgroup.procs"), "12\n", 0o644)
			case "cgroup v1":
				writeTestFile(t, filepath.Join(root, "cgroups/unit/cgroup.procs"), "13\n", 0o644)
				writeTestFile(t, filepath.Join(root, "cgroups/systemd/unit/cgroup.procs"), "12\n", 0o644)
			case "idle":
				writeTestFile(t, filepath.Join(root, "cgroups/unit/cgroup.procs"), "13\n", 0o644)
			}
			writeTestFile(t, filepath.Join(root, "proc/12/comm"), "Runner.Worker\n", 0o644)
			writeTestFile(t, filepath.Join(root, "proc/13/comm"), "Runner.Worker2\n", 0o644)
			script := strings.NewReplacer("/sys/fs/cgroup", filepath.Join(root, "cgroups"), "/proc/", filepath.Join(root, "proc")+"/").
				Replace(guardedServiceScript)
			cmd := exec.CommandContext(t.Context(), "sh", "-c", script, "--", "runpiper-alpha.service", "stop")
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
			output, err := cmd.CombinedOutput()
			if mode == "idle" {
				if err != nil || string(output) != "stop -- runpiper-alpha.service\n" {
					t.Fatalf("idle stop: %v, %s", err, output)
				}
			} else if err == nil || !strings.Contains(string(output), "is busy with Runner.Worker") || strings.Contains(string(output), "stop --") {
				t.Fatalf("busy guard failed: %v, %s", err, output)
			}
		})
	}
}

func TestProbeLingeringWorkers(t *testing.T) {
	requirePOSIXShell(t)
	for _, tc := range []struct {
		name, active, group, pid string
		busy                     bool
	}{
		{"deactivating cgroup", "deactivating", "/unit", "0", true},
		{"deactivating PID", "deactivating", "", "10", true},
		{"inactive cgroup", "inactive", "/unit", "0", true},
		{"inactive without processes", "inactive", "", "0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			bin := filepath.Join(root, "bin")
			writeTestFile(t, filepath.Join(bin, "systemctl"), fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' LoadState=loaded ActiveState=%s ControlGroup=%s MainPID=%s\n", tc.active, tc.group, tc.pid), 0o755)
			writeTestFile(t, filepath.Join(bin, "ps"), "#!/bin/sh\nprintf '%s\\n' '10 1 runsvc.sh' '12 10 Runner.Worker'\n", 0o755)
			writeTestFile(t, filepath.Join(root, "cgroups/unit/cgroup.procs"), "12\n", 0o644)
			writeTestFile(t, filepath.Join(root, "proc/12/comm"), "Runner.Worker\n", 0o644)
			script := strings.NewReplacer("/sys/fs/cgroup", filepath.Join(root, "cgroups"), "/proc/", filepath.Join(root, "proc")+"/").
				Replace(probeScript)
			spec := testSpec()
			nonce := probeNonce()
			out := runScript(t, script, bin, nonce, "false", root, root, "|"+spec.UnitName()+"|", "false", "", "false", "false", spec.InstanceID, filepath.Join(root, "runner"), spec.WorkFolder, spec.User)
			frames, err := parseSections(out, nonce)
			if err != nil {
				t.Fatal(err)
			}
			p := parseInstance(spec, frames, "i.0")
			if p.Busy != tc.busy || p.Unit.ActiveState != tc.active {
				t.Fatalf("busy=%t, active=%s; want %t, %s", p.Busy, p.Unit.ActiveState, tc.busy, tc.active)
			}
		})
	}
}

func writeTestFile(t *testing.T, name, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func TestApplyDryRunFreshAndIdempotent(t *testing.T) {
	spec := testSpec()
	t.Run("dry run", func(t *testing.T) {
		m, fake, out, _ := fixtureSingle(t, spec, map[string]string{"i.0.state": "", "i.0.unit": ""})
		m.TokenOptions.IsTerminal = func() bool { t.Fatal("dry run prompted"); return false }
		_, err := m.Apply(t.Context(), ApplyOptions{DryRun: true, TokenStdin: true})
		if err != nil {
			t.Fatal(err)
		}
		expectTrace(t, fake)
		if !strings.Contains(out.String(), "https://github.com/organizations/Example/settings/actions/runners/new?arch=x64&os=linux") ||
			!strings.Contains(out.String(), "extract runner binaries") {
			t.Fatalf("incomplete plan: %s", out)
		}
		if call := fake.Calls()[0]; !call.Request.AsRoot || call.Request.Args[1] != "false" || !fake.Calls()[0].RequirePrivilege {
			t.Fatalf("apply inspected with wrong options: %+v", fake.Calls())
		}
	})
	t.Run("fresh install", func(t *testing.T) {
		spec := spec
		spec.Scope, spec.Target, spec.RunnerGroup = "repo", "Example/project", ""
		spec.Path = "/opt/toolchain/bin:/usr/bin"
		spec.Env, spec.UnsetEnv = map[string]string{"https_proxy": "http://proxy.example:3128", "FLAG": ""}, []string{"ALL_PROXY"}
		m, fake, _, _ := fixtureSingle(t, spec, map[string]string{"i.0.state": "", "i.0.unit": ""})
		m.TokenOptions.Stdin = strings.NewReader("register-secret\n")
		base := fake.ExecFunc
		fake.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
			switch req.Script {
			case checksumScript + checkCacheScript:
				return transport.ExecResult{Stdout: "hit\n"}, nil
			case runnerConfigScript:
				checkSecret(t, req, "register-secret")
				_, allowsRoot := req.Env["RUNNER_ALLOW_RUNASROOT"]
				if slices.Contains(req.Args, "--runnergroup") || req.AsUser != spec.User || req.Cwd != spec.RunnerDir || allowsRoot ||
					!maps.Equal(req.Env, spec.Env) || !slices.Equal(req.UnsetEnv, spec.UnsetEnv) {
					t.Fatalf("registration request: %+v", req)
				}
			case syncRunnerFilesScript:
				body, err := io.ReadAll(req.Stdin)
				dotPath, metadata, _ := strings.Cut(string(body), "\n")
				meta, parseErr := decodeRunnerJSON[DeployMeta]([]byte(metadata))
				if err != nil || parseErr != nil || meta.Scope != "repo" || dotPath != spec.Path ||
					req.AsRoot || req.AsUser != spec.User || req.Cwd != spec.RunnerDir ||
					!slices.Equal(req.Args, []string{"true", "true", "true", "true"}) {
					t.Fatalf("runner file request: %+v, read error=%v, metadata error=%v", req, err, parseErr)
				}
			case finishUnitConvergeScript:
				if !req.AsRoot || !slices.Equal(req.Args[6:], []string{spec.RunnerDir, "bot", "runsvc.sh", ".env", ".path"}) {
					t.Fatalf("unexpected files selected for chgrp: %v", req.Args)
				}
			}
			return base(ctx, req)
		}
		_, err := m.Apply(t.Context(), ApplyOptions{TokenStdin: true})
		if err != nil {
			t.Fatal(err)
		}
		expectTrace(t, fake, "check cache", "prepare runner directory", "extract", "register", "sync runner files", "finish "+spec.UnitName())
	})
	t.Run("idempotent and auto updates", func(t *testing.T) {
		m, fake, _, _ := fixtureSingle(t, spec, configuredFrames(t, spec, ""))
		_, err := m.Apply(t.Context(), ApplyOptions{})
		if err != nil {
			t.Fatal(err)
		}
		expectTrace(t, fake)
	})
	t.Run("drift or busy unit update", func(t *testing.T) {
		for _, update := range []bool{false, true} {
			frames := configuredFrames(t, spec, "busy=yes\n")
			if update {
				frames["i.0.content"] += "# changed\n"
			} else {
				frames["i.0.meta"] = `{"labels":["drift"]}`
			}
			m, fake, _, stderr := fixtureSingle(t, spec, frames)
			_, err := m.Apply(t.Context(), ApplyOptions{})
			if err != nil || !strings.Contains(stderr.String(), "warning:") {
				t.Fatalf("expected warning, got %v, %s", err, stderr)
			}
			expectTrace(t, fake)
		}
	})
}

func checkSecret(t *testing.T, req transport.ExecRequest, secret string) {
	t.Helper()
	data, err := io.ReadAll(req.Stdin)
	if err != nil || string(data) != secret+"\n" || !slices.Contains(req.Redact, secret) ||
		strings.Contains(req.Script, secret) || strings.Contains(strings.Join(req.Args, " "), secret) || req.AsRoot {
		t.Fatal("runner token was not confined to stdin/redaction")
	}
}

func TestApplyCrashRecovery(t *testing.T) {
	spec := testSpec()
	for _, extra := range []string{"NeedDaemonReload=yes\n", "pending=yes\n"} {
		t.Run(strings.TrimSpace(extra), func(t *testing.T) {
			for _, fail := range []bool{false, true} {
				m, fake, _, _ := fixtureSingle(t, spec, configuredFrames(t, spec, extra))
				base := fake.ExecFunc
				fake.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
					if req.Script == convergeUnitRootScript && fail {
						return transport.ExecResult{}, errors.New("restart failed")
					}
					return base(ctx, req)
				}
				_, err := m.Apply(t.Context(), ApplyOptions{})

				if (err != nil) != fail {
					t.Fatalf("restart result: %v", err)
				}
				expectTrace(t, fake, "converge "+spec.UnitName())
			}
		})
	}
}

func TestApplyReconfigureOrderAndFailure(t *testing.T) {
	spec := testSpec()
	for _, scenario := range []string{"dual token", "remove failure", "broken", "broken refused", "noninteractive refused"} {
		t.Run(scenario, func(t *testing.T) {
			f := configuredFrames(t, spec, "")
			f["i.0.runner"] = `{"gitHubUrl":"https://ghe.example.com/previous/org","agentName":"original","workFolder":"_work"}`
			if strings.HasPrefix(scenario, "broken") {
				f["i.0.state"] = strings.ReplaceAll(f["i.0.state"], ".runner=yes\n", "")
			}
			m, fake, out, _ := fixtureSingle(t, spec, f)
			tokens := []string{"removal-secret", "registration-secret"}
			if scenario == "broken" {
				tokens = tokens[1:]
			}
			var n int
			var order []string
			m.TokenOptions = token.Options{
				IsTerminal: func() bool { return true },
				ReadPassword: func() ([]byte, error) {
					secret := tokens[n]
					n++
					order = append(order, "prompt "+secret)
					return []byte(secret), nil
				},
			}
			base := fake.ExecFunc
			fake.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
				switch req.Script {
				case guardedServiceScript:
					order = append(order, req.Args[1])
				case finishUnitConvergeScript:
					if req.Args[5] != "false" {
						t.Fatal("reconfiguration should restart the existing unit")
					}
					order = append(order, "restart")
				case runnerConfigScript:
					if req.Args[0] == "remove" {
						checkSecret(t, req, "removal-secret")
						order = append(order, "unregister")
						if scenario == "remove failure" {
							return transport.ExecResult{}, errors.New("remove failed")
						}
					} else {
						checkSecret(t, req, "registration-secret")
						order = append(order, "register")
					}
				case checksumScript + checkCacheScript:
					return transport.ExecResult{Stdout: "hit\n"}, nil
				case extractRunnerScript:
					order = append(order, "extract")
				}
				if slices.Contains(req.Command, ".credentials") {
					order = append(order, "clear")
				}
				return base(ctx, req)
			}
			opts := ApplyOptions{Reconfigure: scenario != "broken refused", ReinstallBinary: true, TokenStdin: scenario == "noninteractive refused"}
			_, err := m.Apply(t.Context(), opts)
			var want []string
			switch scenario {
			case "dual token":
				want = []string{"prompt removal-secret", "stop", "unregister", "prompt registration-secret", "extract", "register", "restart"}
				if !strings.Contains(out.String(), "https://ghe.example.com/previous/org/settings/actions/runners") {
					t.Fatalf("missing old removal URL: %s", out)
				}
			case "broken":
				want = []string{"prompt registration-secret", "stop", "clear", "extract", "register", "restart"}
			case "remove failure":
				want = []string{"prompt removal-secret", "stop", "unregister"}
			}
			if (err == nil) != (scenario == "dual token" || scenario == "broken") || !slices.Equal(order, want) {
				t.Fatalf("reconfigure: got %q, %v; want %q", order, err, want)
			}
			if scenario == "noninteractive refused" || scenario == "broken refused" {
				expectTrace(t, fake)
			}
		})
	}
}

func TestApplyWaitIdleAndFinalCheck(t *testing.T) {
	spec := testSpec()
	m, fake, _, stderr := fixtureSingle(t, spec, configuredFrames(t, spec, "busy=yes\n"))
	var elapsed time.Duration
	start := time.Unix(0, 0)
	m.Clock = func() time.Time { return start.Add(elapsed) }
	m.Sleep = func(_ context.Context, d time.Duration) error { elapsed += d; return nil }
	base := fake.ExecFunc
	fake.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
		switch req.Script {
		case checkWorkerScript:
			if elapsed == 0 {
				return transport.ExecResult{Stdout: "busy\n"}, nil
			}
			return transport.ExecResult{Stdout: "idle\n"}, nil
		case guardedServiceScript:
			return transport.ExecResult{}, errors.New("worker picked up a new job")
		default:
			return base(ctx, req)
		}
	}
	_, err := m.Apply(t.Context(), ApplyOptions{ReinstallBinary: true, IdleOptions: IdleOptions{WaitIdle: true, WaitTimeout: time.Minute}})
	if err == nil || err.Error() != "1 target(s) failed" || !strings.Contains(stderr.String(), "new job") || elapsed != 5*time.Second {
		t.Fatalf("final worker check: elapsed %s, error %v, stderr %s", elapsed, err, stderr)
	}
	expectTrace(t, fake, "busy probe", "busy probe", "stop")

	fake.ExecFunc = func(_ context.Context, _ transport.ExecRequest) (transport.ExecResult, error) {
		return transport.ExecResult{Stdout: "busy\n"}, nil
	}
	elapsed = 0
	err = m.WaitIdle(t.Context(), fake, spec.UnitName(), 7*time.Second)
	if err == nil || !strings.Contains(err.Error(), "timed out") || elapsed != 7*time.Second {
		t.Fatalf("timeout: elapsed %s, error %v", elapsed, err)
	}
}

func TestApplyCreateUsers(t *testing.T) {
	spec := testSpec()
	spec.Path = "/usr/bin:/bin"
	for _, create := range []bool{false, true} {
		frames := configuredFrames(t, spec, "")
		frames["users"] = "bot=missing"
		m, fake, _, _ := fixtureSingle(t, spec, frames)
		base := fake.ExecFunc
		var created bool
		var finished int
		fake.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
			switch req.Script {
			case ensureUserScript:
				if !req.AsRoot || !slices.Equal(req.Args, []string{spec.User}) {
					t.Fatalf("unexpected user creation request: %+v", req)
				}
				created = true
				return transport.ExecResult{Stdout: "group=actual-group\n"}, nil
			case finishUnitConvergeScript:
				finished++
				if !slices.Equal(req.Args[6:], []string{spec.RunnerDir, "actual-group", "runsvc.sh", ".env", ".path"}) {
					t.Fatalf("runner files did not receive the resolved group: %q", req.Args)
				}
			}
			return base(ctx, req)
		}
		_, err := m.Apply(t.Context(), ApplyOptions{CreateUsers: create})
		if (err == nil) != create || created != create {
			t.Fatalf("create users=%t: created=%t, err=%v", create, created, err)
		}
		if create && finished != 1 {
			t.Fatalf("finish unit convergence ran %d times, want 1", finished)
		}
	}
}

func TestApplyCreateUsersSharedByReplicas(t *testing.T) {
	requirePOSIXShell(t)
	cfg, err := config.Parse([]byte(`
defaults: {base_dir: /srv/runners, user: shared, arch: auto, work_folder: _work}
platforms:
  public: {host: github.com, version: 2.338.2}
hosts:
  a:
    local: true
    runners:
      - {id: worker, platform: public, scope: org, target: Example, replicas: 2}
`))
	if err != nil {
		t.Fatal(err)
	}
	frames := map[string]string{"i.0.state": "", "i.0.unit": "", "i.1.state": "", "i.1.unit": "", "users": "shared=missing"}
	cfg.Hosts[0].Instances[0].Group = "custom"
	m, fakes, _, stderr := fixture(t, cfg.Hosts, map[string]map[string]string{"a": frames})
	m.TokenOptions.Stdin = strings.NewReader("registration-token\n")
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	account := filepath.Join(root, "account")
	writeTestFile(t, filepath.Join(bin, "id"), `#!/bin/sh
[ "$2" = -- ] && [ "$3" = shared ] && [ -f "$TEST_ACCOUNT" ] || exit 1
case "$1" in -u) printf '1000\n';; -gn) printf 'actual-primary\n';; *) exit 1;; esac
`, 0o755)
	writeTestFile(t, filepath.Join(bin, "useradd"), `#!/bin/sh
[ "$*" = '-m -s /bin/bash -- shared' ] || exit 2
[ ! -e "$TEST_ACCOUNT" ] || exit 9
printf '%s\n' created > "$TEST_ACCOUNT"
`, 0o755)
	fake := fakes["a"]
	base := fake.ExecFunc
	var createRequests int
	var registered []string
	fake.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
		switch req.Script {
		case ensureUserScript:
			createRequests++
			out, err := scriptOutput(t, "export TEST_ACCOUNT=$1\nshift\n"+req.Script, bin, append([]string{account}, req.Args...)...)
			return transport.ExecResult{Stdout: out}, err
		case checksumScript + checkCacheScript:
			return transport.ExecResult{Stdout: "hit\n"}, nil
		case finishUnitConvergeScript:
			group := "actual-primary"
			if req.Args[0] == cfg.Hosts[0].Instances[0].UnitName() {
				group = "custom"
			}
			content, err := io.ReadAll(req.Stdin)
			if err != nil || !strings.Contains(string(content), "\nGroup="+group+"\n") || req.Args[7] != group {
				t.Fatalf("unit or runner files used the wrong group: %v, read error %v", req.Args, err)
			}
		case runnerConfigScript:
			checkSecret(t, req, "registration-token")
			registered = append(registered, req.Cwd)
		}
		return base(ctx, req)
	}
	report, err := m.Apply(t.Context(), ApplyOptions{CreateUsers: true, TokenStdin: true, Diff: true})
	results := report.Summaries
	if err != nil || len(results) != 2 || createRequests != 1 ||
		!slices.Equal(registered, []string{"/srv/runners/worker-01", "/srv/runners/worker-02"}) {
		t.Fatalf("apply results=%+v, error=%v, create requests=%d, registrations=%q, stderr=%s", results, err, createRequests, registered, stderr)
	}
	if !strings.Contains(results[0].Diff, "+Group=custom\n") || !strings.Contains(results[1].Diff, "+Group=actual-primary\n") {
		t.Fatalf("unit diffs did not show the resolved groups: %q, %q", results[0].Diff, results[1].Diff)
	}
	for _, spec := range cfg.Hosts[0].Instances {
		if !slices.Contains(execTrace(fake), "finish "+spec.UnitName()) {
			t.Errorf("unit %s was not enabled and started", spec.UnitName())
		}
	}
}

func TestApplyReusesRegistrationTokenAcrossHosts(t *testing.T) {
	a, b := testSpec(), testSpec()
	b.Host, b.Target = "b", "example"
	frames := map[string]string{"i.0.state": "bin/Runner.Listener=yes\n", "i.0.unit": ""}
	m, fakes, _, _ := fixture(t, append(oneHost(a), oneHost(b)...), map[string]map[string]string{"a": frames, "b": frames})
	m.TokenOptions.Stdin = strings.NewReader("one-secret\n")
	var registrations []string
	for name, f := range fakes {
		base := f.ExecFunc
		f.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
			if req.Script == runnerConfigScript {
				checkSecret(t, req, "one-secret")
				registrations = append(registrations, name)
			}
			return base(ctx, req)
		}
	}
	_, err := m.Apply(t.Context(), ApplyOptions{TokenStdin: true})
	if err != nil || !slices.Equal(registrations, []string{"a", "b"}) {
		t.Fatalf("registration order and shared token: %q, %v", registrations, err)
	}
}

func TestLocalTarballCacheAndArchitecture(t *testing.T) {
	spec := testSpec()
	spec.Arch = "x64"
	file := filepath.Join(t.TempDir(), tarballName("x64", spec.Version))
	writeTestFile(t, file, "tarball bytes", 0o644)
	expected := fmt.Sprintf("%x", sha256.Sum256([]byte("tarball bytes")))
	spec.SHA256 = strings.ToUpper(expected)
	for _, hit := range []bool{true, false} {
		f := &transport.FakeTransport{}
		f.ExecFunc = func(_ context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
			if req.Args[1] != expected || !req.AsRoot {
				t.Fatalf("tarball cache check: %+v", req)
			}
			if hit {
				return transport.ExecResult{Stdout: "hit\n"}, nil
			}
			return transport.ExecResult{}, nil
		}
		dest, err := (&Manager{}).EnsureTarball(t.Context(), f, spec, file)
		if err != nil || dest != spec.CacheDir+"/"+filepath.Base(file) {
			t.Fatalf("ensure tarball: %s, %v", dest, err)
		}
		if hit {
			if len(f.Calls()) != 1 {
				t.Fatalf("cache hit made extra calls: %+v", f.Calls())
			}
		} else if calls := f.Calls(); len(calls) != 3 || calls[1].Method != "UploadFile" || !calls[1].AsRoot ||
			calls[1].Mode != 0o644 || calls[1].RemotePath != dest || calls[2].Request.Script != checksumScript+verifyUploadScript {
			t.Fatalf("expected atomic upload and sidecar: %+v", calls)
		}
	}
	f := &transport.FakeTransport{}
	bad := spec
	bad.Arch = "arm64"
	if _, err := (&Manager{}).EnsureTarball(t.Context(), f, bad, file); err == nil || len(f.Calls()) != 0 {
		t.Fatalf("architecture mismatch accepted: %v", err)
	}
	bad = spec
	bad.SHA256 = strings.Repeat("a", 64)
	if _, err := (&Manager{}).EnsureTarball(t.Context(), f, bad, file); err == nil || len(f.Calls()) != 0 {
		t.Fatalf("SHA256 mismatch accepted: %v", err)
	}

	b := spec
	b.Host, b.Arch = "b", "arm64"
	frames := map[string]string{"i.0.state": "", "i.0.unit": ""}
	m, fakes, _, _ := fixture(t, append(oneHost(spec), oneHost(b)...), map[string]map[string]string{"a": frames, "b": frames})
	if _, err := m.Apply(t.Context(), ApplyOptions{Tarball: file}); err == nil || !strings.Contains(err.Error(), "single target architecture") {
		t.Fatalf("mixed architecture apply: %v", err)
	}
	expectTrace(t, fakes["a"])
	expectTrace(t, fakes["b"])
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGitHubReleaseResolution(t *testing.T) {
	expected := strings.Repeat("a", 64)
	var requests int
	m := &Manager{HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.Method != http.MethodGet || r.URL.Host != "api.github.com" || r.Header.Get("Accept") != "application/vnd.github+json" {
			t.Errorf("unexpected GitHub API request: %s %s Accept=%q", r.Method, r.URL, r.Header.Get("Accept"))
		}
		var body string
		switch r.URL.Path {
		case "/repos/actions/runner/releases/latest":
			body = fmt.Sprintf(`{"tag_name":"v2.338.2","assets":[{"name":"actions-runner-linux-x64-2.338.2.tar.gz","browser_download_url":"https://github.test/tar","digest":"sha256:%s"}]}`, expected)
		case "/repos/actions/runner/releases/tags/v2.338.2":
			body = asJSON(t, map[string]any{
				"tag_name": "v2.338.2",
				"body":     "<!-- BEGIN SHA linux-arm64 -->\n`" + expected + "`\n<!-- END SHA linux-arm64 -->",
				"assets":   []map[string]string{{"name": tarballName("arm64", "2.338.2"), "browser_download_url": "https://github.test/arm64"}},
			})
		default:
			return nil, fmt.Errorf("unexpected GitHub API path %q", r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
	spec := testSpec()
	spec.Arch, spec.Version = "x64", "latest"
	got, err := m.resolveRelease(t.Context(), spec)
	if err != nil || got != (ReleaseAsset{"2.338.2", "https://github.test/tar", expected}) {
		t.Fatalf("latest release: %+v, %v", got, err)
	}
	spec.Arch, spec.Version = "arm64", "2.338.2"
	got, err = m.resolveRelease(t.Context(), spec)
	if err != nil || got.DownloadURL != "https://github.test/arm64" || got.SHA256 != expected {
		t.Fatalf("pinned release and body digest: %+v, %v", got, err)
	}
	f := &transport.FakeTransport{ExecFunc: func(_ context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
		if req.Script != checksumScript+checkCacheScript {
			t.Fatalf("pinned cache hit triggered an unexpected command: %s", req.Script)
		}
		return transport.ExecResult{Stdout: "hit\n"}, nil
	}}
	if _, err := m.EnsureTarball(t.Context(), f, spec, ""); err != nil || requests != 2 {
		t.Fatalf("pinned cache did not skip API: %d calls, %v", requests, err)
	}

	var warnings bytes.Buffer
	rateLimited := &Manager{
		Stderr: &warnings,
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Host {
			case "api.github.com":
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Status:     "403 Forbidden",
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader(`{"message":"API rate limit exceeded"}`)),
				}, nil
			case "github.com":
				if r.URL.Path != "/actions/runner/releases/latest" {
					return nil, fmt.Errorf("unexpected github.com path %q", r.URL.Path)
				}
				return &http.Response{
					StatusCode: http.StatusFound,
					Status:     "302 Found",
					Header:     http.Header{"Location": {"https://github.com/actions/runner/releases/tag/v2.339.1"}},
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			default:
				return nil, fmt.Errorf("unexpected host %q", r.URL.Host)
			}
		})},
	}
	latestSpec := testSpec()
	latestSpec.Arch, latestSpec.Version = "x64", "latest"
	got, err = rateLimited.resolveRelease(t.Context(), latestSpec)
	if err != nil || got != (ReleaseAsset{
		Version:     "2.339.1",
		DownloadURL: "https://github.com/actions/runner/releases/download/v2.339.1/actions-runner-linux-x64-2.339.1.tar.gz",
	}) || !strings.Contains(warnings.String(), "v2.339.1") {
		t.Fatalf("latest redirect fallback: %+v, err=%v, warnings=%q", got, err, warnings.String())
	}
}

func TestCustomDownloadAndPinnedFallback(t *testing.T) {
	var warnings bytes.Buffer
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("offline")
	})}
	m := &Manager{HTTPClient: client, Stderr: &warnings}
	spec := testSpec()
	spec.Arch = "x64"
	spec.DownloadURL = "https://example.test/{arch}/{version}"
	allowed := []string{"http_proxy", "https_proxy", "all_proxy", "no_proxy", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "CURL_CA_BUNDLE"}
	allowedValues := make(map[string]string, len(allowed))
	for _, key := range allowed {
		allowedValues[key] = "value for " + key
	}
	allowedValues["NO_PROXY"] = ""
	spec.Env = maps.Clone(allowedValues)
	spec.Env["NODE_EXTRA_CA_CERTS"], spec.Env["LD_PRELOAD"] = "/example/ca.pem", "blocked"
	spec.UnsetEnv = append(slices.Clone(allowed), "PATH", "RUNNER_DOWNLOAD_TOKEN", "NODE_EXTRA_CA_CERTS")
	t.Setenv("RUNNER_DOWNLOAD_TOKEN", "download-secret")
	var downloads []transport.ExecRequest
	f := &transport.FakeTransport{ExecFunc: func(_ context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
		if req.Script == checksumScript+downloadScript {
			downloads = append(downloads, req)
		} else if len(req.Env) != 0 || len(req.UnsetEnv) != 0 {
			t.Error("the cache check received the download environment")
		}
		return transport.ExecResult{}, nil
	}}
	if _, err := m.EnsureTarball(t.Context(), f, spec, ""); err != nil {
		t.Fatal(err)
	}
	request := downloads[0]
	auth, err := io.ReadAll(request.Stdin)
	if err != nil || !request.AsRoot || string(auth) != "header = \"Authorization: Bearer download-secret\"\n" ||
		!slices.Equal(request.Redact, []string{"download-secret"}) ||
		!slices.Equal(request.Args[1:], []string{"", "https://example.test/x64/2.338.2", "auth"}) ||
		!maps.Equal(request.Env, allowedValues) || !slices.Equal(request.UnsetEnv, allowed) {
		t.Fatal("custom download request did not expand the URL or protect its token")
	}
	if !strings.Contains(warnings.String(), "no configured SHA256") {
		t.Fatalf("custom download warning missing: %s", &warnings)
	}
	spec.DownloadURL = ""
	warnings.Reset()
	if _, err := m.EnsureTarball(t.Context(), f, spec, ""); err != nil {
		t.Fatal(err)
	}
	if request = downloads[1]; request.Stdin != nil || !strings.Contains(request.Args[2], "/download/v2.338.2/") ||
		!strings.Contains(warnings.String(), "without an upstream SHA256") {
		t.Fatalf("fallback: %+v, warnings %s", request, &warnings)
	}
	spec.SHA256 = strings.Repeat("a", 64)
	warnings.Reset()
	if _, err := m.EnsureTarball(t.Context(), f, spec, ""); err != nil || warnings.Len() != 0 || downloads[2].Args[1] != spec.SHA256 {
		t.Fatalf("fallback with explicit checksum: %v, %s", err, &warnings)
	}
	spec.Version = "latest"
	if _, err := m.EnsureTarball(t.Context(), f, spec, ""); err == nil || len(downloads) != 3 {
		t.Fatalf("latest fell back without a pinned version: %v", err)
	}
}

func TestRemoveConfiguredAndOrphan(t *testing.T) {
	spec := testSpec()
	for _, scenario := range []string{"configured purge", "local only", "orphan", "orphan failure", "orphan purge", "orphan purge with empty host", "orphan purge with host cache overlap"} {
		t.Run(scenario, func(t *testing.T) {
			configured := !strings.HasPrefix(scenario, "orphan")
			purge := strings.Contains(scenario, "purge")
			host := oneHost(spec)[0]
			frames := configuredFrames(t, spec, "")
			orphanFrames := frames
			if !configured {
				host.Instances = nil
				frames = map[string]string{
					"u." + spec.UnitName() + ".unit":    "ActiveState=active\nUnitFileState=enabled",
					"u." + spec.UnitName() + ".content": testUnit(t, spec),
				}
				if scenario == "orphan purge" {
					other := spec
					other.InstanceID, other.RunnerDir = "other", spec.BaseDir+"/other"
					host.Instances = []config.RunnerSpec{other}
					frames["i.0.state"], frames["i.0.unit"] = "", ""
				}
				if scenario == "orphan purge with host cache overlap" {
					host.CacheDir = spec.RunnerDir + "/cache"
				}
			}
			m, fakes, out, stderr := fixture(t, []config.HostSpec{host}, map[string]map[string]string{spec.Host: frames})
			fake := fakes[spec.Host]
			m.TokenOptions.Stdin = strings.NewReader("remove-secret\n")
			var purgeChecks int
			var orphanRead, unregistered, cleared, restored bool
			base := fake.ExecFunc
			fake.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
				switch {
				case req.Script == orphanBatchProbeScript:
					orphanRead = true
					return probeReply(req.Args[0], map[string]string{
						"o.0.state": orphanFrames["i.0.state"], "o.0.runner": orphanFrames["i.0.runner"],
					}), nil
				case strings.HasPrefix(req.Script, purgeGuard):
					purgeChecks++
					if !req.AsRoot || !slices.Equal(req.Args, []string{spec.RunnerDir, spec.User}) {
						t.Fatalf("invalid purge: %+v", req)
					}
				case req.Script == runnerConfigScript:
					unregistered = true
					checkSecret(t, req, "remove-secret")
					if !slices.Equal(req.Args, []string{"remove", "--unattended"}) {
						t.Fatalf("invalid unregister request: %+v", req)
					}
					if scenario == "orphan failure" {
						return transport.ExecResult{}, errors.New("unregister failed")
					}
				case req.Script == restoreOrphanScript:
					restored = true
					data, err := io.ReadAll(req.Stdin)
					if err != nil || string(data) != testUnit(t, spec) || !req.AsRoot {
						t.Fatal("orphan recovery did not preserve the managed unit")
					}
				case slices.Contains(req.Command, ".credentials"):
					cleared = true
					if req.AsUser != spec.User || req.Cwd != spec.RunnerDir {
						t.Fatalf("invalid local cleanup: %+v", req)
					}
				}
				return base(ctx, req)
			}
			results, err := m.Remove(t.Context(), RemoveOptions{
				InstanceIDs: []string{spec.InstanceID}, PurgeDir: purge,
				LocalOnly: scenario == "local only", TokenStdin: true,
			})
			if scenario == "orphan purge with host cache overlap" {
				if err == nil || len(results) != 1 || results[0].Err == nil || !strings.Contains(results[0].Err.Error(), "overlaps cache_dir") ||
					!strings.Contains(stderr.String(), "overlaps cache_dir") ||
					purgeChecks != 0 || unregistered || cleared || restored {
					t.Fatalf("purge should stop before mutation when the host cache overlaps: results=%+v err=%v stderr=%s", results, err, stderr)
				}
				return
			}
			if (err != nil) != (scenario == "orphan failure") || restored != (scenario == "orphan failure") ||
				orphanRead == configured || cleared != (scenario == "local only") ||
				unregistered == cleared || (purgeChecks == 2) != purge {
				t.Fatalf("removed %s: purge checks=%d, orphan read=%t, unregistered=%t, cleared=%t, error=%v, out=%s, stderr=%s",
					scenario, purgeChecks, orphanRead, unregistered, cleared, err, out, stderr)
			}
			if err == nil && !strings.Contains(out.String(), spec.Host+"/"+spec.InstanceID+":") {
				t.Fatalf("expected summary output on success, got %q", out.String())
			}
			trace := execTrace(fake)
			teardown := slices.Index(trace, "teardown "+spec.UnitName())
			if teardown < 0 || teardown >= len(trace)-1 {
				t.Fatalf("wrong service removal order: %q", trace)
			}
		})
	}
}

func TestRemovePurgeRefusesUnsafeTargets(t *testing.T) {
	for _, scenario := range []string{"protected", "nested other instance", "cache overlap", "target symlink", "target ownership"} {
		t.Run(scenario, func(t *testing.T) {
			spec := testSpec()
			f := configuredFrames(t, spec, "")
			host := oneHost(spec)[0]
			switch scenario {
			case "protected":
				host.Instances[0].RunnerDir = "/home"
				f["i.0.unit"] = "ActiveState=inactive"
			case "nested other instance":
				other := spec
				other.InstanceID, other.RunnerDir = "other", spec.RunnerDir+"/other"
				host.Instances = append(host.Instances, other)
				f["i.1.state"], f["i.1.unit"] = "", ""
			case "cache overlap":
				host.Instances[0].CacheDir = spec.RunnerDir + "/.cache"
			}
			m, fakes, _, _ := fixture(t, []config.HostSpec{host}, map[string]map[string]string{spec.Host: f})
			fake := fakes[spec.Host]
			base := fake.ExecFunc
			fake.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
				if req.Script == purgeGuard {
					return transport.ExecResult{}, errors.New(scenario)
				}
				return base(ctx, req)
			}
			_, err := m.Remove(t.Context(), RemoveOptions{InstanceIDs: []string{spec.InstanceID}, PurgeDir: true, LocalOnly: true})
			if err == nil {
				t.Fatal("unsafe purge accepted")
			}
			want := []string{}
			if strings.HasPrefix(scenario, "target") {
				want = append(want, purgeGuard)
			}
			expectTrace(t, fake, want...)
		})
	}
}

func TestServiceAndLogs(t *testing.T) {
	a, b := testSpec(), testSpec()
	b.Host = "b"
	hosts := append(oneHost(a), oneHost(b)...)
	m, fakes, _, _ := fixture(t, hosts, map[string]map[string]string{"a": configuredFrames(t, a, "busy=yes\n"), "b": configuredFrames(t, b, "")})
	if _, err := m.Remove(t.Context(), RemoveOptions{InstanceIDs: []string{a.InstanceID}}); err == nil || !strings.Contains(err.Error(), "hosts a, b") {
		t.Fatalf("remove did not reject ambiguity: %v", err)
	}
	if err := m.Logs(t.Context(), LogsOptions{InstanceID: a.InstanceID}); err == nil || !strings.Contains(err.Error(), "hosts a, b") {
		t.Fatalf("logs did not reject ambiguity: %v", err)
	}
	fake := fakes["b"]
	fake.ExecStreamFunc = func(_ context.Context, req transport.ExecRequest, _, _ io.Writer) error {
		want := []string{"journalctl", "--no-pager", "-u", a.UnitName(), "-n", "21", "-f", "--since", "2 hours ago"}
		if !req.AsRoot || !slices.Equal(req.Command, want) {
			t.Fatalf("journal invocation: %+v", req)
		}
		return nil
	}
	if err := m.Logs(t.Context(), LogsOptions{Hosts: []string{"b"}, InstanceID: a.InstanceID, Lines: 21, Follow: true, Since: "2 hours ago"}); err != nil {
		t.Fatal(err)
	}
	result, err := m.Service(t.Context(), ServiceOptions{Action: ServiceRestart})
	if err == nil || len(result) != 2 || result[0].Err == nil || result[1].Err != nil {
		t.Fatalf("service batch should report busy host and continue: %+v, %v", result, err)
	}
	expectTrace(t, fakes["a"])
	expectTrace(t, fake, "restart")
	_, err = m.Service(t.Context(), ServiceOptions{Hosts: []string{"a"}, Action: ServiceStop, IdleOptions: IdleOptions{Force: true}})
	if err != nil {
		t.Fatal(err)
	}
	expectTrace(t, fakes["a"], "systemctl stop -- "+a.UnitName())
}

func TestCleanWorkStateAndOrdering(t *testing.T) {
	spec := testSpec()
	for _, scenario := range []string{"active", "inactive", "drift", "residual worker", "symlink", "dry run", "missing unit", "unmanaged unit", "malformed header", "wrong instance"} {
		t.Run(scenario, func(t *testing.T) {
			f := configuredFrames(t, spec, "")
			ownershipFailure := false
			switch scenario {
			case "inactive":
				f["i.0.unit"] = strings.ReplaceAll(f["i.0.unit"], "ActiveState=active", "ActiveState=inactive")
			case "drift":
				f["i.0.runner"] = strings.ReplaceAll(f["i.0.runner"], "_work", "jobs")
			case "missing unit":
				f["i.0.unit"] = strings.TrimPrefix(f["i.0.unit"], "exists=yes\n")
				ownershipFailure = true
			case "unmanaged unit":
				f["i.0.content"] = "[Unit]\nDescription=Manual runner\n"
				ownershipFailure = true
			case "malformed header":
				f["i.0.content"] = strings.Replace(f["i.0.content"], "# user=bot\n", "", 1)
				ownershipFailure = true
			case "wrong instance":
				f["i.0.content"] = strings.Replace(f["i.0.content"], "# instance_id=alpha\n", "# instance_id=other\n", 1)
				ownershipFailure = true
			}
			m, fake, _, _ := fixtureSingle(t, spec, f)
			base := fake.ExecFunc
			fake.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
				switch {
				case req.Script == stopAndConfirmStoppedScript && scenario == "residual worker":
					return transport.ExecResult{Stdout: "unit_stopped=yes\n"}, errors.New("still has Runner.Worker")
				case strings.HasPrefix(req.Script, cleanGuard):
					if req.AsRoot || req.AsUser != spec.User || !slices.Equal(req.Args, []string{spec.RunnerDir, workPath(spec)}) {
						t.Fatalf("work cleanup used wrong user or path: %+v", req)
					}
					if scenario == "symlink" {
						return transport.ExecResult{}, errors.New("symlinked cleanup directory")
					}
				}
				return base(ctx, req)
			}
			results, err := m.Clean(t.Context(), CleanOptions{Work: true, DryRun: scenario == "dry run"})
			fail := ownershipFailure || scenario == "drift" || scenario == "residual worker" || scenario == "symlink"
			if (err != nil) != fail {
				t.Fatalf("clean result: %v", err)
			}
			if ownershipFailure && (len(results) != 1 || results[0].Err == nil || !strings.Contains(results[0].Err.Error(), "is not a managed unit")) {
				t.Fatalf("expected unit ownership error, got %+v", results)
			}
			work := cleanGuard + `exec find -P "$2" -mindepth 1 -delete`
			switch scenario {
			case "active", "symlink":
				expectTrace(t, fake, "stop and confirm", work, "systemctl start -- "+spec.UnitName())
			case "inactive":
				expectTrace(t, fake, "stop and confirm", work)
			case "residual worker":
				expectTrace(t, fake, "stop and confirm", "systemctl start -- "+spec.UnitName())
			default:
				expectTrace(t, fake)
			}
		})
	}
}

func TestCleanWaitIdleContinuesToDiag(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		all         bool
	}{
		{"work and diag", "active", false},
		{"all", "active", true},
		{"deactivating", "deactivating", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := testSpec()
			frames := configuredFrames(t, spec, "busy=yes\n")
			frames["i.0.unit"] = strings.Replace(frames["i.0.unit"], "ActiveState=active", "ActiveState="+tc.state, 1)
			m, fake, _, stderr := fixtureSingle(t, spec, frames)
			base := fake.ExecFunc
			slept := false
			m.Sleep = func(context.Context, time.Duration) error { slept = true; return nil }
			fake.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
				if req.Script == checkWorkerScript {
					if !slept {
						return transport.ExecResult{Stdout: "busy\n"}, nil
					}
					return transport.ExecResult{Stdout: "idle\n"}, nil
				}
				return base(ctx, req)
			}
			_, err := m.Clean(t.Context(), CleanOptions{All: tc.all, Work: !tc.all, Diag: !tc.all, WaitIdle: true, WaitTimeout: time.Minute})
			if err != nil || stderr.Len() != 0 {
				t.Fatalf("clean error=%v, stderr=%s", err, stderr)
			}
			want := []string{"busy probe", "busy probe"}
			want = append(want, "stop and confirm", cleanGuard+`exec find -P "$2" -mindepth 1 -delete`)
			if tc.state == "active" {
				want = append(want, "systemctl start -- "+spec.UnitName())
			}
			want = append(want, cleanGuard+`exec find -P "$2" -type f -mtime "+$3" -delete`)
			if tc.all {
				want = append(want, cleanCacheBatchScript)
			}
			expectTrace(t, fake, want...)
		})
	}
}

func TestCleanDiagAndCacheSelections(t *testing.T) {
	spec := testSpec()
	for _, busy := range []bool{false, true} {
		f := configuredFrames(t, spec, "")
		if busy {
			f["i.0.unit"] += "busy=yes\n"
		}
		other := spec
		other.InstanceID, other.Version = "other", "latest"
		f["i.1.state"], f["i.1.unit"] = "", ""
		host := oneHost(spec)[0]
		host.Instances = append(host.Instances, other)
		m, fakes, _, stderr := fixture(t, []config.HostSpec{host}, map[string]map[string]string{spec.Host: f})
		fake := fakes[spec.Host]
		base := fake.ExecFunc
		var visited []string
		fake.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
			switch {
			case req.Script == cleanCacheBatchScript:
				if !req.AsRoot || req.Args[3] != spec.CacheDir || req.Args[4] != tarballName("x64", spec.Version) || req.Args[5] != "x64" {
					t.Fatalf("incorrect cache retention plan: %+v", req)
				}
				visited = append(visited, "cache")
			case strings.HasPrefix(req.Script, cleanGuard):
				if req.AsRoot || req.AsUser != spec.User || req.Args[1] != spec.RunnerDir+"/_diag" || req.Args[2] != "7" {
					t.Fatalf("diag cleanup used wrong user, path or age: %+v", req)
				}
				visited = append(visited, "diag")
			}
			return base(ctx, req)
		}
		_, err := m.Clean(t.Context(), CleanOptions{Only: []string{spec.InstanceID}, Diag: true, Cache: true, DiagDays: 7})
		want := []string{"diag", "cache"}
		if busy {
			want = []string{"cache"}
		}
		if err != nil || !slices.Equal(visited, want) || strings.Contains(stderr.String(), "skipping diagnostic cleanup") != busy {
			t.Fatalf("clean diag and cache: %q, %v, %s", visited, err, stderr)
		}
	}
}

func TestCleanHostAndInstanceCaches(t *testing.T) {
	spec := testSpec()
	host := oneHost(spec)[0]
	host.Instances[0].CacheDir = "/mnt/cache/instance"
	empty := config.HostSpec{Name: "empty", BaseDir: "/srv/runners", CacheDir: "/srv/runners/.cache"}
	m, fakes, _, _ := fixture(t, []config.HostSpec{host, empty}, map[string]map[string]string{
		host.Name: {"i.0.state": "", "i.0.unit": ""},
	})
	if _, err := m.Clean(t.Context(), CleanOptions{Cache: true, DryRun: true}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string][]string{
		host.Name:  {host.Instances[0].CacheDir, host.CacheDir},
		empty.Name: {empty.CacheDir},
	} {
		var caches []string
		calls := fakes[name].Calls()
		if len(calls) != 3 || calls[1].Request.Script != cleanCacheBatchScript {
			t.Fatalf("expected one cleanup call after the probe, got %d total calls", len(calls))
		}
		req := calls[1].Request
		for i := 3; i < len(req.Args); i += 3 {
			cache := req.Args[i]
			caches = append(caches, cache)
			var pinned string
			if cache == host.Instances[0].CacheDir {
				pinned = tarballName("x64", spec.Version)
			}
			if !req.AsRoot || req.Args[i+1] != pinned || req.Args[2] != "true" {
				t.Errorf("unexpected cache cleanup request: %+v", req.Args)
			}
		}
		if !slices.Equal(caches, want) {
			t.Errorf("%s cache paths = %v, want %v", name, caches, want)
		}
	}
}

func TestCleanRefusesRootCacheOnEmptyHost(t *testing.T) {
	host := config.HostSpec{Name: "empty", CacheDir: "/"}
	m, fakes, _, stderr := fixture(t, []config.HostSpec{host}, nil)
	if _, err := m.Clean(t.Context(), CleanOptions{Cache: true}); err == nil || !strings.Contains(stderr.String(), `refusing to clean cache_dir "/"`) {
		t.Fatalf("clean did not reject root cache: %v, stderr=%s", err, stderr)
	}
	expectTrace(t, fakes[host.Name])
}

func TestProbeShellRoundTrip(t *testing.T) {
	requirePOSIXShell(t)
	root := t.TempDir()
	spec := testSpec()
	dir := filepath.Join(root, "runner")
	units := filepath.Join(root, "units")
	pending := filepath.Join(root, "pending")
	bin := filepath.Join(root, "bin")
	raw := "\xef\xbb\xbf{\n  \"gitHubUrl\": \"https://github.com/example\",\n  \"agentName\": \"alpha\",\n  \"workFolder\": \"_work\"\n}\n"
	writeTestFile(t, filepath.Join(dir, ".runner"), raw, 0o644)
	writeTestFile(t, filepath.Join(dir, ".credentials"), "DO NOT READ THIS", 0o600)
	writeTestFile(t, filepath.Join(dir, "bin/Runner.Listener"), "", 0o755)
	writeTestFile(t, filepath.Join(dir, "bin/Runner.Listener.deps.json"), `"Runner.Listener/2.338.2": {},`, 0o644)
	writeTestFile(t, filepath.Join(dir, spec.WorkFolder, "file"), "", 0o644)
	writeTestFile(t, filepath.Join(units, spec.UnitName()), "unit content\n", 0o644)
	writeTestFile(t, filepath.Join(units, "actions.runner.test.service"), "", 0o644)
	writeTestFile(t, filepath.Join(pending, spec.InstanceID+".pending"), "", 0o644)
	writeTestFile(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\nprintf '%s\\n' LoadState=loaded ActiveState=inactive NeedDaemonReload=yes\n", 0o755)
	writeTestFile(t, filepath.Join(bin, "du"), "#!/bin/sh\nprintf ' \\t42M\\t%s\\n' \"$3\"\n", 0o755)
	for _, sizes := range []string{"true", "false"} {
		nonce := probeNonce()
		out := runScript(t, probeScript, bin, nonce, sizes, units, pending, "|"+spec.UnitName()+"|", "false", "", "false", "false", spec.InstanceID, dir, spec.WorkFolder, spec.User)
		frames, err := parseSections(out, nonce)
		if err != nil {
			t.Fatalf("parse shell frames: %v, %s", err, out)
		}
		p := parseInstance(spec, frames, "i.0")
		var wantSize string
		if sizes == "true" {
			wantSize = "42M"
		}
		if string(p.RunnerRaw) != raw || p.InstalledVersion != "2.338.2" || !p.CredentialsExist || !p.ListenerExists ||
			p.Unit.Content != "unit content\n" || !p.Unit.PendingRestart || p.Unit.NeedDaemonReload != "yes" ||
			p.WorkSize != wantSize || strings.Contains(out, "DO NOT READ THIS") ||
			!strings.Contains(frames["u.actions.runner.test.service.unit"], "ActiveState=inactive") {
			t.Fatalf("shell probe decoded unexpected information: %+v", p)
		}
	}
}

func TestProbeUnreadableFiles(t *testing.T) {
	requirePOSIXShell(t)
	if os.Geteuid() == 0 {
		t.Skip("requires an unprivileged test user")
	}
	spec := testSpec()
	for _, tc := range []struct{ file, frame, flag string }{
		{".runner", "runner", "runner_readable"},
		{MetaFilename, "meta", "meta_readable"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "runner")
			writeTestFile(t, filepath.Join(dir, tc.file), "unreadable file contents", 0)
			if err := os.Chmod(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			out := runScript(t, frameScript+`nonce=$1 sizes=false; runner_section i.0 "$2" ""; begin done; end done`, "", "test", dir)
			frames, err := parseSections(out, "test")
			if err != nil {
				t.Fatal(err)
			}
			state := properties(frames["i.0.state"])
			_, hasContent := frames["i.0."+tc.frame]
			p := parseInstance(spec, frames, "i.0")
			if !p.DirReadable || state[tc.file] != "yes" || state[tc.flag] != "no" || hasContent ||
				p.State != StateUnreadable || !slices.Equal(p.Diffs, []string{tc.file + " is unreadable"}) {
				t.Fatalf("unprivileged probe: %+v\n%s", p, out)
			}
		})
	}
}

func TestPrepareRunnerDirCreatesParentBeforeInstallingLeaf(t *testing.T) {
	requirePOSIXShell(t)
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	leaf := filepath.Join(root, "shared", "runners", "worker-01")
	writeTestFile(t, filepath.Join(bin, "realpath"), "#!/bin/sh\nprintf '%s\\n' \"$3\"\n", 0o755)
	writeTestFile(t, filepath.Join(bin, "install"), `#!/bin/sh
[ "$*" = "-d -m 0755 -o bot -g runners -- $TEST_LEAF" ] || exit 1
[ -d "${TEST_LEAF%/*}" ] || exit 2
mkdir -- "$TEST_LEAF"
printf 'installed leaf\n'
`, 0o755)
	script := "export TEST_LEAF=$1\n" + prepareRunnerDirScript
	if out := runScript(t, script, bin, leaf, "bot", "runners"); out != "installed leaf\n" {
		t.Fatalf("first prepare output: %q", out)
	}
	if out := runScript(t, script, bin, leaf, "bot", "runners"); out != "" {
		t.Fatalf("second prepare output: %q", out)
	}
}

func TestRestoreUnitContextRequiresSELinuxTools(t *testing.T) {
	requirePOSIXShell(t)
	for _, tc := range []struct {
		name, mode string
		restorecon bool
	}{
		{"missing getenforce", "", true},
		{"missing restorecon", "Enforcing", false},
		{"permissive", "Permissive", true},
		{"enforcing", "Enforcing", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			if tc.mode != "" {
				writeTestFile(t, filepath.Join(bin, "getenforce"), "#!/bin/sh\nprintf '%s\\n' "+tc.mode+"\n", 0o755)
			}
			if tc.restorecon {
				writeTestFile(t, filepath.Join(bin, "restorecon"), "#!/bin/sh\nprintf '%s\\n' \"$*\"\n", 0o755)
			}
			unit := testSpec().UnitPath()
			out := runScript(t, "export PATH=$1\nshift\n"+restoreUnitContextScript, "", bin, unit)
			var want string
			if tc.mode == "Enforcing" && tc.restorecon {
				want = "-- " + unit + "\n"
			}
			if out != want {
				t.Fatalf("restore context output = %q, want %q", out, want)
			}
		})
	}
}

func requirePOSIXShell(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("remote Linux shell script test requires POSIX sh")
	}
}

func runScript(t *testing.T, script, bin string, args ...string) string {
	t.Helper()
	out, err := scriptOutput(t, script, bin, args...)
	if err != nil {
		t.Fatalf("shell script failed: %v\n%s", err, out)
	}
	return out
}

func scriptOutput(t *testing.T, script, bin string, args ...string) (string, error) {
	t.Helper()
	requirePOSIXShell(t)
	cmd := exec.CommandContext(t.Context(), "sh", append([]string{"-c", script, "--"}, args...)...)
	if bin != "" {
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestLinuxCleanupScripts(t *testing.T) {
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		t.Skip("requires Linux GNU utilities and a non-root test user")
	}
	root := t.TempDir()
	work := filepath.Join(root, "_work")
	outside := t.TempDir()
	file := filepath.Join(outside, "retain")
	writeTestFile(t, file, "external", 0o644)
	writeTestFile(t, filepath.Join(work, "nested", "discard"), "", 0o644)
	if err := os.Symlink(outside, filepath.Join(work, "symlink")); err != nil {
		t.Fatal(err)
	}
	script := cleanGuard + `exec find -P "$2" -mindepth 1 -delete`
	runScript(t, script, "", root, work)
	if files, err := os.ReadDir(work); err != nil || len(files) != 0 {
		t.Fatalf("work directory not preserved empty: %v, %v", files, err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if out, err := scriptOutput(t, script, "", root, link); err == nil || !strings.Contains(out, "symlinked cleanup") {
		t.Fatalf("symlinked work accepted: %v, %s", err, out)
	}
	if out, err := scriptOutput(t, purgeGuard, "", link, "unused"); err == nil || !strings.Contains(out, "no symlink components") {
		t.Fatalf("symlinked purge accepted: %v, %s", err, out)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("cleanup followed an external symlink: %v", err)
	}

	cache := filepath.Join(root, "cache")
	old := tarballName("x64", "2.8.0")
	pinned := tarballName("x64", "2.9.0")
	newest := tarballName("x64", "2.10.0")
	unusedArch := tarballName("arm64", "2.10.0")
	for _, base := range []string{old, old + ".sha256", pinned, newest, unusedArch, "orphan.tar.gz.sha256", ".download.part.old", ".download.part.new", "other"} {
		writeTestFile(t, filepath.Join(cache, base), "", 0o644)
	}
	oldTime := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(filepath.Join(cache, ".download.part.old"), oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	args := []string{cache, tarballPattern.String(), pinned, "x64", "true"}
	wantRemoved := []string{old, old + ".sha256", unusedArch, "orphan.tar.gz.sha256", ".download.part.old"}
	out := runScript(t, cleanCacheScript, "", args...)
	for _, base := range wantRemoved {
		if _, err := os.Stat(filepath.Join(cache, base)); err != nil || !strings.Contains(out, "/"+base+"\n") {
			t.Fatalf("cache dry run did not preserve and list %s: %v\n%s", base, err, out)
		}
	}
	args[4] = "false"
	runScript(t, cleanCacheScript, "", args...)
	for _, base := range wantRemoved {
		if _, err := os.Stat(filepath.Join(cache, base)); !os.IsNotExist(err) {
			t.Fatalf("cache still contains %s: %v", base, err)
		}
	}
	for _, base := range []string{pinned, newest, ".download.part.new", "other"} {
		if _, err := os.Stat(filepath.Join(cache, base)); err != nil {
			t.Fatalf("cache did not keep %s: %v", base, err)
		}
	}
}

func TestLinuxTarballScripts(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux GNU utilities")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	dest := filepath.Join(root, "cache", tarballName("x64", "2.338.2"))
	payload := "package data"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	writeTestFile(t, filepath.Join(bin, "curl"), "#!/bin/sh\n"+`
set -eu
while [ "$#" -gt 0 ]; do
	case "$1" in
		-o) printf 'package data' > "$2"; shift ;;
	esac
	shift
done
`, 0o755)
	runScript(t, checksumScript+downloadScript, bin, dest, digest, "https://example.test")
	for file, want := range map[string]string{dest: payload, dest + ".sha256": digest + "\n"} {
		data, err := os.ReadFile(file)
		info, statErr := os.Stat(file)
		if err != nil || statErr != nil || string(data) != want || info.Mode().Perm() != 0o644 {
			t.Fatalf("artifact %s: data %q, errors %v, %v", file, data, err, statErr)
		}
	}
	dir := filepath.Dir(dest)
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("cache directory not mode 0755: %v", err)
	}
	if out := runScript(t, checksumScript+checkCacheScript, bin, dest, ""); out != "hit\n" {
		t.Fatalf("sidecar validation did not reuse valid cache: %s", out)
	}
	if out, err := scriptOutput(t, checksumScript+downloadScript, bin, dest, strings.Repeat("a", 64), "https://example.test"); err == nil ||
		!strings.Contains(out, "SHA256 mismatch") {
		t.Fatalf("download did not reject mismatch: %v, %s", err, out)
	}
	if out := runScript(t, checksumScript+checkCacheScript, bin, dest, digest); out != "hit\n" {
		t.Fatalf("failed download replaced prior valid cache: %s", out)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 2 {
		t.Fatalf("download left partial files: %v, %v", files, err)
	}

	src, installed := filepath.Join(root, "src"), filepath.Join(root, "installed")
	preserved := []string{".runner", ".credentials", ".credentials_rsaparams", MetaFilename, "_work/job", "custom/[jobs]/job"}
	for _, filename := range preserved {
		writeTestFile(t, filepath.Join(src, filename), "archive", 0o644)
		writeTestFile(t, filepath.Join(installed, filename), "original", 0o644)
	}
	writeTestFile(t, filepath.Join(src, "bin/Runner.Listener"), "new binary", 0o755)
	archive := filepath.Join(root, "runner.tar.gz")
	runScript(t, `exec tar -czf "$1" -C "$2" .`, bin, archive, src)
	runScript(t, "cd -- \"$1\" || exit 1\nshift\n"+extractRunnerScript, bin, installed, archive, "custom/[jobs]")
	for _, filename := range preserved {
		if data, err := os.ReadFile(filepath.Join(installed, filename)); err != nil || string(data) != "original" {
			t.Fatalf("extraction changed %s: %v, %q", filename, err, data)
		}
	}
	if data, err := os.ReadFile(filepath.Join(installed, "bin/Runner.Listener")); err != nil || string(data) != "new binary" {
		t.Fatalf("new binary was not extracted: %v, %q", err, data)
	}
}

func TestOrphanUnitRemovableIDAndApplyReporting(t *testing.T) {
	valid := OrphanUnit{
		UnitName: "runpiper-retired.service",
		Metadata: systemd.UnitMetadata{InstanceID: "retired", RunnerDir: "/srv/runners/retired", User: "bot"},
	}
	if id, err := valid.RemovableID(); err != nil || id != "retired" {
		t.Fatalf("valid orphan RemovableID() = (%q, %v), want (retired, nil)", id, err)
	}
	for name, unit := range map[string]OrphanUnit{
		"header error": {
			UnitName:    "runpiper-broken.service",
			HeaderError: errors.New("unit lacks a runpiper ownership header"),
		},
		"mismatched filename": {
			UnitName: "runpiper-other.service",
			Metadata: systemd.UnitMetadata{InstanceID: "retired", RunnerDir: "/srv/runners/retired", User: "bot"},
		},
		"root user": {
			UnitName: "runpiper-retired.service",
			Metadata: systemd.UnitMetadata{InstanceID: "retired", RunnerDir: "/srv/runners/retired", User: "root"},
		},
		"unsafe user": {
			UnitName: "runpiper-retired.service",
			Metadata: systemd.UnitMetadata{InstanceID: "retired", RunnerDir: "/srv/runners/retired", User: "bot\x1b[31m"},
		},
		"protected runner dir": {
			UnitName: "runpiper-retired.service",
			Metadata: systemd.UnitMetadata{InstanceID: "retired", RunnerDir: "/etc", User: "bot"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if id, err := unit.RemovableID(); err == nil || id != "" {
				t.Fatalf("RemovableID() = (%q, %v), want error", id, err)
			}
		})
	}

	spec := testSpec()
	frames := configuredFrames(t, spec, "active")
	frames["u.runpiper-retired.service.unit"] = "ActiveState=active\nUnitFileState=enabled\nbusy=yes"
	frames["u.runpiper-retired.service.content"] = "# Managed by runpiper\n# instance_id=retired\n# runner_dir=/srv/runners/retired\n# user=bot\n[Unit]\n"
	emptyHost := config.HostSpec{Name: "empty", Local: true}
	emptyFrames := map[string]string{
		"u.runpiper-last.service.unit":    "ActiveState=inactive\nUnitFileState=disabled",
		"u.runpiper-last.service.content": "# Managed by runpiper\n# instance_id=last\n# runner_dir=/srv/runners/last\n# user=bot\n[Unit]\n",
	}
	m, _, _, _ := fixture(t, append(oneHost(spec), emptyHost), map[string]map[string]string{
		spec.Host: frames,
		"empty":   emptyFrames,
	})

	report, err := m.Apply(t.Context(), ApplyOptions{DryRun: true})
	if err != nil {
		t.Fatalf("Apply(DryRun) error = %v", err)
	}
	if len(report.Orphans) != 2 || report.Orphans[0].Host != spec.Host || len(report.Orphans[0].Units) != 1 ||
		!report.Orphans[0].Units[0].Busy || report.Orphans[1].Host != "empty" || len(report.Orphans[1].Units) != 1 {
		t.Fatalf("unexpected Apply orphans: %+v", report.Orphans)
	}

	filtered, err := m.Apply(t.Context(), ApplyOptions{DryRun: true, Only: []string{spec.InstanceID}})
	if err != nil {
		t.Fatalf("Apply(Only) error = %v", err)
	}
	if len(filtered.Orphans) != 0 {
		t.Fatalf("Apply with --only should omit orphans, got %+v", filtered.Orphans)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	canceled, err := m.Apply(ctx, ApplyOptions{DryRun: true})
	if err != nil || len(canceled.Orphans) != 0 {
		t.Fatalf("canceled Apply should omit orphans, got err=%v orphans=%+v", err, canceled.Orphans)
	}
}

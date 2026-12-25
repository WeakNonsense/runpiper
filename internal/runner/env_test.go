package runner

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/WeakNonsense/runpiper/internal/config"
	"github.com/WeakNonsense/runpiper/internal/transport"
)

func TestApplyRunnerFileDrift(t *testing.T) {
	for _, filename := range []string{"env", "path"} {
		for _, drift := range []string{"matched", "missing", "non-regular", "unreadable", "content", "mode", "owner", "unmanaged"} {
			if filename == "env" && drift == "unmanaged" {
				continue
			}
			t.Run(filename+"/"+drift, func(t *testing.T) {
				spec := testSpec()
				spec.Path = "/opt/tools/bin:/usr/bin"
				frames := configuredFrames(t, spec, "")
				prefix := "dot" + filename
				moveProperty := func(field, old, value string) {
					frames["i.0.state"] = strings.ReplaceAll(frames["i.0.state"], prefix+"_"+field+"="+old+"\n", value)
				}
				switch drift {
				case "missing":
					delete(frames, "i.0."+prefix)
				case "non-regular":
					moveProperty("regular", "yes", "")
				case "unreadable":
					moveProperty("readable", "yes", "")
					delete(frames, "i.0."+prefix)
				case "content":
					frames["i.0."+prefix] = "stale content"
				case "mode":
					moveProperty("mode", "644", prefix+"_mode=600\n")
				case "owner":
					moveProperty("owner", "bot:bot", prefix+"_owner=bot:wrong\n")
				case "unmanaged":
					spec.Path = ""
					frames["i.0."+prefix] = "hand-managed path"
				}
				p := parseInstance(spec, frames, "i.0")
				plan := applyPlan{spec: spec, probe: p, group: "bot", unit: testUnit(t, spec)}
				plan.planRunnerFiles()
				want := drift != "matched" && drift != "unmanaged"
				if p.State != StateMatched || plan.syncDotEnv != (filename == "env" && want) ||
					plan.syncDotPath != (filename == "path" && want) || plan.needsRuntimeRestart() != want {
					t.Fatalf("state=%s, sync .env=%t, sync .path=%t, restart=%t", p.State, plan.syncDotEnv, plan.syncDotPath, plan.needsRuntimeRestart())
				}
			})
		}
	}
}

func TestApplyRuntimeFileConvergence(t *testing.T) {
	spec := testSpec()
	spec.Path = "/opt/tool chain/bin:/usr/bin"
	for _, tc := range []struct {
		name, unitState       string
		options               ApplyOptions
		busyReplies           []string
		skip, fail, writeUnit bool
	}{
		{name: "dry run", options: ApplyOptions{DryRun: true}},
		{name: "idle"},
		{name: "busy at planning", unitState: "busy=yes\n", skip: true},
		{name: "became busy", skip: true},
		{name: "mid-apply wait", options: ApplyOptions{IdleOptions: IdleOptions{WaitIdle: true}}, busyReplies: []string{"idle"}},
		{name: "wait", unitState: "busy=yes\n", options: ApplyOptions{IdleOptions: IdleOptions{WaitIdle: true}}, busyReplies: []string{"busy", "idle"}},
		{name: "force", unitState: "busy=yes\n", options: ApplyOptions{IdleOptions: IdleOptions{Force: true}}, writeUnit: true},
		{name: "interrupted", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames := configuredFrames(t, spec, tc.unitState)
			frames["i.0.dotenv"] = "LANG=old\n"
			frames["i.0.dotpath"] = "/usr/bin\n"
			if tc.writeUnit {
				frames["i.0.content"] += "# old unit\n"
			}
			m, fake, out, stderr := fixtureSingle(t, spec, frames)
			m.Sleep = func(context.Context, time.Duration) error { return nil }
			m.TokenOptions.IsTerminal = func() bool { t.Error("runtime file update requested a token"); return false }
			base := fake.ExecFunc
			replies := slices.Clone(tc.busyReplies)
			var allowSkip []string
			force := strconv.FormatBool(tc.options.Force)
			fake.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
				if req.Script == checkWorkerScript {
					if len(replies) == 0 {
						t.Fatal("unexpected busy probe")
					}
					reply := replies[0]
					replies = replies[1:]
					return transport.ExecResult{Stdout: reply + "\n"}, nil
				}
				if req.Script == preparePendingScript {
					if req.Args[3] != force {
						t.Fatalf("unexpected prepare force flag: got %q, want %q", req.Args[3], force)
					}
					allowSkip = append(allowSkip, req.Args[4])
					if len(allowSkip) == 1 && (tc.name == "became busy" || tc.name == "mid-apply wait") {
						return transport.ExecResult{Stdout: "busy\n"}, nil
					}
				}
				if req.Script == finishUnitConvergeScript {
					if req.Args[3] != strconv.FormatBool(tc.writeUnit) {
						t.Fatalf("unexpected unit write flag: %v", req.Args)
					}
					if req.Args[4] != force {
						t.Fatalf("unexpected finish force flag: got %q, want %q", req.Args[4], force)
					}
					if tc.fail {
						return transport.ExecResult{}, errors.New("connection lost before restart")
					}
				}
				return base(ctx, req)
			}
			_, err := m.Apply(t.Context(), tc.options)
			if (err != nil) != tc.fail || len(replies) != 0 {
				t.Fatalf("error=%v, remaining busy responses=%v, stderr=%s", err, replies, stderr)
			}
			var want []string
			switch tc.name {
			case "mid-apply wait":
				want = append(want, "prepare pending", "busy probe")
				if !slices.Equal(allowSkip, []string{"true", "false"}) {
					t.Fatalf("wrong busy recheck flags: %v", allowSkip)
				}
			case "wait":
				want = append(want, "busy probe", "busy probe")
				if !slices.Equal(allowSkip, []string{"false"}) {
					t.Fatalf("initial busy probe should disable skip after waiting: %v", allowSkip)
				}
			case "became busy":
				want = append(want, "prepare pending")
			}
			switch {
			case tc.options.DryRun:
				if !strings.Contains(out.String(), "check idle, mark pending, sync .env, sync .path, restore unit context, reload systemd, enable and restart, clear pending") {
					t.Fatalf("plan is out of order: %s", out)
				}
			case tc.skip:
				if !strings.Contains(stderr.String(), "warning: runner is busy; skipping unit update") || out.Len() != 0 {
					t.Fatalf("skip output: %s, stderr: %s", out, stderr)
				}
			default:
				want = append(want, "prepare pending", "sync runner files", "finish "+spec.UnitName())
			}
			expectTrace(t, fake, want...)
		})
	}
}

func TestRunnerConfigTokenVariable(t *testing.T) {
	requirePOSIXShell(t)
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "config.sh"), `#!/bin/sh
[ "${_rp_tok+present}" != present ] || exit 1
printf '%s\n' "$@"
`, 0o755)
	t.Setenv("_rp_tok", "configured-value")
	cmd := exec.CommandContext(t.Context(), "sh", "-c", runnerConfigScript, "--", "remove", "--unattended")
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader("one-time \\ token\n")
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "remove\n--unattended\n--token\none-time \\ token\n" {
		t.Fatalf("config.sh got unexpected input: %q, %v", out, err)
	}
}

func TestOrphanRemoveUsesRecordedPlatformEnvironment(t *testing.T) {
	spec := testSpec()
	cfg, err := config.Parse([]byte(`
defaults: {env: {https_proxy: "http://proxy.example:3128", HTTPS_PROXY: inherited, DROP: default}}
platforms:
  ghes: {host: github.example, version: latest, env: {https_proxy: null, HTTPS_PROXY: null, TLS: local}}
hosts:
  a:
    local: true
    env: {DROP: null, HTTPS_PROXY: "http://host-override.example:3128"}
`))
	if err != nil {
		t.Fatal(err)
	}
	frames := map[string]string{
		"u." + spec.UnitName() + ".unit":    "ActiveState=active\nUnitFileState=enabled",
		"u." + spec.UnitName() + ".content": testUnit(t, spec),
	}
	m, fakes, _, _ := fixture(t, cfg.Hosts, map[string]map[string]string{spec.Host: frames})
	m.Config = cfg
	m.TokenOptions.Stdin = strings.NewReader("remove-secret\n")
	fake := fakes[spec.Host]
	base := fake.ExecFunc
	var unregistered bool
	fake.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
		switch req.Script {
		case orphanBatchProbeScript:
			return probeReply(req.Args[0], map[string]string{
				"o.0.state":  "directory=yes\nreadable=yes\n.runner=yes\n.credentials=yes",
				"o.0.runner": `{"gitHubUrl":"https://GITHUB.example/org","agentName":"alpha"}`,
			}), nil
		case runnerConfigScript:
			unregistered = true
			checkSecret(t, req, "remove-secret")
			want := map[string]string{"HTTPS_PROXY": "http://host-override.example:3128", "TLS": "local"}
			if !maps.Equal(req.Env, want) || !slices.Equal(req.UnsetEnv, []string{"DROP", "https_proxy"}) ||
				req.AsUser != spec.User || req.Cwd != spec.RunnerDir || !slices.Equal(req.Args, []string{"remove", "--unattended"}) {
				t.Fatalf("orphan unregister request: %+v", req)
			}
		}
		return base(ctx, req)
	}
	_, err = m.Remove(t.Context(), RemoveOptions{InstanceIDs: []string{spec.InstanceID}, TokenStdin: true})
	if err != nil || !unregistered {
		t.Fatalf("unregistered=%t, err=%v", unregistered, err)
	}
}

func TestLinuxRunnerFileProbeAndReplacement(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux GNU utilities")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env, dotPath := filepath.Join(dir, ".env"), filepath.Join(dir, ".path")
	target := filepath.Join(dir, "target")
	writeTestFile(t, filepath.Join(target, "keep"), "original\n", 0o644)
	if err := os.Symlink(target, env); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "missing"), dotPath); err != nil {
		t.Fatal(err)
	}
	probe := func() InstanceProbe {
		t.Helper()
		out := runScript(t, frameScript+`nonce=test sizes=false; runner_section i.0 "$1" ""; begin done; end done`, "", dir)
		frames, err := parseSections(out, "test")
		if err != nil {
			t.Fatal(err)
		}
		return parseInstance(testSpec(), frames, "i.0")
	}
	if p := probe(); p.DotEnvOK || p.DotPathOK || p.DotEnvMode != "" || p.DotPathMode != "" {
		t.Fatalf("probe followed a symlink: %+v", p)
	}
	for name, content := range map[string]string{env: "", dotPath: "/opt/tool chain/bin:/usr/bin\n"} {
		cmd := exec.CommandContext(t.Context(), "sh", "-c", writeRunnerFileScript, "--", name)
		cmd.Stdin = strings.NewReader(content)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("replace %s: %v, %s", name, err, out)
		}
		info, err := os.Lstat(name)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o644 {
			t.Fatalf("replacement metadata for %s: %v, %v", name, info, err)
		}
	}
	if p := probe(); !p.DotEnvOK || p.DotEnvContent != "" || p.DotEnvMode != "644" || p.DotEnvOwner == "" ||
		!p.DotPathOK || p.DotPathContent != "/opt/tool chain/bin:/usr/bin\n" || p.DotPathMode != "644" || p.DotPathOwner != p.DotEnvOwner {
		t.Fatalf("probe metadata or content mismatch: %+v", p)
	}
	if err := os.Chmod(env, 0); err != nil {
		t.Fatal(err)
	}
	if p := probe(); p.DotEnvMode != "0" || (os.Geteuid() != 0 && p.DotEnvOK) {
		t.Fatalf("unreadable file probe: %+v", p)
	}
	if out, err := scriptOutput(t, writeRunnerFileScript, "", target); err == nil || !strings.Contains(out, "runner file is a directory") {
		t.Fatalf("real directory was accepted: %v, %s", err, out)
	}
	if data, err := os.ReadFile(filepath.Join(target, "keep")); err != nil || string(data) != "original\n" {
		t.Fatalf("symlink target changed: %q, %v", data, err)
	}
	bin := filepath.Join(dir, "bin")
	writeTestFile(t, filepath.Join(bin, "chgrp"), "#!/bin/sh\nprintf '%s\\n' \"$@\"\n", 0o755)
	if out := runScript(t, chgrpRunnerFilesScript+"\nchgrp_runner_files \"$@\"\n", bin, dir, "bot", ".env"); out != "--no-dereference\n--\nbot\n"+env+"\n" {
		t.Fatalf("chgrp arguments: %q", out)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	for _, unsafe := range []string{alias, filepath.Join(alias, "target"), filepath.Join(dir, "missing")} {
		if out, err := scriptOutput(t, chgrpRunnerFilesScript+"\nchgrp_runner_files \"$@\"\n", bin, unsafe, "bot", ".env"); err == nil ||
			!strings.Contains(out, "runner directory must exist and have no symlink components") {
			t.Fatalf("unsafe runner directory %q accepted: %q, %v", unsafe, out, err)
		}
	}
}

func TestLinuxExtractPreservesRunnerEnvAndPath(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux GNU utilities")
	}
	root := t.TempDir()
	pkg, installed, archive := filepath.Join(root, "package"), filepath.Join(root, "installed"), filepath.Join(root, "runner.tar.gz")
	for _, name := range []string{".env", ".path"} {
		writeTestFile(t, filepath.Join(pkg, name), "archive\n", 0o644)
		writeTestFile(t, filepath.Join(installed, name), "existing\n", 0o644)
	}
	writeTestFile(t, filepath.Join(pkg, "bin/Runner.Listener"), "binary", 0o755)
	runScript(t, `exec tar -czf "$1" -C "$2" .`, "", archive, pkg)
	runScript(t, `cd "$1" && shift
`+extractRunnerScript, "", installed, archive, "_work")
	for name, want := range map[string]string{".env": "existing\n", ".path": "existing\n", "bin/Runner.Listener": "binary"} {
		data, err := os.ReadFile(filepath.Join(installed, name))
		if err != nil || string(data) != want {
			t.Fatalf("extracted %s: got %q, %v; want %q", name, data, err, want)
		}
	}
}

func TestProbeErrorOmitsPrivateFileContent(t *testing.T) {
	fake := &transport.FakeTransport{ExecFunc: func(context.Context, transport.ExecRequest) (transport.ExecResult, error) {
		return transport.ExecResult{}, &transport.ExecError{ExitCode: 1, Stdout: "SECRET=local-secret", Stderr: "failed to read unit"}
	}}
	_, err := execProbe(t.Context(), fake, transport.ExecRequest{Script: probeScript})
	if err == nil || strings.Contains(err.Error(), "local-secret") || !strings.Contains(err.Error(), "failed to read unit") {
		t.Fatalf("probe diagnostic: %v", err)
	}
	p := inspectHost(t.Context(), fake, oneHost(testSpec())[0], ProbeOptions{})
	if p.Err == nil || strings.Contains(p.Err.Error(), "local-secret") || !strings.Contains(p.Err.Error(), "failed to read unit") {
		t.Fatalf("preflight probe diagnostic: %v", p.Err)
	}
}

func TestApplyCancellationSkipsSubsequentTokenPrompt(t *testing.T) {
	if !strings.Contains(downloadScript, "--connect-timeout 30 --speed-limit 1024 --speed-time 60") {
		t.Fatalf("downloadScript missing stall/connect timeouts:\n%s", downloadScript)
	}

	cfg, err := config.Parse([]byte(`
defaults:
  base_dir: /srv/actions
  user: bot
  arch: auto
  work_folder: _work
platforms:
  github: {host: github.com, version: 2.338.2, download_url: "https://mirror.example/{version}/{arch}.tgz"}
  ghe: {host: ghe.example, version: 2.338.2, download_url: "https://mirror.example/{version}/{arch}.tgz"}
hosts:
  h1:
    ssh: h1
    runners:
      - {id: r1, platform: github, scope: org, target: OrgOne}
      - {id: r2, platform: ghe, scope: org, target: OrgTwo}
`))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var prompts int
	m, fakes, _, _ := fixture(t, cfg.Hosts, map[string]map[string]string{
		"h1": {"i.0.state": "", "i.0.unit": "", "i.1.state": "", "i.1.unit": ""},
	})
	base := fakes["h1"].ExecFunc
	fakes["h1"].ExecFunc = func(execCtx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
		switch req.Script {
		case probeScript, checksumScript + checkCacheScript:
			return base(execCtx, req)
		case checksumScript + downloadScript:
			cancel()
			return transport.ExecResult{ExitCode: -1}, context.Canceled
		default:
			t.Fatalf("unexpected remote command after cancel: %q", req.Script)
			return transport.ExecResult{}, nil
		}
	}

	m.TokenOptions.IsTerminal = func() bool { return true }
	m.TokenOptions.ReadPassword = func() ([]byte, error) {
		prompts++
		if prompts > 1 {
			t.Fatal("prompted for a second token after context cancellation")
		}
		return []byte("tok-one"), nil
	}
	report, applyErr := m.Apply(ctx, ApplyOptions{})
	results := report.Summaries
	if applyErr == nil || prompts != 1 || len(results) != 2 || len(report.Orphans) != 0 ||
		!errors.Is(results[0].Err, context.Canceled) || !errors.Is(results[1].Err, context.Canceled) {
		t.Fatalf("apply after cancel: prompts=%d, err=%v, report=%+v", prompts, applyErr, report)
	}
}

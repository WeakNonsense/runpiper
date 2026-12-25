package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/WeakNonsense/runpiper/internal/config"
	"github.com/WeakNonsense/runpiper/internal/transport"
)

func TestPhase1Roundtrips(t *testing.T) {
	for _, n := range []int{1, 3, 10} {
		for _, tc := range []struct {
			name string
			want int
		}{
			{"status", 1},
			{"apply dry-run", 1},
			{"apply unchanged", 1},
			{"apply unit-only", 1 + n},
			{"apply runner files and unit", 1 + 3*n},
			{"apply fresh install", 2 + 5*n},
			{"remove orphans dry-run purge", 1},
			{"remove orphans local-only purge", 1 + 3*n},
			{"clean work dry-run", 1},
			{"clean work", 1 + 3*n},
		} {
			t.Run(fmt.Sprintf("%s/N=%d", tc.name, n), func(t *testing.T) {
				host := oneHost(testSpec())[0]
				host.Instances = nil
				frames := make(map[string]string)
				orphan := strings.HasPrefix(tc.name, "remove")
				for i := range n {
					spec := testSpec()
					spec.InstanceID = fmt.Sprintf("worker-%02d", i)
					spec.RunnerName, spec.RunnerDir = spec.InstanceID, spec.BaseDir+"/"+spec.InstanceID
					spec.Path = "/opt/tool chain/bin:/usr/bin"
					spec.SHA256 = strings.Repeat("a", 64)
					if i%2 == 0 {
						spec.SHA256 = strings.ToUpper(spec.SHA256)
					}
					if orphan {
						tag := "o." + spec.UnitName()
						frames["u."+spec.UnitName()+".unit"] = "ActiveState=active\nUnitFileState=enabled"
						frames["u."+spec.UnitName()+".content"] = testUnit(t, spec)
						frames[tag+".state"] = "directory=yes\nreadable=yes"
						frames[tag+".meta_check"] = fmt.Sprintf("probed_dir=%s\nprobed_user=%s\ncomplete=yes", spec.RunnerDir, spec.User)
						frames[tag+".purge"] = "ok=yes"
						continue
					}
					host.Instances = append(host.Instances, spec)
					configured := configuredFrames(t, spec, "")
					switch tc.name {
					case "apply runner files and unit":
						configured["i.0.dotenv"] = "LANG=old\n"
						configured["i.0.dotpath"] = "/usr/bin\n"
						fallthrough
					case "apply unit-only":
						configured["i.0.content"] += "# old unit\n"
					case "apply fresh install":
						configured = map[string]string{"i.0.state": "", "i.0.unit": ""}
					}
					for key, value := range configured {
						frames[fmt.Sprintf("i.%d.%s", i, strings.TrimPrefix(key, "i.0."))] = value
					}
				}
				m, fakes, _, stderr := fixture(t, []config.HostSpec{host}, map[string]map[string]string{host.Name: frames})
				fake := fakes[host.Name]
				base := fake.ExecFunc
				fake.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
					if req.Script == checksumScript+checkCacheScript {
						return transport.ExecResult{Stdout: "hit\n"}, nil
					}
					return base(ctx, req)
				}
				m.TokenOptions.Stdin = strings.NewReader("register-secret\n")
				var err error
				switch {
				case tc.name == "status":
					probes := m.InspectHosts(t.Context(), []config.HostSpec{host}, ProbeOptions{IncludeWorkSize: true})
					err = probes[0].Err
					if len(probes[0].Instances) != n {
						t.Fatalf("probed %d instances, want %d", len(probes[0].Instances), n)
					}
				case strings.HasPrefix(tc.name, "apply"):
					_, err = m.Apply(t.Context(), ApplyOptions{DryRun: tc.name == "apply dry-run", TokenStdin: tc.name == "apply fresh install"})
				case orphan:
					_, err = m.Remove(t.Context(), RemoveOptions{Orphans: true, LocalOnly: true, PurgeDir: true, DryRun: strings.Contains(tc.name, "dry-run")})
				case strings.HasPrefix(tc.name, "clean"):
					_, err = m.Clean(t.Context(), CleanOptions{Work: true, DryRun: strings.Contains(tc.name, "dry-run")})
				}
				if err != nil {
					t.Fatalf("command failed: %v\n%s", err, stderr)
				}
				calls := fake.Calls()
				if len(calls) != tc.want+1 || calls[0].Method != "PreflightExec" || calls[len(calls)-1].Method != "Close" {
					t.Fatalf("got %d Transport calls before Close, want %d; follow-up calls: %q", len(calls)-1, tc.want, execTrace(fake))
				}
				for _, call := range calls[1 : len(calls)-1] {
					if call.Method != "Exec" || call.Request.AsRoot == (call.Request.AsUser != "") {
						t.Fatalf("wrong follow-up method or privilege: %s root=%t user=%q", call.Method, call.Request.AsRoot, call.Request.AsUser)
					}
				}
				t.Logf("N=%d Transport calls=%d", n, len(calls)-1)
			})
		}
	}
}

func TestApplyPathA(t *testing.T) {
	for _, scenario := range []string{"upgrade", "reinstall", "runsvc drift", "enable and start"} {
		t.Run(scenario, func(t *testing.T) {
			spec := testSpec()
			frames := configuredFrames(t, spec, "")
			opts := ApplyOptions{}
			switch scenario {
			case "upgrade":
				opts.Upgrade = true
				frames["i.0.state"] = strings.Replace(frames["i.0.state"], "version=2.338.2", "version=2.337.0", 1)
			case "reinstall":
				opts.ReinstallBinary = true
			case "runsvc drift":
				frames["i.0.state"] = strings.Replace(frames["i.0.state"], "runsvc=yes", "runsvc=no", 1)
			case "enable and start":
				frames["i.0.unit"] = strings.ReplaceAll(strings.ReplaceAll(frames["i.0.unit"], "active", "inactive"), "enabled", "disabled")
			}
			m, fake, _, stderr := fixtureSingle(t, spec, frames)
			base := fake.ExecFunc
			fake.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
				switch req.Script {
				case checksumScript + checkCacheScript:
					return transport.ExecResult{Stdout: "hit\n"}, nil
				case syncRunnerFilesScript:
					if req.AsUser != spec.User || req.AsRoot || !slices.Equal(req.Args, []string{"false", "true", "false", "false"}) {
						t.Fatalf("invalid runsvc sync request: %+v", req)
					}
				case ensureUnitStateScript:
					want := []string{spec.UnitName(), "false", "false", spec.RunnerDir, "bot", "runsvc.sh"}
					if scenario == "enable and start" {
						want = []string{spec.UnitName(), "true", "true", spec.RunnerDir, "bot"}
					} else if opts.Upgrade || opts.ReinstallBinary {
						want[2] = "true"
					}
					if !req.AsRoot || !slices.Equal(req.Args, want) {
						t.Fatalf("unit state request: got %v, want %v as root", req.Args, want)
					}
				}
				return base(ctx, req)
			}
			if _, err := m.Apply(t.Context(), opts); err != nil {
				t.Fatalf("apply: %v, %s", err, stderr)
			}
			var want []string
			if opts.Upgrade || opts.ReinstallBinary {
				want = append(want, "stop", "check cache", "prepare runner directory", "extract")
			}
			if scenario != "enable and start" {
				want = append(want, "sync runner files")
			}
			expectTrace(t, fake, append(want, "ensure "+spec.UnitName())...)
		})
	}
}

func TestApplyUnitOnlyBusyRetry(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		seenBusy, wait, secondFails bool
		want                        []string
	}{
		{"skip", false, false, false, []string{"true"}},
		{"mid-apply wait", false, true, false, []string{"true", "false"}},
		{"mid-apply becomes busy again", false, true, true, []string{"true", "false"}},
		{"wait before first write", true, true, false, []string{"false"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := testSpec()
			frames := configuredFrames(t, spec, "")
			frames["i.0.content"] += "# old\n"
			if tc.seenBusy {
				frames["i.0.unit"] += "busy=yes\n"
			}
			m, fake, out, stderr := fixtureSingle(t, spec, frames)
			base := fake.ExecFunc
			var calls []string
			fake.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
				switch req.Script {
				case checkWorkerScript:
					return transport.ExecResult{Stdout: "idle\n"}, nil
				case convergeUnitRootScript:
					allow := req.Args[6]
					calls = append(calls, allow)
					if data, err := io.ReadAll(req.Stdin); err != nil || string(data) != testUnit(t, spec) {
						t.Fatal("unit stdin was incomplete on first call or retry")
					}
					if allow == "true" {
						return transport.ExecResult{Stdout: "busy\n"}, nil
					}
					if tc.secondFails {
						return transport.ExecResult{}, errors.New("runner is busy again")
					}
				}
				return base(ctx, req)
			}
			_, err := m.Apply(t.Context(), ApplyOptions{Diff: true, IdleOptions: IdleOptions{WaitIdle: tc.wait}})
			if (err != nil) != tc.secondFails || !slices.Equal(calls, tc.want) {
				t.Fatalf("busy flags=%v, want %v; err=%v", calls, tc.want, err)
			}
			if !tc.wait && (out.Len() != 0 || !strings.Contains(stderr.String(), "skipping unit update")) {
				t.Fatalf("unexpected skip output: %s %s", out, stderr)
			}
		})
	}
}

func TestApplyRunnerFileDriftSkipsWhenRunnerBecomesBusy(t *testing.T) {
	spec := testSpec()
	frames := configuredFrames(t, spec, "")
	frames["i.0.state"] = strings.Replace(frames["i.0.state"], "runsvc=yes\n", "", 1)
	frames["i.0.dotenv"] = "LANG=old\n"
	m, fake, out, stderr := fixtureSingle(t, spec, frames)
	base := fake.ExecFunc
	fake.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
		if req.Script == preparePendingScript {
			return transport.ExecResult{Stdout: "busy\n"}, nil
		}
		return base(ctx, req)
	}
	report, err := m.Apply(t.Context(), ApplyOptions{})
	if err != nil || len(report.Summaries) != 1 {
		t.Fatalf("apply summaries=%+v, err=%v, stderr=%s", report.Summaries, err, stderr)
	}
	actions := report.Summaries[0].Actions
	if out.Len() != 0 || slices.Contains(actions, "sync runsvc.sh") || !strings.Contains(stderr.String(), "skipping unit update") {
		t.Fatalf("busy skip actions=%q, stdout=%q, stderr=%q", actions, out, stderr)
	}
	expectTrace(t, fake, "prepare pending")
}

func TestApplyRequiresAllUsersFromProbe(t *testing.T) {
	spec := testSpec()
	other := spec
	other.InstanceID, other.User = "beta", "alice"
	host := oneHost(spec)[0]
	host.Instances = []config.RunnerSpec{spec, other, spec}
	for _, tc := range []struct {
		name  string
		users map[string]string
		want  string
	}{
		{"missing section", nil, "omitted users section"},
		{"missing user", map[string]string{"users": "bot=exists:bot"}, "user \"alice\""},
		{"invalid value", map[string]string{"users": "alice=\nbot=exists:bot"}, "user \"alice\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, fakes, _, stderr := fixture(t, []config.HostSpec{host}, nil)
			fake := fakes[host.Name]
			fake.PreflightExecFunc = func(_ context.Context, req transport.PreflightExecRequest) (transport.HostCapabilities, transport.ExecResult, error) {
				if req.Args[5] != "true" || req.Args[6] != "alice,bot" || len(req.Args) != 9+4*len(host.Instances) {
					t.Fatalf("wrong batched users or tuples: %q", req.Args)
				}
				return fake.Capabilities, probeReply(req.Args[0], tc.users), nil
			}
			if _, err := m.Apply(t.Context(), ApplyOptions{CreateUsers: true}); err == nil ||
				!strings.Contains(stderr.String(), tc.want) || len(fake.Calls()) != 2 {
				t.Fatalf("incomplete users took write path: %v, %s", err, stderr)
			}
		})
	}
}

func TestProbeOrphanHeaderMismatchFallback(t *testing.T) {
	for _, field := range []string{"probed_dir", "probed_user", "complete", "duplicate header"} {
		for _, positional := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/positional=%t", field, positional), func(t *testing.T) {
				spec := testSpec()
				host := oneHost(spec)[0]
				host.Instances = nil
				tag := "o." + spec.UnitName()
				meta := map[string]string{"probed_dir": spec.RunnerDir, "probed_user": spec.User, "complete": "yes"}
				meta[field] = "tampered"
				content := testUnit(t, spec)
				if field == "duplicate header" {
					content = strings.Replace(content, "[Unit]", "# user=evil\n[Unit]", 1)
				}
				frames := map[string]string{
					"u." + spec.UnitName() + ".unit": "ActiveState=inactive", "u." + spec.UnitName() + ".content": content,
					tag + ".state": "directory=yes", tag + ".purge": "ok=yes",
					tag + ".meta_check": fmt.Sprintf("probed_dir=%s\nprobed_user=%s\ncomplete=%s", meta["probed_dir"], meta["probed_user"], meta["complete"]),
				}
				m, fakes, _, stderr := fixture(t, []config.HostSpec{host}, map[string]map[string]string{host.Name: frames})
				fake := fakes[host.Name]
				base := fake.ExecFunc
				fake.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
					if req.Script == orphanBatchProbeScript {
						if !slices.Equal(req.Args[1:], []string{spec.RunnerDir}) {
							t.Fatalf("fallback probed data from untrusted shell frames: %q", req.Args)
						}
						return probeReply(req.Args[0], map[string]string{"o.0.state": ""}), nil
					}
					return base(ctx, req)
				}
				opts := RemoveOptions{Orphans: !positional, DryRun: true, PurgeDir: true}
				if positional {
					opts.InstanceIDs = []string{spec.InstanceID}
				}
				_, err := m.Remove(t.Context(), opts)
				if field == "duplicate header" {
					if err == nil || len(fake.Calls()) != 2 {
						t.Fatalf("malformed orphan was probed or accepted: %v, %s", err, stderr)
					}
				} else {
					if err != nil {
						t.Fatalf("fallback failed: %v, %s", err, stderr)
					}
					expectTrace(t, fake, orphanBatchProbeScript, purgeGuard)
				}
			})
		}
	}
}

func TestRemoveOrphanRollbackRequiresRemovalLine(t *testing.T) {
	for _, tc := range []struct {
		stage, stdout string
		restore       bool
	}{
		{"before deletion", "banner: unit_removed=yes\n", false},
		{"daemon-reload", "unit_removed=yes\n", true},
		{"purge after teardown", "unit_removed=yes\n", true},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			spec := testSpec()
			stageErr := errors.New(tc.stage)
			plan := removePlan{spec: spec, probe: InstanceProbe{Unit: UnitState{Exists: true, Content: testUnit(t, spec)}}}
			restores := 0
			fake := &transport.FakeTransport{ExecFunc: func(_ context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
				switch req.Script {
				case teardownUnitScript:
					var err error
					if tc.stage != "purge after teardown" {
						err = stageErr
					}
					return transport.ExecResult{Stdout: tc.stdout}, err
				case restoreOrphanScript:
					restores++
					if data, err := io.ReadAll(req.Stdin); err != nil || string(data) != plan.probe.Unit.Content || !req.AsRoot {
						t.Fatalf("restore used the wrong content or privilege, err=%v", err)
					}
				default:
					if tc.stage == "purge after teardown" && strings.HasPrefix(req.Script, purgeGuard) {
						return transport.ExecResult{}, stageErr
					}
					t.Fatal("unexpected command during orphan removal")
				}
				return transport.ExecResult{}, nil
			}}
			err := (&Manager{}).executeRemoveOne(t.Context(), fake, &plan, nil, 0, RemoveOptions{PurgeDir: tc.stage == "purge after teardown"})
			if !errors.Is(err, stageErr) || (restores == 1) != tc.restore {
				t.Fatalf("err=%v restores=%d want restore=%t", err, restores, tc.restore)
			}
		})
	}
}

func TestCleanStoppedMarkerJoinsRestoreFailure(t *testing.T) {
	spec := testSpec()
	for _, stopped := range []bool{false, true} {
		t.Run(fmt.Sprintf("stopped=%t", stopped), func(t *testing.T) {
			checkErr, startErr := errors.New("residual worker"), errors.New("start failed")
			fake := &transport.FakeTransport{ExecFunc: func(_ context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
				if req.Script == stopAndConfirmStoppedScript {
					if stopped {
						return transport.ExecResult{Stdout: "unit_stopped=yes\n"}, checkErr
					}
					return transport.ExecResult{Stdout: "unit_stopped=yes-but-not-the-marker\n"}, checkErr
				}
				if slices.Equal(req.Command, []string{"systemctl", "start", "--", spec.UnitName()}) {
					return transport.ExecResult{}, startErr
				}
				t.Fatal("failed confirmation still cleaned the work directory")
				return transport.ExecResult{}, nil
			}}
			p := parseInstance(spec, configuredFrames(t, spec, ""), "i.0")
			err := (&Manager{}).cleanWork(t.Context(), fake, p, CleanOptions{Work: true})
			if !errors.Is(err, checkErr) || errors.Is(err, startErr) != stopped {
				t.Fatalf("clean error = %v with stopped=%t", err, stopped)
			}
		})
	}
}

func TestProbeShellUsersAndOrphanGuards(t *testing.T) {
	requirePOSIXShell(t)
	root := t.TempDir()
	bin, units := filepath.Join(root, "bin"), filepath.Join(root, "units")
	writeTestFile(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\nprintf '%s\\n' LoadState=loaded ActiveState=inactive\n", 0o755)
	writeTestFile(t, filepath.Join(bin, "id"), "#!/bin/sh\n[ \"$3\" = bot ] || exit 1\n[ \"$1\" = -u ] && printf '1000\\n'\n", 0o755)
	writeTestFile(t, filepath.Join(bin, "cat"), `#!/bin/sh
case "$2" in
	*/broken/.runner) exit 3 ;;
	*) exec /bin/cat "$@" ;;
esac
`, 0o755)
	names := []string{"broken", "good", "duplicate", "wrong", "root", "relative", "protected", "traversal", "space", "unicode-space", "control", "nul", "quote", "late"}
	for _, name := range names {
		dir, user, headerID, separator := filepath.Join(root, name), "bot", name, ""
		switch name {
		case "wrong":
			headerID = "wrong-id"
		case "root":
			user = "root"
		case "relative":
			dir = "relative"
		case "protected":
			dir = "/etc"
		case "traversal":
			dir = root + "/../runner"
		case "space":
			dir += " with space"
		case "unicode-space":
			dir += "\u00a0"
		case "control":
			dir += "\t"
		case "nul":
			user = "bo\x00t"
		case "quote":
			dir += "'"
		case "late":
			separator = "[Unit]\n"
		}
		content := fmt.Sprintf("# Managed by runpiper\n# instance_id=%s\n# runner_dir=%s\n%s# user=%s\n", headerID, dir, separator, user)
		switch name {
		case "duplicate":
			content += "# user=bot\n"
		case "good":
			content = strings.ReplaceAll(content, "\n", "\r\n")
		}
		writeTestFile(t, filepath.Join(units, "runpiper-"+name+".service"), content, 0o644)
	}
	writeTestFile(t, filepath.Join(root, "broken/.runner"), "read failed", 0o644)
	writeTestFile(t, filepath.Join(root, "good/.runner"), `{"workFolder":"_work"}`, 0o644)
	writeTestFile(t, filepath.Join(units, "actions.runner.test.service"), "", 0o644)
	nonce := probeNonce()
	out := runScript(t, probeScript, bin, nonce, "false", units, root, "||", "true", "bot,other", "true", "false")
	sections, err := parseSections(out, nonce)
	if err != nil {
		t.Fatal(err)
	}
	users := properties(sections["users"])
	if users["bot"] != "exists:" || users["other"] != "missing" || !strings.Contains(sections["u.actions.runner.test.service.unit"], "ActiveState=inactive") {
		t.Fatalf("user lookup failed or disabled unit globbing: %v", users)
	}
	host := HostProbe{Host: config.HostSpec{Name: "a"}}
	host.parseUnitScan(sections, true)
	for _, orphan := range host.OrphanUnits {
		if orphan.UnitName == "runpiper-good.service" {
			p := orphan.Probe
			if p == nil || p.Runner == nil || p.Runner.WorkFolder != "_work" || p.Unit.ActiveState != "inactive" ||
				!p.Unit.Exists || p.Unit.Content != orphan.content || p.Busy != orphan.Busy {
				t.Fatalf("valid orphan probe missing or incomplete: %+v", p)
			}
		} else if _, emitted := sections["o."+orphan.UnitName+".meta_check"]; emitted || orphan.Probe != nil {
			t.Fatalf("incomplete or unsafe orphan was pre-probed: %s", orphan.UnitName)
		}
	}
	if len(host.OrphanUnits) != len(names) {
		t.Fatalf("orphan scan did not complete: got %d units", len(host.OrphanUnits))
	}
}

func TestLinuxPurgeProbeRejectsEmptyAndFailedOwnership(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux GNU utilities")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	writeTestFile(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\nprintf '%s\\n' LoadState=loaded\n", 0o755)
	writeTestFile(t, filepath.Join(bin, "stat"), `#!/bin/sh
case "$4" in */rejected) exit 1 ;; */empty) exit 0 ;; *) printf '1000\n' ;; esac
`, 0o755)
	writeTestFile(t, filepath.Join(bin, "id"), `#!/bin/sh
case "$3" in bot) printf '1000\n' ;; missing) exit 1 ;; empty) exit 0 ;; *) exit 2 ;; esac
`, 0o755)
	args := []string{"nonce", "false", root, root, "||", "false", "", "false", "true"}
	for _, row := range []struct{ dir, user string }{{"good", "bot"}, {"rejected", "missing"}, {"empty", "empty"}, {"mismatch", "missing"}} {
		dir := filepath.Join(root, row.dir)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		args = append(args, row.dir, dir, "_work", row.user)
	}
	sections, err := parseSections(runScript(t, probeScript, bin, args...), "nonce")
	if err != nil {
		t.Fatal(err)
	}
	if check := parseInstance(testSpec(), sections, "i.0").PurgeCheck; !check.Checked || !check.OK {
		t.Fatalf("valid owner was rejected: %+v", check)
	}
	for i, user := range []string{"missing", "empty", "missing"} {
		check := parseInstance(testSpec(), sections, fmt.Sprintf("i.%d", i+1)).PurgeCheck
		if !check.Checked || check.OK || !strings.Contains(check.Error, "is not owned by "+user) {
			t.Fatalf("unsafe purge accepted or wrong tuple user %q: %+v", user, check)
		}
	}
}

func TestRemovePurgePlanningValidatesPathsBeforeProbeResult(t *testing.T) {
	spec := testSpec()
	host := oneHost(spec)[0]
	host.CacheDir = spec.RunnerDir + "/cache"
	frames := configuredFrames(t, spec, "")
	frames["i.0.purge"] = "ok=no\nerr=ownership diagnostic"
	m, fakes, _, stderr := fixture(t, []config.HostSpec{host}, map[string]map[string]string{host.Name: frames})
	if _, err := m.Remove(t.Context(), RemoveOptions{InstanceIDs: []string{spec.InstanceID}, PurgeDir: true}); err == nil ||
		!strings.Contains(stderr.String(), "overlaps cache_dir") || strings.Contains(stderr.String(), "ownership diagnostic") || len(fakes[host.Name].Calls()) != 2 {
		t.Fatalf("static purge checks did not run first: %s, %v", stderr, err)
	}
}

func TestPreparePendingBusyDoesNotWriteMarker(t *testing.T) {
	requirePOSIXShell(t)
	root := t.TempDir()
	bin, marker := filepath.Join(root, "bin"), filepath.Join(root, "pending", "test.pending")
	writeTestFile(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\nprintf '%s\\n' LoadState=loaded MainPID=120\n", 0o755)
	writeTestFile(t, filepath.Join(bin, "ps"), "#!/bin/sh\nprintf '%s\\n' '120 1 runsvc.sh' '121 120 Runner.Worker'\n", 0o755)
	for _, script := range []struct {
		text string
		args []string
	}{
		{preparePendingScript, []string{"test.service", marker, "false", "false", "true"}},
		{convergeUnitRootScript, []string{"test.service", filepath.Join(root, "unit"), marker, "true", "false", "false", "true"}},
	} {
		for _, allow := range []bool{true, false} {
			args := slices.Clone(script.args)
			if !allow {
				args[len(args)-1] = "false"
			}
			out, err := scriptOutput(t, script.text, bin, args...)
			if (err == nil) != allow || (allow && out != "busy\n") || (!allow && !strings.Contains(out, "busy with Runner.Worker")) {
				t.Fatalf("busy guard allow=%t: %q, %v", allow, out, err)
			}
			if _, err := os.Stat(filepath.Dir(marker)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("busy guard created pending directory: %v", err)
			}
		}
	}
}

func TestLinuxUnitConvergeReloadChecksNewPIDAndKeepsPendingOnFailure(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux GNU utilities")
	}
	for _, mode := range []string{"busy after reload", "restart fails", "success"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			bin, marker, unit := filepath.Join(root, "bin"), filepath.Join(root, "pending", "test.pending"), filepath.Join(root, "unit")
			t.Setenv("TEST_RELOADED", filepath.Join(root, "reloaded"))
			t.Setenv("TEST_MARKER", marker)
			t.Setenv("TEST_UNIT", unit)
			t.Setenv("TEST_MODE", mode)
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			writeTestFile(t, filepath.Join(bin, "systemctl"), `#!/bin/sh
case "$1" in
	show)
		pid=110
		if [ -f "$TEST_RELOADED" ]; then pid=120; fi
		printf '%s\n' LoadState=loaded "MainPID=$pid" ;;
	daemon-reload)
		[ -f "$TEST_MARKER" ] && [ "$(cat "$TEST_UNIT")" = 'new unit' ] || exit 8
		touch "$TEST_RELOADED" ;;
	enable) [ -f "$TEST_MARKER" ] ;;
	restart)
		[ -f "$TEST_MARKER" ] || exit 8
		[ "$TEST_MODE" != 'restart fails' ] ;;
	*) exit 9 ;;
esac
`, 0o755)
			writeTestFile(t, filepath.Join(bin, "ps"), `#!/bin/sh
if [ "$TEST_MODE" = 'busy after reload' ]; then
	printf '%s\n' '120 1 runsvc.sh' '121 120 Runner.Worker'
fi
`, 0o755)
			cmd := exec.CommandContext(t.Context(), "sh", "-c", convergeUnitRootScript, "--", "test.service", unit, marker, "true", "false", "false", "true")
			cmd.Stdin = strings.NewReader("new unit\n")
			out, err := cmd.CombinedOutput()
			if (err == nil) != (mode == "success") || (mode == "busy after reload" && !strings.Contains(string(out), "is busy with Runner.Worker")) {
				t.Fatalf("converge (%s): %q, %v", mode, out, err)
			}
			if _, err := os.Stat(marker); (mode == "success" && !errors.Is(err, os.ErrNotExist)) || (mode != "success" && err != nil) {
				t.Fatalf("pending marker after %s: %v", mode, err)
			}
		})
	}
}

func TestLinuxSyncRunnerFilesStdinAndAtomicReplacement(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux GNU utilities")
	}
	dir := t.TempDir()
	legacy := filepath.Join(dir, "legacy")
	writeTestFile(t, legacy, "original", 0o600)
	writeTestFile(t, filepath.Join(dir, "bin/runsvc.sh"), "service\n", 0o755)
	for _, name := range []string{MetaFilename, ".env", ".path", "runsvc.sh"} {
		if err := os.Symlink(legacy, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	dotPath := " /opt/" + strings.Repeat("path-with-\\-space ", 2500) + ":/usr/bin "
	meta := "{\"labels\":[\"" + strings.Repeat("metadata", 5000) + "\"]}\n"
	cmd := exec.CommandContext(t.Context(), "sh", "-c", syncRunnerFilesScript, "--", "true", "true", "true", "true")
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(dotPath+"\n"+meta)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sync files: %q, %v", out, err)
	}
	for name, want := range map[string]string{MetaFilename: meta, ".env": "", ".path": dotPath + "\n", "runsvc.sh": "service\n", "legacy": "original"} {
		filename := filepath.Join(dir, name)
		content, err := os.ReadFile(filename)
		info, statErr := os.Lstat(filename)
		mode := os.FileMode(0o644)
		switch name {
		case "runsvc.sh":
			mode = 0o755
		case "legacy":
			mode = 0o600
		}
		if err != nil || statErr != nil || !info.Mode().IsRegular() || info.Mode().Perm() != mode || string(content) != want {
			t.Fatalf("incorrect atomic replacement for %s, read=%v stat=%v", name, err, statErr)
		}
	}
	if err := os.Rename(filepath.Join(dir, ".env"), filepath.Join(dir, "saved-env")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, ".env"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd = exec.CommandContext(t.Context(), "sh", "-c", syncRunnerFilesScript, "--", "false", "false", "true", "false")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "runner file is a directory") {
		t.Fatalf("real directory was accepted: %q, %v", out, err)
	}
}

func TestStopAndConfirmStoppedShellUsesLivePreStopPID(t *testing.T) {
	requirePOSIXShell(t)
	for _, tc := range []struct {
		name, livePID, workerParent string
	}{
		{name: "no worker", livePID: "120"},
		{name: "live pre-stop PID", livePID: "120", workerParent: "120"},
		{name: "zero live PID preserves probe PID", livePID: "0", workerParent: "110"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("TEST_STOPPED", filepath.Join(root, "stopped"))
			t.Setenv("TEST_LIVE_PID", tc.livePID)
			t.Setenv("TEST_WORKER_PARENT", tc.workerParent)
			writeTestFile(t, filepath.Join(root, "systemctl"), `#!/bin/sh
case "$1" in
	show)
		if [ -e "$TEST_STOPPED" ]; then
			printf '%s\n' LoadState=loaded ActiveState=inactive MainPID=0
		else
			printf '%s\n' LoadState=loaded ActiveState=active "MainPID=$TEST_LIVE_PID"
		fi ;;
	stop) touch "$TEST_STOPPED" ;;
	*) exit 9 ;;
esac
`, 0o755)
			writeTestFile(t, filepath.Join(root, "ps"), `#!/bin/sh
if [ -e "$TEST_STOPPED" ] && [ -n "$TEST_WORKER_PARENT" ]; then
	printf '%s\n' "$TEST_WORKER_PARENT 1 runsvc.sh" "121 $TEST_WORKER_PARENT Runner.Worker"
fi
`, 0o755)
			out, err := scriptOutput(t, stopAndConfirmStoppedScript, root, "test.service", "", "110", "true")
			worker := tc.workerParent != ""
			if !hasLine(out, "unit_stopped=yes") || (err != nil) != worker || strings.Contains(out, "still has Runner.Worker") != worker {
				t.Fatalf("post-stop check failed: %q, %v", out, err)
			}
		})
	}
}

func TestTeardownUnitShell(t *testing.T) {
	requirePOSIXShell(t)
	for _, shell := range []string{"sh", "bash"} {
		t.Run(shell, func(t *testing.T) {
			root := t.TempDir()
			bin, unit, marker := filepath.Join(root, "bin"), filepath.Join(root, "unit"), filepath.Join(root, "marker")
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			t.Setenv("TEST_UNIT", unit)
			t.Setenv("TEST_MARKER", marker)
			writeTestFile(t, unit, "unit", 0o644)
			writeTestFile(t, marker, "", 0o644)
			writeTestFile(t, filepath.Join(bin, "systemctl"), `#!/bin/sh
case "$1" in
	show) printf '%s\n' LoadState=loaded MainPID=0;;
	stop|disable)
		[ -f "$TEST_UNIT" ] && [ -f "$TEST_MARKER" ] || exit 7
		printf '%s\n' "$1";;
	daemon-reload)
		[ ! -e "$TEST_UNIT" ] && [ ! -e "$TEST_MARKER" ] || exit 8
		printf 'reload failed\n' >&2
		exit 9;;
	*) exit 10;;
esac
`, 0o755)
			cmd := exec.CommandContext(t.Context(), shell, "-c", teardownUnitScript, "--", "test.service", unit, marker, "true", "true", "false")
			out, err := cmd.CombinedOutput()
			var status *exec.ExitError
			if !errors.As(err, &status) || status.ExitCode() != 9 || string(out) != "stop\ndisable\nunit_removed=yes\nreload failed\n" {
				t.Fatalf("teardown result: %q, %v", out, err)
			}
		})
	}
}

func TestLinuxCleanCacheBatchIsolatesDirectories(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux GNU utilities")
	}
	root := t.TempDir()
	missing, unsafe, valid := filepath.Join(root, "a-missing"), filepath.Join(root, "b-link"), filepath.Join(root, "c-valid")
	old := tarballName("x64", "2.9.0")
	newest := tarballName("x64", "2.10.0")
	writeTestFile(t, filepath.Join(valid, old), "old", 0o644)
	writeTestFile(t, filepath.Join(valid, newest), "newest", 0o644)
	if err := os.Symlink(valid, unsafe); err != nil {
		t.Fatal(err)
	}
	spec := testSpec()
	host := inspectedHost{HostProbe: HostProbe{Host: config.HostSpec{Name: "test", CacheDir: "/"}}}
	selected := make(map[string]bool)
	for i, dir := range []string{missing, unsafe, valid} {
		spec.InstanceID, spec.CacheDir, spec.Version, spec.Arch = fmt.Sprintf("unit-%d", i), dir, "latest", "x64"
		host.Host.Instances = append(host.Host.Instances, spec)
		selected[spec.InstanceID] = true
	}
	fake := &transport.FakeTransport{ExecFunc: func(_ context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
		if !req.AsRoot || req.Script != cleanCacheBatchScript || slices.Contains(req.Args[3:], "/") {
			t.Fatalf("incorrect cache arguments: %q", req.Args)
		}
		out, err := scriptOutput(t, req.Script, "", req.Args...)
		return transport.ExecResult{Stdout: out}, err
	}}
	host.transport = fake
	results := cleanCaches(t.Context(), host, selected, false)
	if len(fake.Calls()) != 1 || len(results) != 4 || results[0].Err == nil || results[1].Err != nil ||
		results[2].Err == nil || results[3].Err != nil || !slices.Equal(results[3].Actions, []string{"remove " + filepath.Join(valid, old)}) {
		t.Fatalf("directory failures were not isolated: %+v", results)
	}
	if _, err := os.Stat(filepath.Join(valid, old)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired package still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(valid, newest)); err != nil {
		t.Fatalf("newest package was removed: %v", err)
	}
}

func TestSyncRunnerFilesFallsBackForMultilinePath(t *testing.T) {
	spec := testSpec()
	spec.Path = "/opt/bin\n/usr/bin"
	plan := applyPlan{spec: spec, syncDotEnv: true, syncDotPath: true}
	fake := &transport.FakeTransport{ExecFunc: func(_ context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
		data, err := io.ReadAll(req.Stdin)
		if err != nil || req.AsUser != spec.User || req.AsRoot {
			t.Fatalf("runner sync privilege or input: %v", err)
		}
		switch req.Script {
		case syncRunnerFilesScript:
			if len(data) != 0 || !slices.Equal(req.Args, []string{"false", "false", "true", "false"}) {
				t.Fatalf("multiline path entered the batched stdin protocol: %q", req.Args)
			}
		case writeRunnerFileScript:
			if string(data) != spec.Path+"\n" || !slices.Equal(req.Args, []string{spec.RunnerDir + "/.path"}) {
				t.Fatalf("incorrect standalone path: %q, %q", req.Args, data)
			}
		default:
			t.Fatal("unexpected runner file command")
		}
		return transport.ExecResult{}, nil
	}}
	if err := syncRunnerFiles(t.Context(), fake, &plan, false); err != nil {
		t.Fatal(err)
	}
	expectTrace(t, fake, "sync runner files", "write .path")
}

func TestVerifiedTarballInvalidatedWhenAnotherDigestUsesSamePath(t *testing.T) {
	spec := testSpec()
	spec.Arch, spec.DownloadURL = "x64", "https://example.test/package"
	spec.SHA256 = strings.Repeat("a", 64)
	other := spec
	other.SHA256 = strings.Repeat("b", 64)
	verified := make(map[tarballCacheKey]string)
	var cachedDigest string
	var downloaded []string
	fake := &transport.FakeTransport{ExecFunc: func(_ context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
		switch req.Script {
		case checksumScript + checkCacheScript:
			if req.Args[1] == cachedDigest {
				return transport.ExecResult{Stdout: "hit\n"}, nil
			}
		case checksumScript + downloadScript:
			cachedDigest = req.Args[1]
			downloaded = append(downloaded, cachedDigest)
			if cachedDigest == other.SHA256 {
				return transport.ExecResult{}, errors.New("connection lost after replacing cache file")
			}
		default:
			t.Fatal("unexpected tarball command")
		}
		return transport.ExecResult{}, nil
	}}
	m := &Manager{}
	for _, target := range []config.RunnerSpec{spec, spec, other, spec, spec} {
		if _, err := m.ensureVerifiedTarball(t.Context(), fake, target, localTarball{}, nil, verified); (err != nil) != (target.SHA256 == other.SHA256) {
			t.Fatalf("cache acquisition error: %v", err)
		}
	}
	if !slices.Equal(downloaded, []string{spec.SHA256, other.SHA256, spec.SHA256}) || len(fake.Calls()) != 6 {
		t.Fatalf("cache reused stale content or missed identical downloads: %v, calls=%d", downloaded, len(fake.Calls()))
	}
}

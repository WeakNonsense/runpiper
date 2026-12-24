package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/WeakNonsense/runpiper/internal/config"
	"github.com/WeakNonsense/runpiper/internal/systemd"
	"github.com/WeakNonsense/runpiper/internal/transport"
)

func TestCompareSemver(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
		err  bool
	}{
		{"2.9.0", "2.10.0", -1, false},
		{"2.338.2", "2.338.2", 0, false},
		{"2.340.0", "2.338.2", 1, false},
		{"3.0.0", "2.999.999", 1, false},
		{"v2.1.0", "2.1.0", 0, true},
		{"2.1", "2.1.0", 0, true},
		{"999999999999999999999999.0.0", "2.1.0", 0, true},
	} {
		got, err := compareSemver(tc.a, tc.b)
		if (err != nil) != tc.err || (!tc.err && got != tc.want) {
			t.Fatalf("compareSemver(%q, %q) = (%d, %v), want (%d, err=%t)", tc.a, tc.b, got, err, tc.want, tc.err)
		}
	}
}

func TestRemoveBatchAndOrphans(t *testing.T) {
	t.Run("multi-ID across hosts reuses single removal token", func(t *testing.T) {
		a := testSpec()
		a.Host, a.InstanceID, a.RunnerName, a.RunnerDir = "h1", "run-a", "run-a", "/srv/runners/run-a"
		b := testSpec()
		b.Host, b.InstanceID, b.RunnerName, b.RunnerDir = "h2", "run-b", "run-b", "/srv/runners/run-b"
		m, fakes, out, stderr := fixture(t, append(oneHost(a), oneHost(b)...), map[string]map[string]string{
			"h1": configuredFrames(t, a, ""),
			"h2": configuredFrames(t, b, ""),
		})
		m.TokenOptions.Stdin = strings.NewReader("shared-remove-token\n")
		var unregistered []string
		for _, spec := range []config.RunnerSpec{a, b} {
			fake := fakes[spec.Host]
			base := fake.ExecFunc
			fake.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
				if req.Script == runnerConfigScript {
					checkSecret(t, req, "shared-remove-token")
					unregistered = append(unregistered, spec.Host+"/"+spec.InstanceID)
				}
				return base(ctx, req)
			}
		}
		results, err := m.Remove(t.Context(), RemoveOptions{
			InstanceIDs: []string{"run-b", "run-a"},
			TokenStdin:  true,
		})
		if err != nil || len(results) != 2 || stderr.Len() != 0 {
			t.Fatalf("results=%+v err=%v stderr=%s", results, err, stderr)
		}
		// Hosts execute in topology order (h1 then h2).
		if !slices.Equal(unregistered, []string{"h1/run-a", "h2/run-b"}) {
			t.Fatalf("unregistered order = %v", unregistered)
		}
		if !strings.Contains(out.String(), "h1/run-a: unregister runner") || !strings.Contains(out.String(), "h2/run-b: unregister runner") {
			t.Fatalf("unexpected stdout:\n%s", out)
		}
	})

	t.Run("only selects replica group", func(t *testing.T) {
		r1 := testSpec()
		r1.GroupID, r1.InstanceID, r1.RunnerName, r1.RunnerDir = "pool", "pool-01", "pool-01", "/srv/runners/pool-01"
		r2 := testSpec()
		r2.GroupID, r2.InstanceID, r2.RunnerName, r2.RunnerDir = "pool", "pool-02", "pool-02", "/srv/runners/pool-02"
		other := testSpec()
		other.GroupID, other.InstanceID, other.RunnerName, other.RunnerDir = "keep", "keep", "keep", "/srv/runners/keep"
		host := oneHost(r1)[0]
		host.Instances = []config.RunnerSpec{r1, r2, other}
		frames := map[string]string{}
		for i, spec := range host.Instances {
			prefix := fmt.Sprintf("i.%d.", i)
			for k, v := range configuredFrames(t, spec, "") {
				frames[prefix+strings.TrimPrefix(k, "i.0.")] = v
			}
		}
		m, fakes, out, stderr := fixture(t, []config.HostSpec{host}, map[string]map[string]string{host.Name: frames})
		results, err := m.Remove(t.Context(), RemoveOptions{Only: []string{"pool"}, LocalOnly: true})
		if err != nil || len(results) != 2 || stderr.Len() != 0 {
			t.Fatalf("only remove results=%+v err=%v stderr=%s", results, err, stderr)
		}
		if strings.Contains(out.String(), "keep") || !strings.Contains(out.String(), "pool-01") || !strings.Contains(out.String(), "pool-02") {
			t.Fatalf("unexpected stdout:\n%s", out)
		}
		if slices.Contains(execTrace(fakes[host.Name]), "rm -f -- "+other.UnitPath()+" "+systemd.PendingMarkerPath(other.InstanceID)) {
			t.Fatal("removed unselected instance")
		}
	})

	t.Run("orphans batches probe, skips malformed, handles empty host", func(t *testing.T) {
		o1 := testSpec()
		o1.Host, o1.InstanceID, o1.RunnerName, o1.RunnerDir = "h1", "old-01", "old-01", "/srv/runners/old-01"
		o2 := testSpec()
		o2.Host, o2.InstanceID, o2.RunnerName, o2.RunnerDir = "h1", "old-02", "old-02", "/srv/runners/old-02"
		h1 := config.HostSpec{Name: "h1", Local: true, BaseDir: "/srv/runners", CacheDir: "/srv/runners/.cache"}
		h2 := config.HostSpec{Name: "h2", Local: true, BaseDir: "/srv/runners", CacheDir: "/srv/runners/.cache"}
		h1Frames := map[string]string{
			"u." + o1.UnitName() + ".unit":    "ActiveState=active\nUnitFileState=enabled",
			"u." + o1.UnitName() + ".content": testUnit(t, o1),
			"u." + o2.UnitName() + ".unit":    "ActiveState=inactive\nUnitFileState=disabled",
			"u." + o2.UnitName() + ".content": testUnit(t, o2),
			"u.runpiper-bad.service.unit":     "ActiveState=active\nUnitFileState=enabled",
			"u.runpiper-bad.service.content":  "# Managed by runpiper\n# instance_id=bad\n# runner_dir=/srv/runners/bad\n# user=bot\x1b[31m\n[Unit]\n",
		}
		m, fakes, out, stderr := fixture(t, []config.HostSpec{h1, h2}, map[string]map[string]string{
			"h1": h1Frames,
			"h2": {},
		})
		m.TokenOptions.Stdin = strings.NewReader("orphan-token\n")
		var batchCalls int
		var unregistered int
		base := fakes["h1"].ExecFunc
		fakes["h1"].ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
			switch req.Script {
			case orphanBatchProbeScript:
				batchCalls++
				if !slices.Equal(req.Args[1:], []string{o1.RunnerDir, o2.RunnerDir}) {
					t.Fatalf("unexpected batch probe args: %v", req.Args)
				}
				return probeReply(req.Args[0], map[string]string{
					"o.0.state":  "directory=yes\nreadable=yes\n.runner=yes\n.credentials=yes",
					"o.0.runner": fmt.Sprintf(`{"gitHubUrl":%q,"agentName":%q}`, o1.TargetURL(), o1.RunnerName),
					"o.1.state":  "directory=yes\nreadable=yes\n.runner=yes\n.credentials=yes",
					"o.1.runner": fmt.Sprintf(`{"gitHubUrl":%q,"agentName":%q}`, o2.TargetURL(), o2.RunnerName),
				}), nil
			case runnerConfigScript:
				unregistered++
				checkSecret(t, req, "orphan-token")
			}
			return base(ctx, req)
		}
		results, err := m.Remove(t.Context(), RemoveOptions{Orphans: true, TokenStdin: true})
		if err == nil || batchCalls != 1 || unregistered != 2 || len(results) != 4 {
			t.Fatalf("batchCalls=%d unregistered=%d len=%d err=%v\nout:\n%s\nstderr:\n%s", batchCalls, unregistered, len(results), err, out, stderr)
		}
		if !strings.Contains(out.String(), "h2: no orphan units") {
			t.Fatalf("missing empty host message:\n%s", out)
		}
		if !strings.Contains(stderr.String(), "h1/runpiper-bad.service: invalid ownership metadata\n") ||
			strings.Contains(stderr.String(), "\x1b[31m") ||
			strings.Contains(stderr.String(), "runpiper-bad.service: runpiper-bad.service") {
			t.Fatalf("malformed orphan error not sanitized:\n%q", stderr.String())
		}
	})

	t.Run("upfront token validation prevents partial mutation", func(t *testing.T) {
		a := testSpec()
		a.Host, a.InstanceID, a.Target = "h1", "a", "org-one"
		b := testSpec()
		b.Host, b.InstanceID, b.Target = "h2", "b", "org-two"
		m, fakes, out, stderr := fixture(t, append(oneHost(a), oneHost(b)...), map[string]map[string]string{
			"h1": configuredFrames(t, a, ""),
			"h2": configuredFrames(t, b, ""),
		})
		m.TokenOptions.Stdin = strings.NewReader("one-token\n")
		results, err := m.Remove(t.Context(), RemoveOptions{
			InstanceIDs: []string{"a", "b"},
			TokenStdin:  true,
		})
		if err == nil || !strings.Contains(err.Error(), "one distinct token") || results != nil || out.Len() != 0 || stderr.Len() != 0 {
			t.Fatalf("expected clean upfront token error: results=%+v err=%v out=%q stderr=%q", results, err, out, stderr)
		}
		expectTrace(t, fakes["h1"])
		expectTrace(t, fakes["h2"])

		// Non-TTY without token source also fails upfront before stopping services.
		m.TokenOptions.IsTerminal = func() bool { return false }
		results, err = m.Remove(t.Context(), RemoveOptions{InstanceIDs: []string{"a"}})
		if err == nil || !strings.Contains(err.Error(), "terminal is required") || results != nil {
			t.Fatalf("expected upfront non-TTY error: results=%+v err=%v", results, err)
		}
		expectTrace(t, fakes["h1"])
	})

	t.Run("purge overlap guard checks configured against valid orphans", func(t *testing.T) {
		parent := testSpec()
		parent.InstanceID, parent.RunnerDir = "parent", "/srv/runners/parent"
		child := testSpec()
		child.InstanceID, child.RunnerDir = "child", "/srv/runners/parent/child"
		host := oneHost(parent)[0]
		frames := configuredFrames(t, parent, "")
		frames["u."+child.UnitName()+".unit"] = "ActiveState=active\nUnitFileState=enabled"
		frames["u."+child.UnitName()+".content"] = testUnit(t, child)
		m, fakes, _, stderr := fixture(t, []config.HostSpec{host}, map[string]map[string]string{host.Name: frames})
		_, err := m.Remove(t.Context(), RemoveOptions{
			InstanceIDs: []string{"parent"},
			LocalOnly:   true,
			PurgeDir:    true,
		})
		if err == nil || !strings.Contains(stderr.String(), "overlaps orphan instance \"child\"") {
			t.Fatalf("expected orphan overlap refusal: err=%v stderr=%s", err, stderr)
		}
		expectTrace(t, fakes[host.Name])
	})

	t.Run("mid-batch orphan failure restores only failed orphan and continues", func(t *testing.T) {
		o1 := testSpec()
		o1.InstanceID, o1.RunnerName, o1.RunnerDir = "old-01", "old-01", "/srv/runners/old-01"
		o2 := testSpec()
		o2.InstanceID, o2.RunnerName, o2.RunnerDir = "old-02", "old-02", "/srv/runners/old-02"
		host := config.HostSpec{Name: o1.Host, Local: true, BaseDir: "/srv/runners", CacheDir: "/srv/runners/.cache"}
		frames := map[string]string{
			"u." + o1.UnitName() + ".unit":    "ActiveState=active\nUnitFileState=enabled",
			"u." + o1.UnitName() + ".content": testUnit(t, o1),
			"u." + o2.UnitName() + ".unit":    "ActiveState=active\nUnitFileState=enabled",
			"u." + o2.UnitName() + ".content": testUnit(t, o2),
		}
		m, fakes, _, _ := fixture(t, []config.HostSpec{host}, map[string]map[string]string{host.Name: frames})
		m.TokenOptions.Stdin = strings.NewReader("tok\n")
		var restored []string
		var succeeded []string
		base := fakes[host.Name].ExecFunc
		fakes[host.Name].ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
			switch req.Script {
			case orphanBatchProbeScript:
				return probeReply(req.Args[0], map[string]string{
					"o.0.state":  "directory=yes\nreadable=yes\n.runner=yes\n.credentials=yes",
					"o.0.runner": fmt.Sprintf(`{"gitHubUrl":%q,"agentName":%q}`, o1.TargetURL(), o1.RunnerName),
					"o.1.state":  "directory=yes\nreadable=yes\n.runner=yes\n.credentials=yes",
					"o.1.runner": fmt.Sprintf(`{"gitHubUrl":%q,"agentName":%q}`, o2.TargetURL(), o2.RunnerName),
				}), nil
			case runnerConfigScript:
				if req.Cwd == o1.RunnerDir {
					return transport.ExecResult{}, errors.New("boom")
				}
				succeeded = append(succeeded, req.Cwd)
			case restoreOrphanScript:
				restored = append(restored, req.Args[0])
			}
			return base(ctx, req)
		}
		results, err := m.Remove(t.Context(), RemoveOptions{Orphans: true, TokenStdin: true})
		if err == nil || len(results) != 2 || results[0].Err == nil || results[1].Err != nil ||
			!slices.Equal(restored, []string{o1.UnitPath()}) || !slices.Equal(succeeded, []string{o2.RunnerDir}) {
			t.Fatalf("results=%+v err=%v restored=%v succeeded=%v", results, err, restored, succeeded)
		}
	})

	t.Run("orphan batch probe error strips stdout secrets and isolates healthy targets", func(t *testing.T) {
		cfgInst := testSpec()
		cfgInst.Host, cfgInst.InstanceID, cfgInst.RunnerName, cfgInst.RunnerDir = "h1", "cfg-1", "cfg-1", "/srv/runners/cfg-1"
		o1 := testSpec()
		o1.Host, o1.InstanceID, o1.RunnerName, o1.RunnerDir = "h1", "old-1", "old-1", "/srv/runners/old-1"
		host := oneHost(cfgInst)[0]
		frames := configuredFrames(t, cfgInst, "")
		frames["u."+o1.UnitName()+".unit"] = "ActiveState=active\nUnitFileState=enabled"
		frames["u."+o1.UnitName()+".content"] = testUnit(t, o1)
		m, fakes, out, stderr := fixture(t, []config.HostSpec{host}, map[string]map[string]string{"h1": frames})
		base := fakes["h1"].ExecFunc
		fakes["h1"].ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
			if req.Script == orphanBatchProbeScript {
				return transport.ExecResult{}, &transport.ExecError{
					Command:  "sh -c orphanProbeBatch",
					ExitCode: 1,
					Stdout:   "LEGACY_SECRET=top-secret-password",
					Stderr:   "cat failed",
				}
			}
			return base(ctx, req)
		}
		results, err := m.Remove(t.Context(), RemoveOptions{
			Hosts:       []string{"h1"},
			InstanceIDs: []string{"cfg-1", "old-1"},
			LocalOnly:   true,
		})
		if err == nil || len(results) != 2 || results[0].Err != nil || results[1].Err == nil {
			t.Fatalf("results=%+v err=%v", results, err)
		}
		if strings.Contains(out.String()+stderr.String()+results[1].Err.Error(), "top-secret-password") {
			t.Fatalf("orphan batch probe error leaked legacy .env stdout:\nstderr=%s\nerr=%v", stderr, results[1].Err)
		}
		if slices.Contains(execTrace(fakes["h1"]), "rm -f -- "+o1.UnitPath()+" "+systemd.PendingMarkerPath(o1.InstanceID)) {
			t.Fatal("failed orphan probe should not remove orphan unit")
		}

		// Truncated orphan batch probe output also fails cleanly without mutation.
		fakes["h1"].ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
			if req.Script == orphanBatchProbeScript {
				return probeReply(req.Args[0], map[string]string{}), nil
			}
			return base(ctx, req)
		}
		results, err = m.Remove(t.Context(), RemoveOptions{Hosts: []string{"h1"}, Orphans: true, LocalOnly: true})
		if err == nil || len(results) != 1 || results[0].Err == nil || !strings.Contains(results[0].Err.Error(), "probe omitted orphan") {
			t.Fatalf("truncated batch probe results=%+v err=%v", results, err)
		}
	})

	t.Run("purge overlap guard checks orphan-vs-orphan overlap and allows non-overlapping self", func(t *testing.T) {
		p1 := testSpec()
		p1.InstanceID, p1.RunnerDir = "parent", "/srv/runners/parent"
		p2 := testSpec()
		p2.InstanceID, p2.RunnerDir = "child", "/srv/runners/parent/child"
		okOrphan := testSpec()
		okOrphan.InstanceID, okOrphan.RunnerDir = "separate", "/srv/runners/separate"
		host := config.HostSpec{Name: p1.Host, Local: true, BaseDir: "/srv/runners", CacheDir: "/srv/runners/.cache"}
		frames := map[string]string{
			"u." + p1.UnitName() + ".unit":          "ActiveState=inactive\nUnitFileState=disabled",
			"u." + p1.UnitName() + ".content":       testUnit(t, p1),
			"u." + p2.UnitName() + ".unit":          "ActiveState=inactive\nUnitFileState=disabled",
			"u." + p2.UnitName() + ".content":       testUnit(t, p2),
			"u." + okOrphan.UnitName() + ".unit":    "ActiveState=inactive\nUnitFileState=disabled",
			"u." + okOrphan.UnitName() + ".content": testUnit(t, okOrphan),
		}
		m, fakes, _, _ := fixture(t, []config.HostSpec{host}, map[string]map[string]string{host.Name: frames})
		base := fakes[host.Name].ExecFunc
		var purged []string
		fakes[host.Name].ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
			switch {
			case req.Script == orphanBatchProbeScript:
				return probeReply(req.Args[0], map[string]string{
					"o.0.state": "directory=yes\nreadable=yes",
					"o.1.state": "directory=yes\nreadable=yes",
					"o.2.state": "directory=yes\nreadable=yes",
				}), nil
			case strings.Contains(req.Script, "rm -rf"):
				purged = append(purged, req.Args[0])
			}
			return base(ctx, req)
		}
		results, err := m.Remove(t.Context(), RemoveOptions{Orphans: true, LocalOnly: true, PurgeDir: true})
		if err == nil || len(results) != 3 {
			t.Fatalf("results=%+v err=%v", results, err)
		}
		// Sorted by unit name: child, parent, separate.
		if results[0].Err == nil || !strings.Contains(results[0].Err.Error(), "overlaps orphan instance") ||
			results[1].Err == nil || !strings.Contains(results[1].Err.Error(), "overlaps orphan instance") ||
			results[2].Err != nil || !slices.Equal(purged, []string{okOrphan.RunnerDir}) {
			t.Fatalf("unexpected orphan purge results=%+v purged=%v", results, purged)
		}
	})

	t.Run("upfront token validation with prior host failure reports failed host and executes nothing", func(t *testing.T) {
		a := testSpec()
		a.Host, a.InstanceID, a.Target = "h1", "a", "org-one"
		b := testSpec()
		b.Host, b.InstanceID, b.Target = "h2", "b", "org-one"
		c := testSpec()
		c.Host, c.InstanceID, c.Target = "h3", "c", "org-two"
		m, fakes, out, stderr := fixture(t, append(append(oneHost(a), oneHost(b)...), oneHost(c)...), map[string]map[string]string{
			"h1": configuredFrames(t, a, ""),
			"h2": configuredFrames(t, b, ""),
			"h3": configuredFrames(t, c, ""),
		})
		fakes["h1"].PreflightFunc = func(context.Context, bool) (transport.HostCapabilities, error) {
			return transport.HostCapabilities{}, errors.New("ssh down")
		}
		m.TokenOptions.Stdin = strings.NewReader("one-token\n")
		results, err := m.Remove(t.Context(), RemoveOptions{
			InstanceIDs: []string{"a", "b", "c"},
			TokenStdin:  true,
		})
		if err == nil || len(results) != 1 || results[0].Host != "h1" || out.Len() != 0 ||
			!strings.Contains(stderr.String(), "h1: ssh down") ||
			!strings.Contains(err.Error(), "one distinct token") {
			t.Fatalf("results=%+v err=%v out=%q stderr=%q", results, err, out, stderr)
		}
		expectTrace(t, fakes["h2"])
		expectTrace(t, fakes["h3"])
	})

	t.Run("mixed configured valid orphan and missing orphan honors request order and context cancellation", func(t *testing.T) {
		cfgInst := testSpec()
		cfgInst.InstanceID, cfgInst.RunnerName, cfgInst.RunnerDir = "cfg-1", "cfg-1", "/srv/runners/cfg-1"
		orph := testSpec()
		orph.InstanceID, orph.RunnerName, orph.RunnerDir = "old-1", "old-1", "/srv/runners/old-1"
		host := oneHost(cfgInst)[0]
		frames := configuredFrames(t, cfgInst, "")
		frames["u."+orph.UnitName()+".unit"] = "ActiveState=inactive\nUnitFileState=disabled"
		frames["u."+orph.UnitName()+".content"] = testUnit(t, orph)

		m, fakes, _, _ := fixture(t, []config.HostSpec{host}, map[string]map[string]string{host.Name: frames})
		base := fakes[host.Name].ExecFunc
		var removedDirs []string
		fakes[host.Name].ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
			switch {
			case req.Script == orphanBatchProbeScript:
				return probeReply(req.Args[0], map[string]string{"o.0.state": "directory=yes\nreadable=yes"}), nil
			case slices.Contains(req.Command, ".credentials"):
				removedDirs = append(removedDirs, req.Cwd)
			}
			return base(ctx, req)
		}
		results, err := m.Remove(t.Context(), RemoveOptions{
			Hosts:       []string{host.Name},
			InstanceIDs: []string{"old-1", "missing-1", "cfg-1"},
			LocalOnly:   true,
		})
		if err == nil || len(results) != 3 || results[0].Err != nil || results[1].Err == nil || results[2].Err != nil ||
			!slices.Equal(removedDirs, []string{orph.RunnerDir, cfgInst.RunnerDir}) {
			t.Fatalf("results=%+v err=%v removedDirs=%v", results, err, removedDirs)
		}

		// Mid-batch cancellation skips remaining targets.
		ctx, cancel := context.WithCancel(t.Context())
		m2, fakes2, _, _ := fixture(t, []config.HostSpec{host}, map[string]map[string]string{host.Name: frames})
		base2 := fakes2[host.Name].ExecFunc
		var promptCalls int
		m2.TokenOptions.IsTerminal = func() bool { return true }
		m2.TokenOptions.ReadPassword = func() ([]byte, error) {
			promptCalls++
			return []byte("tok"), nil
		}
		var canceledDirs []string
		fakes2[host.Name].ExecFunc = func(c context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
			switch {
			case req.Script == orphanBatchProbeScript:
				return probeReply(req.Args[0], map[string]string{"o.0.state": "directory=yes\nreadable=yes"}), nil
			case slices.Contains(req.Command, ".credentials"):
				canceledDirs = append(canceledDirs, req.Cwd)
				cancel()
			}
			return base2(c, req)
		}
		results, err = m2.Remove(ctx, RemoveOptions{
			Hosts:       []string{host.Name},
			InstanceIDs: []string{"old-1", "cfg-1"},
			LocalOnly:   true,
		})
		if err == nil || len(results) != 2 || results[0].Err != nil || !errors.Is(results[1].Err, context.Canceled) ||
			!slices.Equal(canceledDirs, []string{orph.RunnerDir}) || promptCalls != 0 {
			t.Fatalf("cancel results=%+v err=%v dirs=%v prompts=%d", results, err, canceledDirs, promptCalls)
		}
	})
}

func TestApplyUpgrade(t *testing.T) {
	t.Run("pinned version upgrades older skips equal and warns on newer while still updating unit", func(t *testing.T) {
		older := testSpec()
		older.InstanceID, older.RunnerName, older.RunnerDir, older.Version = "older", "older", "/srv/runners/older", "2.338.2"
		equal := testSpec()
		equal.InstanceID, equal.RunnerName, equal.RunnerDir, equal.Version = "equal", "equal", "/srv/runners/equal", "2.338.2"
		newer := testSpec()
		newer.InstanceID, newer.RunnerName, newer.RunnerDir, newer.Version = "newer", "newer", "/srv/runners/newer", "2.338.2"

		host := oneHost(older)[0]
		host.Instances = []config.RunnerSpec{older, equal, newer}
		frames := map[string]string{}
		for i, spec := range host.Instances {
			f := configuredFrames(t, spec, "")
			switch spec.InstanceID {
			case "older":
				f["i.0.state"] = strings.ReplaceAll(f["i.0.state"], "version=2.338.2", "version=2.331.0")
			case "newer":
				f["i.0.state"] = strings.ReplaceAll(f["i.0.state"], "version=2.338.2", "version=2.340.0")
				f["i.0.content"] += "# stale unit comment\n"
			}
			prefix := fmt.Sprintf("i.%d.", i)
			for k, v := range f {
				frames[prefix+strings.TrimPrefix(k, "i.0.")] = v
			}
		}

		m, fakes, out, stderr := fixture(t, []config.HostSpec{host}, map[string]map[string]string{host.Name: frames})
		base := fakes[host.Name].ExecFunc
		var extractedDirs []string
		var wroteUnits []string
		fakes[host.Name].ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
			switch {
			case req.Script == checksumScript+checkCacheScript:
				return transport.ExecResult{Stdout: "hit\n"}, nil
			case req.Script == extractRunnerScript:
				extractedDirs = append(extractedDirs, req.Cwd)
			case req.Script == writeFileScript && len(req.Args) == 1:
				wroteUnits = append(wroteUnits, req.Args[0])
			}
			return base(ctx, req)
		}

		report, err := m.Apply(t.Context(), ApplyOptions{Upgrade: true, Diff: true})
		if err != nil || len(report.Summaries) != 3 {
			t.Fatalf("Apply(--upgrade) err=%v summaries=%+v stderr=%s", err, report.Summaries, stderr)
		}
		if !slices.Equal(extractedDirs, []string{older.RunnerDir}) {
			t.Fatalf("expected only older runner to be extracted, got %v", extractedDirs)
		}
		if !slices.Equal(wroteUnits, []string{newer.UnitPath()}) {
			t.Fatalf("newer runner unit change should still apply despite upgrade warning, wrote=%v", wroteUnits)
		}
		if !strings.Contains(out.String(), "upgrade runner release 2.331.0 -> 2.338.2 (x64)") ||
			!strings.Contains(out.String(), "a/equal: no changes") ||
			!strings.Contains(out.String(), "-# stale unit comment") ||
			!strings.Contains(stderr.String(), "installed version 2.340.0 is newer than target 2.338.2") {
			t.Fatalf("unexpected output:\nstdout:\n%s\nstderr:\n%s", out, stderr)
		}
	})

	t.Run("latest caches upstream metadata and isolates per-instance SHA256 policy", func(t *testing.T) {
		a := testSpec()
		a.Host, a.InstanceID, a.RunnerName, a.RunnerDir, a.Version = "h1", "a", "a", "/srv/runners/a", "latest"
		a.SHA256 = strings.Repeat("a", 64)
		b := testSpec()
		b.Host, b.InstanceID, b.RunnerName, b.RunnerDir, b.Version = "h2", "b", "b", "/srv/runners/b", "latest"
		b.SHA256 = "" // must fail when upstream has no digest and is NOT fallback

		fa := configuredFrames(t, a, "")
		fa["i.0.state"] = strings.ReplaceAll(fa["i.0.state"], "version=2.338.2", "version=2.331.0")
		fb := configuredFrames(t, b, "")
		fb["i.0.state"] = strings.ReplaceAll(fb["i.0.state"], "version=2.338.2", "version=2.331.0")

		m, fakes, _, stderr := fixture(t, append(oneHost(a), oneHost(b)...), map[string]map[string]string{"h1": fa, "h2": fb})
		var apiCalls int
		m.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			apiCalls++
			body := `{"tag_name":"v2.339.0","assets":[{"name":"actions-runner-linux-x64-2.339.0.tar.gz","browser_download_url":"https://github.test/tar"}]}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		for _, hostName := range []string{"h1", "h2"} {
			base := fakes[hostName].ExecFunc
			fakes[hostName].ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
				if req.Script == checksumScript+checkCacheScript {
					return transport.ExecResult{Stdout: ""}, nil
				}
				return base(ctx, req)
			}
		}

		// Dry-run also rejects h2's missing SHA256 policy violation during planning.
		dryReport, dryErr := m.Apply(t.Context(), ApplyOptions{Upgrade: true, DryRun: true})
		if dryErr == nil || apiCalls != 1 || len(dryReport.Summaries) != 2 ||
			dryReport.Summaries[0].Err != nil || dryReport.Summaries[1].Err == nil ||
			!strings.Contains(dryReport.Summaries[1].Err.Error(), "has no SHA256") {
			t.Fatalf("dry-run apiCalls=%d err=%v summaries=%+v", apiCalls, dryErr, dryReport.Summaries)
		}

		apiCalls = 0
		report, err := m.Apply(t.Context(), ApplyOptions{Upgrade: true})
		if err == nil || apiCalls != 1 || len(report.Summaries) != 2 ||
			report.Summaries[0].Err != nil || report.Summaries[1].Err == nil ||
			!strings.Contains(report.Summaries[1].Err.Error(), "has no SHA256") {
			t.Fatalf("apiCalls=%d err=%v summaries=%+v stderr=%s", apiCalls, err, report.Summaries, stderr)
		}
		// h2 must fail during planning BEFORE stopping its running service.
		expectTrace(t, fakes["h2"])
	})

	t.Run("latest dry-run fallback emits no premature download warning", func(t *testing.T) {
		spec := testSpec()
		spec.Version = "latest"
		frames := configuredFrames(t, spec, "")
		frames["i.0.state"] = strings.ReplaceAll(frames["i.0.state"], "version=2.338.2", "version=2.339.1")
		m, _, out, stderr := fixtureSingle(t, spec, frames)
		m.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "api.github.com" {
				return &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden", Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": {"https://github.com/actions/runner/releases/tag/v2.339.1"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})}
		if _, err := m.Apply(t.Context(), ApplyOptions{Upgrade: true, DryRun: true}); err != nil {
			t.Fatalf("err=%v stderr=%s", err, stderr)
		}
		if stderr.Len() != 0 || !strings.Contains(out.String(), "no changes") {
			t.Fatalf("expected clean no changes without fallback warning: out=%q stderr=%q", out, stderr)
		}
	})

	t.Run("failed latest lookup is cached across instances", func(t *testing.T) {
		a := testSpec()
		a.Host, a.InstanceID, a.Version = "h1", "a", "latest"
		b := testSpec()
		b.Host, b.InstanceID, b.Version = "h2", "b", "latest"
		m, _, _, _ := fixture(t, append(oneHost(a), oneHost(b)...), map[string]map[string]string{
			"h1": configuredFrames(t, a, ""),
			"h2": configuredFrames(t, b, ""),
		})
		var apiCalls int
		m.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "api.github.com" {
				apiCalls++
			}
			return nil, errors.New("offline")
		})}
		report, err := m.Apply(t.Context(), ApplyOptions{Upgrade: true, DryRun: true})
		if err == nil || apiCalls != 1 || len(report.Summaries) != 2 || report.Summaries[0].Err == nil || report.Summaries[1].Err == nil {
			t.Fatalf("expected 1 cached failed API call: apiCalls=%d err=%v summaries=%+v", apiCalls, err, report.Summaries)
		}
	})

	t.Run("missing installed version fails before network call", func(t *testing.T) {
		spec := testSpec()
		spec.Version = "latest"
		frames := configuredFrames(t, spec, "")
		frames["i.0.state"] = strings.ReplaceAll(frames["i.0.state"], "version=2.338.2", "version=")
		m, _, _, stderr := fixtureSingle(t, spec, frames)
		m.HTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("missing installed version should fail before contacting GitHub Releases API")
			return nil, errors.New("unexpected network call")
		})}
		if _, err := m.Apply(t.Context(), ApplyOptions{Upgrade: true}); err == nil || !strings.Contains(stderr.String(), "cannot determine installed runner version") {
			t.Fatalf("expected missing version error: err=%v stderr=%s", err, stderr)
		}
	})

	t.Run("upgrade with tarball upgrades older skips equal and newer and rejects bad filename or version mismatch", func(t *testing.T) {
		dir := t.TempDir()
		badTar := filepath.Join(dir, "custom.tar.gz")
		goodTar := filepath.Join(dir, "actions-runner-linux-x64-2.339.0.tar.gz")
		if err := os.WriteFile(badTar, []byte("pkg"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(goodTar, []byte("pkg"), 0o600); err != nil {
			t.Fatal(err)
		}

		spec := testSpec()
		spec.Version = "latest"
		frames := configuredFrames(t, spec, "")
		frames["i.0.state"] = strings.ReplaceAll(frames["i.0.state"], "version=2.338.2", "version=2.339.0")
		m, fake, out, _ := fixtureSingle(t, spec, frames)
		if _, err := m.Apply(t.Context(), ApplyOptions{Upgrade: true, Tarball: badTar}); err == nil || !strings.Contains(err.Error(), "requires filename matching") {
			t.Fatalf("bad tarball filename error = %v", err)
		}
		if len(fake.Calls()) != 0 {
			t.Fatal("bad tarball filename should fail before SSH")
		}
		if _, err := m.Apply(t.Context(), ApplyOptions{Upgrade: true, Tarball: goodTar}); err != nil || !strings.Contains(out.String(), "no changes") {
			t.Fatalf("equal tarball should be no-op: err=%v out=%q", err, out)
		}

		// Older installed version upgrades from tarball; newer warns and skips.
		older := testSpec()
		older.InstanceID, older.RunnerName, older.RunnerDir, older.Version = "older", "older", "/srv/runners/older", "latest"
		newer := testSpec()
		newer.InstanceID, newer.RunnerName, newer.RunnerDir, newer.Version = "newer", "newer", "/srv/runners/newer", "latest"
		host := oneHost(older)[0]
		host.Instances = []config.RunnerSpec{older, newer}
		mixedFrames := map[string]string{}
		for i, item := range host.Instances {
			f := configuredFrames(t, item, "")
			if item.InstanceID == "older" {
				f["i.0.state"] = strings.ReplaceAll(f["i.0.state"], "version=2.338.2", "version=2.331.0")
			} else {
				f["i.0.state"] = strings.ReplaceAll(f["i.0.state"], "version=2.338.2", "version=2.340.0")
			}
			for k, v := range f {
				mixedFrames[fmt.Sprintf("i.%d.%s", i, strings.TrimPrefix(k, "i.0."))] = v
			}
		}
		mMixed, fakesMixed, outMixed, errMixed := fixture(t, []config.HostSpec{host}, map[string]map[string]string{host.Name: mixedFrames})
		baseMixed := fakesMixed[host.Name].ExecFunc
		var extracted []string
		fakesMixed[host.Name].ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
			switch req.Script {
			case checksumScript + checkCacheScript:
				return transport.ExecResult{Stdout: "hit\n"}, nil
			case extractRunnerScript:
				extracted = append(extracted, req.Cwd)
			}
			return baseMixed(ctx, req)
		}
		if _, err := mMixed.Apply(t.Context(), ApplyOptions{Upgrade: true, Tarball: goodTar}); err != nil {
			t.Fatalf("tarball upgrade err=%v stderr=%s", err, errMixed)
		}
		if !slices.Equal(extracted, []string{older.RunnerDir}) ||
			!strings.Contains(outMixed.String(), "upgrade from "+goodTar+" (2.331.0 -> 2.339.0)") ||
			!strings.Contains(errMixed.String(), "installed version 2.340.0 is newer than target 2.339.0") {
			t.Fatalf("extracted=%v out=%q stderr=%q", extracted, outMixed, errMixed)
		}

		spec.Version = "2.338.2"
		m2, _, _, _ := fixtureSingle(t, spec, frames)
		if _, err := m2.Apply(t.Context(), ApplyOptions{Upgrade: true, Tarball: goodTar}); err == nil || !strings.Contains(err.Error(), "differs from configured version") {
			t.Fatalf("mismatched pinned tarball error = %v", err)
		}
	})

	t.Run("upgrade respects state gates, fresh install, planning busy, and hides diff on failure", func(t *testing.T) {
		// Uninstalled runner installs cleanly with --upgrade without complaining about missing InstalledVersion.
		fresh := testSpec()
		mFresh, _, outFresh, errFresh := fixtureSingle(t, fresh, map[string]string{"i.0.state": "", "i.0.unit": ""})
		if _, err := mFresh.Apply(t.Context(), ApplyOptions{Upgrade: true, DryRun: true}); err != nil ||
			!strings.Contains(outFresh.String(), "verify cache or acquire runner release 2.338.2 (x64)") {
			t.Fatalf("fresh --upgrade err=%v out=%q stderr=%q", err, outFresh, errFresh)
		}

		// Drifted runner returns drift warning without upgrading.
		drifted := testSpec()
		driftedFrames := configuredFrames(t, drifted, "")
		driftedFrames["i.0.state"] = strings.ReplaceAll(driftedFrames["i.0.state"], "version=2.338.2", "version=2.331.0")
		driftedFrames["i.0.runner"] = strings.ReplaceAll(driftedFrames["i.0.runner"], `"_work"`, `"other_work"`)
		mDrifted, _, outDrifted, errDrifted := fixtureSingle(t, drifted, driftedFrames)
		if _, err := mDrifted.Apply(t.Context(), ApplyOptions{Upgrade: true, DryRun: true}); err != nil ||
			outDrifted.Len() != 0 || !strings.Contains(errDrifted.String(), "warning: configuration drift") {
			t.Fatalf("drifted --upgrade err=%v out=%q stderr=%q", err, outDrifted, errDrifted)
		}

		// Conflict and broken states fail without --reconfigure.
		for _, state := range []string{"conflict", "broken"} {
			spec := testSpec()
			f := configuredFrames(t, spec, "")
			f["i.0.state"] = strings.ReplaceAll(f["i.0.state"], "version=2.338.2", "version=2.331.0")
			if state == "conflict" {
				f["i.0.runner"] = strings.ReplaceAll(f["i.0.runner"], spec.RunnerName, "other-name")
			} else {
				f["i.0.state"] = strings.ReplaceAll(f["i.0.state"], ".credentials=yes\n", "")
			}
			mState, _, _, errState := fixtureSingle(t, spec, f)
			if _, err := mState.Apply(t.Context(), ApplyOptions{Upgrade: true, DryRun: true}); err == nil ||
				!strings.Contains(errState.String(), "configuration is "+state) {
				t.Fatalf("%s --upgrade err=%v stderr=%q", state, err, errState)
			}
		}

		// installed > target + busy at planning emits both warnings and clears diff.
		busySpec := testSpec()
		busyFrames := configuredFrames(t, busySpec, "busy=yes\n")
		busyFrames["i.0.state"] = strings.ReplaceAll(busyFrames["i.0.state"], "version=2.338.2", "version=2.340.0")
		busyFrames["i.0.content"] += "# changed\n"
		mBusy, _, outBusy, errBusy := fixtureSingle(t, busySpec, busyFrames)
		if _, err := mBusy.Apply(t.Context(), ApplyOptions{Upgrade: true, Diff: true}); err != nil ||
			outBusy.Len() != 0 ||
			!strings.Contains(errBusy.String(), "installed version 2.340.0 is newer than target 2.338.2") ||
			!strings.Contains(errBusy.String(), "warning: runner is busy; skipping unit update") {
			t.Fatalf("planning busy err=%v out=%q stderr=%q", err, outBusy, errBusy)
		}

		// Execution failure with --diff keeps stdout empty (never leaks diff).
		failSpec := testSpec()
		failFrames := configuredFrames(t, failSpec, "")
		failFrames["i.0.content"] += "# changed\n"
		mFail, fakeFail, outFail, errFail := fixtureSingle(t, failSpec, failFrames)
		baseFail := fakeFail.ExecFunc
		fakeFail.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
			if req.Script == writeFileScript {
				return transport.ExecResult{}, errors.New("disk full")
			}
			return baseFail(ctx, req)
		}
		if _, err := mFail.Apply(t.Context(), ApplyOptions{Diff: true}); err == nil || outFail.Len() != 0 || !strings.Contains(errFail.String(), "disk full") {
			t.Fatalf("failed apply with --diff should keep stdout empty: err=%v out=%q stderr=%q", err, outFail, errFail)
		}
	})

	t.Run("mid-apply busy skip clears diff and preserves upgrade warning", func(t *testing.T) {
		spec := testSpec()
		spec.Version = "2.338.2"
		spec.Path = "/opt/bin:/usr/bin"
		frames := configuredFrames(t, spec, "")
		frames["i.0.state"] = strings.ReplaceAll(frames["i.0.state"], "version=2.338.2", "version=2.340.0")
		frames["i.0.dotpath"] = "/usr/bin\n"
		m, fake, out, stderr := fixtureSingle(t, spec, frames)
		base := fake.ExecFunc
		fake.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
			if req.Script == checkWorkerScript {
				return transport.ExecResult{Stdout: "busy\n"}, nil
			}
			return base(ctx, req)
		}
		if _, err := m.Apply(t.Context(), ApplyOptions{Upgrade: true, Diff: true}); err != nil {
			t.Fatalf("err=%v stderr=%s", err, stderr)
		}
		if out.Len() != 0 {
			t.Fatalf("busy skip should not print unapplied diff to stdout:\n%s", out)
		}
		if !strings.Contains(stderr.String(), "installed version 2.340.0 is newer than target 2.338.2") ||
			!strings.Contains(stderr.String(), "warning: runner is busy; skipping unit update") {
			t.Fatalf("expected both warnings on stderr:\n%s", stderr)
		}
	})

	t.Run("create-users refreshes diff with resolved group", func(t *testing.T) {
		spec := testSpec()
		spec.Group = ""
		m, fake, out, stderr := fixtureSingle(t, spec, map[string]string{"i.0.state": "", "i.0.unit": ""})
		m.TokenOptions.Stdin = strings.NewReader("reg-token\n")
		base := fake.ExecFunc
		created := false
		fake.ExecFunc = func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
			switch req.Script {
			case resolveUserScript:
				if !created {
					return transport.ExecResult{Stdout: "missing\n"}, nil
				}
				return transport.ExecResult{Stdout: "group=runners\n"}, nil
			case createUserScript:
				created = true
				return transport.ExecResult{}, nil
			case checksumScript + checkCacheScript:
				return transport.ExecResult{Stdout: "hit\n"}, nil
			}
			return base(ctx, req)
		}
		if _, err := m.Apply(t.Context(), ApplyOptions{CreateUsers: true, Diff: true, TokenStdin: true}); err != nil {
			t.Fatalf("err=%v stderr=%s", err, stderr)
		}
		if !strings.Contains(out.String(), "+Group=runners\n") {
			t.Fatalf("expected refreshed diff with resolved group:\n%s", out)
		}
	})
}

package runner

import (
	"strings"
	"testing"
)

func TestUnifiedDiff(t *testing.T) {
	t.Run("identical returns empty", func(t *testing.T) {
		if got := unifiedDiff("a/f", "b/f", "a\nb\n", "a\nb\n"); got != "" {
			t.Fatalf("expected empty diff, got:\n%s", got)
		}
	})

	t.Run("create from dev null", func(t *testing.T) {
		got := unifiedDiff("/dev/null", "b/etc/systemd/system/runpiper-a.service", "", "[Unit]\nDescription=test\n")
		want := "--- /dev/null\n+++ b/etc/systemd/system/runpiper-a.service\n@@ -0,0 +1,2 @@\n+[Unit]\n+Description=test\n"
		if got != want {
			t.Fatalf("create diff:\ngot:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("modify with context hunks", func(t *testing.T) {
		oldText := "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n"
		newText := "1\n2\n3\n4\n5\n6\n7\n8\n9-new\n10\n"
		got := unifiedDiff("a/file", "b/file", oldText, newText)
		want := "--- a/file\n+++ b/file\n@@ -6,5 +6,5 @@\n 6\n 7\n 8\n-9\n+9-new\n 10\n"
		if got != want {
			t.Fatalf("context diff:\ngot:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("trailing newline difference is detected", func(t *testing.T) {
		got := unifiedDiff("a/.path", "b/.path", "/usr/bin:/bin", "/usr/bin:/bin\n")
		want := "--- a/.path\n+++ b/.path\n@@ -1,1 +1,1 @@\n-/usr/bin:/bin\n\\ No newline at end of file\n+/usr/bin:/bin\n"
		if got != want {
			t.Fatalf("newline diff:\ngot:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("sanitizes ANSI escapes C1 controls and invalid UTF-8", func(t *testing.T) {
		malicious := "/usr/bin:\x1b]52;c;payload\x07\x1b[31m\r\xc2\x9b2J\xff\n"
		got := unifiedDiff("a/.path", "b/.path", malicious, "/usr/bin\n")
		for _, forbidden := range []string{"\x1b", "\x07", "\r", "\u009b", "\xff"} {
			if strings.Contains(got, forbidden) {
				t.Fatalf("diff leaked unsanitized sequence %q:\n%q", forbidden, got)
			}
		}
		if !strings.Contains(got, `\x1b]52;c;payload\x07\x1b[31m\x0d\u009b2J\xff`) {
			t.Fatalf("unexpected sanitized rendering:\n%s", got)
		}
	})

	t.Run("large line count fallback bounds work", func(t *testing.T) {
		oldText := strings.Repeat("a\n", maxDiffLines+5)
		newText := strings.Repeat("b\n", 2)
		got := unifiedDiff("a/big", "b/big", oldText, newText)
		if !strings.Contains(got, "@@ -1,2005 +1,2 @@\n") {
			t.Fatalf("unexpected fallback header:\n%s", got[:min(len(got), 200)])
		}
	})

	t.Run("whole file deletion and multi-hunk merge boundary", func(t *testing.T) {
		del := unifiedDiff("a/old", "/dev/null", "x\ny\n", "")
		if want := "--- a/old\n+++ /dev/null\n@@ -1,2 +0,0 @@\n-x\n-y\n"; del != want {
			t.Fatalf("delete diff:\ngot:\n%s\nwant:\n%s", del, want)
		}

		// Gap of 6 equal lines (== 2*diffContextLines) merges into 1 hunk.
		base := []string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11"}
		mergedNew := append([]string(nil), base...)
		mergedNew[1] = "2-new"
		mergedNew[8] = "9-new"
		merged := unifiedDiff("a/f", "b/f", strings.Join(base, "\n")+"\n", strings.Join(mergedNew, "\n")+"\n")
		if strings.Count(merged, "@@ ") != 1 {
			t.Fatalf("expected 1 merged hunk for gap=6, got:\n%s", merged)
		}

		// Gap of 7 equal lines (> 2*diffContextLines) splits into 2 hunks.
		splitBase := append(append([]string(nil), base...), "12")
		splitNew := append([]string(nil), splitBase...)
		splitNew[1] = "2-new"
		splitNew[9] = "10-new"
		split := unifiedDiff("a/f", "b/f", strings.Join(splitBase, "\n")+"\n", strings.Join(splitNew, "\n")+"\n")
		if strings.Count(split, "@@ ") != 2 {
			t.Fatalf("expected 2 separate hunks for gap=7, got:\n%s", split)
		}
	})
}

func TestBuildPlanDiffSecurityAndEdgeCases(t *testing.T) {
	spec := testSpec()
	spec.Path = "/usr/local/bin:/usr/bin"
	unit := testUnit(t, spec)

	t.Run("dot env legacy content is strictly redacted without leaking length", func(t *testing.T) {
		probe := InstanceProbe{
			Spec:           spec,
			DotEnvOK:       true,
			DotEnvContent:  "SECRET_PROXY=http://user:supersecretpassword@proxy:3128\nOTHER=1\n",
			DotEnvMode:     "644",
			DotEnvOwner:    "bot:bot",
			DotPathOK:      true,
			DotPathContent: spec.Path + "\n",
			DotPathMode:    "644",
			DotPathOwner:   "bot:bot",
			Unit:           UnitState{Exists: true, Content: unit},
		}
		plan := applyPlan{spec: spec, probe: probe, group: "bot", unit: unit, syncDotEnv: true}
		got := buildPlanDiff(plan)
		if !strings.Contains(got, "# "+spec.RunnerDir+"/.env: clear existing non-empty content (content redacted) -> empty (0644 bot:bot)\n") {
			t.Fatalf("unexpected .env diff:\n%s", got)
		}
		for _, forbidden := range []string{"SECRET_PROXY", "supersecretpassword", "OTHER", "bytes", "lines"} {
			if strings.Contains(got, forbidden) {
				t.Fatalf(".env diff leaked %q:\n%s", forbidden, got)
			}
		}
	})

	t.Run("reconfigure matching files show rewrite note instead of bogus mode change", func(t *testing.T) {
		probe := InstanceProbe{
			Spec:           spec,
			DotEnvOK:       true,
			DotEnvContent:  "",
			DotEnvMode:     "644",
			DotEnvOwner:    "bot:bot",
			DotPathOK:      true,
			DotPathContent: spec.Path + "\n",
			DotPathMode:    "644",
			DotPathOwner:   "bot:bot",
			Unit:           UnitState{Exists: true, Content: unit},
		}
		plan := applyPlan{spec: spec, probe: probe, group: "bot", unit: unit, register: true, syncDotEnv: true, syncDotPath: true}
		got := buildPlanDiff(plan)
		if !strings.Contains(got, "rewrite empty regular file after registration (0644 bot:bot)") ||
			!strings.Contains(got, "rewrite after registration (0644 bot:bot)") ||
			strings.Contains(got, "644 -> 644") || strings.Contains(got, "bot:bot -> bot:bot") {
			t.Fatalf("unexpected reconfigure diff:\n%s", got)
		}
	})

	t.Run("binary or oversized dot path omits raw diff", func(t *testing.T) {
		for name, content := range map[string]string{
			"binary":    "/usr/bin\x00evil\n",
			"oversized": strings.Repeat("x", maxDiffBytes+1),
		} {
			t.Run(name, func(t *testing.T) {
				probe := InstanceProbe{
					Spec:           spec,
					DotPathOK:      true,
					DotPathContent: content,
					DotPathMode:    "644",
					DotPathOwner:   "bot:bot",
					Unit:           UnitState{Exists: true, Content: unit},
				}
				plan := applyPlan{spec: spec, probe: probe, group: "bot", unit: unit, syncDotPath: true}
				got := buildPlanDiff(plan)
				if !strings.Contains(got, "binary or oversized content; diff omitted") {
					t.Fatalf("expected binary/oversized guard, got:\n%s", got)
				}
			})
		}
	})

	t.Run("unit diff strips leading slash and handles pending restart note", func(t *testing.T) {
		probe := InstanceProbe{
			Spec: spec,
			Unit: UnitState{Exists: true, Content: unit, PendingRestart: true},
		}
		plan := applyPlan{spec: spec, probe: probe, group: "bot", unit: unit}
		got := buildPlanDiff(plan)
		if !strings.Contains(got, "daemon-reload / pending restart recovery") {
			t.Fatalf("expected recovery note, got:\n%s", got)
		}

		plan.probe.Unit.Content = strings.Replace(unit, "TimeoutStopSec=5min", "TimeoutStopSec=2min", 1)
		got = buildPlanDiff(plan)
		if !strings.Contains(got, "--- a/etc/systemd/system/"+spec.UnitName()+"\n+++ b/etc/systemd/system/"+spec.UnitName()+"\n") ||
			strings.Contains(got, "a//etc") || !strings.Contains(got, "-TimeoutStopSec=2min\n+TimeoutStopSec=5min\n") {
			t.Fatalf("unexpected unit diff:\n%s", got)
		}
	})

	t.Run("dot env and dot path metadata-only and create/replace diffs", func(t *testing.T) {
		metaProbe := InstanceProbe{
			Spec:           spec,
			DotEnvOK:       true,
			DotEnvContent:  "",
			DotEnvMode:     "600",
			DotEnvOwner:    "bot:wrong",
			DotPathOK:      true,
			DotPathContent: spec.Path + "\n",
			DotPathMode:    "600",
			DotPathOwner:   "bot:bot",
			Unit:           UnitState{Exists: true, Content: unit},
		}
		metaPlan := applyPlan{spec: spec, probe: metaProbe, group: "bot", unit: unit, syncDotEnv: true, syncDotPath: true}
		got := buildPlanDiff(metaPlan)
		if !strings.Contains(got, "# "+spec.RunnerDir+"/.env: mode 600 -> 644, owner bot:wrong -> bot:bot\n") ||
			!strings.Contains(got, "# "+spec.RunnerDir+"/.path: mode 600 -> 644\n") ||
			strings.Contains(got, "owner bot:bot -> bot:bot") {
			t.Fatalf("unexpected metadata-only diff:\n%s", got)
		}

		missingProbe := InstanceProbe{
			Spec: spec,
			Unit: UnitState{Exists: true, Content: unit},
		}
		missingPlan := applyPlan{spec: spec, probe: missingProbe, group: "bot", unit: unit, syncDotEnv: true, syncDotPath: true}
		got = buildPlanDiff(missingPlan)
		if !strings.Contains(got, "# "+spec.RunnerDir+"/.env: create/replace empty regular file (0644 bot:bot)\n") ||
			!strings.Contains(got, "# "+spec.RunnerDir+"/.path: create/replace managed file (0644 bot:bot)\n") ||
			!strings.Contains(got, "--- /dev/null\n+++ b/"+trimLeadingSlash(spec.RunnerDir)+"/.path\n") {
			t.Fatalf("unexpected missing/non-regular diff:\n%s", got)
		}
	})
}

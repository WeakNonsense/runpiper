package systemd

import (
	"slices"
	"strings"
	"testing"

	"github.com/WeakNonsense/runpiper/internal/config"
)

func TestRenderUnitUnsetEnv(t *testing.T) {
	spec := config.RunnerSpec{
		InstanceID: "env", RunnerDir: "/srv/runners/env", User: "bot",
		Env: map[string]string{"EMPTY": ""}, UnsetEnv: []string{"Z_LAST", "A_FIRST", "Z_LAST"},
		Systemd: config.SystemdSpec{EnvironmentFile: "/etc/runpiper/env"},
	}
	unit, err := RenderUnit(spec, "bot")
	want := "EnvironmentFile=/etc/runpiper/env\nEnvironment=\"EMPTY=\"\nUnsetEnvironment=A_FIRST\nUnsetEnvironment=Z_LAST\n\n"
	if err != nil || !strings.Contains(unit, want) || !slices.Equal(spec.UnsetEnv, []string{"Z_LAST", "A_FIRST", "Z_LAST"}) {
		t.Fatalf("unit=%q, unset=%q, err=%v", unit, spec.UnsetEnv, err)
	}
	for _, key := range []string{"", "invalid-key", "KEY=value", "KEY\nUser=root", "A B"} {
		spec.UnsetEnv = []string{key}
		if _, err := RenderUnit(spec, "bot"); err == nil {
			t.Errorf("accepted invalid unset key %q", key)
		}
	}
}

func TestRenderUnit(t *testing.T) {
	spec := config.RunnerSpec{
		InstanceID: "infra-01", RunnerDir: "/mnt/runner/infra-01", User: "bot",
		Target: "DevOrg", RunnerName: `linux"runner 100%\name`,
		Env: map[string]string{"Z_LAST": "plain", "A_FIRST": `a b"q"\%i`},
		Systemd: config.SystemdSpec{
			TimeoutStopSec: "2min", MemoryMax: "16G", CPUQuota: "400%", TasksMax: "4096",
			LimitNOFILE: new(65536), Nice: new(0), EnvironmentFile: "/etc/runpiper/common.env",
		},
	}
	want := `# Managed by runpiper
# instance_id=infra-01
# runner_dir=/mnt/runner/infra-01
# user=bot
[Unit]
Description=GitHub Actions Runner (infra-01: DevOrg / linux"runner 100%%\name)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=/mnt/runner/infra-01/runsvc.sh
User=bot
Group=runner
WorkingDirectory=/mnt/runner/infra-01
KillMode=process
KillSignal=SIGTERM
TimeoutStopSec=2min
Restart=on-failure
RestartSec=10s
MemoryMax=16G
CPUQuota=400%
TasksMax=4096
LimitNOFILE=65536
Nice=0
EnvironmentFile=/etc/runpiper/common.env
Environment="A_FIRST=a b\"q\"\\%%i"
Environment="Z_LAST=plain"

[Install]
WantedBy=multi-user.target
`
	content, err := RenderUnit(spec, "runner")
	if err != nil || content != want {
		t.Fatalf("RenderUnit = %v\n%s\nwant:\n%s", err, content, want)
	}
	got, managed, err := ParseManagedHeader(content)
	if want := (UnitMetadata{InstanceID: spec.InstanceID, RunnerDir: spec.RunnerDir, User: spec.User}); got != want || !managed || err != nil {
		t.Fatalf("rendered header = %+v, %t, %v; want %+v", got, managed, err, want)
	}
}

func TestRenderUnitWithoutOptionalDirectives(t *testing.T) {
	spec := config.RunnerSpec{InstanceID: "runner", RunnerDir: "/mnt/runner/runner", User: "bot"}
	content, err := RenderUnit(spec, "bot")
	if err != nil {
		t.Fatal(err)
	}
	for _, directive := range []string{
		"MemoryMax=", "CPUQuota=", "TasksMax=", "LimitNOFILE=", "Nice=", "EnvironmentFile=", "Environment=",
	} {
		if strings.Contains(content, directive) {
			t.Errorf("rendered unconfigured directive %s", directive)
		}
	}
	if !strings.Contains(content, "\nTimeoutStopSec=5min\n") {
		t.Errorf("missing default TimeoutStopSec in %q", content)
	}
	if _, err := RenderUnit(spec, ""); err == nil {
		t.Fatal("accepted an unresolved group")
	}
	spec.Env = map[string]string{"BROKEN": "value\nUser=root"}
	if _, err := RenderUnit(spec, "bot"); err == nil {
		t.Fatal("accepted a multiline environment value")
	}
	if got := PendingMarkerPath(spec.InstanceID); got != "/run/runpiper/runner.pending" {
		t.Errorf("PendingMarkerPath = %q", got)
	}
	if UnitPrefix+"runner.service" != spec.UnitName() || SystemdDir+"/runpiper-runner.service" != spec.UnitPath() {
		t.Fatal("systemd unit prefixes differ from config")
	}
}

func TestRenderUnitPathBackslashes(t *testing.T) {
	spec := config.RunnerSpec{
		InstanceID: "runner", RunnerDir: `/mnt/runner/with\slash\`, User: "bot",
		Systemd: config.SystemdSpec{EnvironmentFile: `/etc/runpiper/site\env\`},
	}
	content, err := RenderUnit(spec, "bot")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		`ExecStart=/mnt/runner/with\\slash\\/runsvc.sh`,
		`WorkingDirectory=/mnt/runner/with\slash\` + " ",
		`EnvironmentFile=/etc/runpiper/site\env\` + " ",
	} {
		if !strings.Contains(content, line+"\n") {
			t.Errorf("rendered unit is missing line %q", line)
		}
	}
}

func TestRenderUnitLiteralDollarSigns(t *testing.T) {
	spec := config.RunnerSpec{
		InstanceID: "runner", RunnerDir: `/mnt/runner/${SITE}/$agent$$`, User: "bot",
		Env:     map[string]string{"LITERAL": `${SITE} $agent $$`},
		Systemd: config.SystemdSpec{EnvironmentFile: `/etc/runpiper/$site.env`},
	}
	content, err := RenderUnit(spec, "bot")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		`ExecStart=@/mnt/runner/${SITE}/$agent$$/runsvc.sh /mnt/runner/$${SITE}/$$agent$$$$/runsvc.sh`,
		`WorkingDirectory=/mnt/runner/${SITE}/$agent$$`,
		`EnvironmentFile=/etc/runpiper/$site.env`,
		`Environment="LITERAL=${SITE} $agent $$"`,
	} {
		if !strings.Contains(content, "\n"+line+"\n") {
			t.Errorf("rendered unit is missing line %q", line)
		}
	}
}

func TestParseManagedHeader(t *testing.T) {
	const header = "# Managed by runpiper\n# instance_id=infra-01\n# runner_dir=/mnt/runner/data=infra-01\n# user=bot\n"
	want := UnitMetadata{InstanceID: "infra-01", RunnerDir: "/mnt/runner/data=infra-01", User: "bot"}
	for _, tc := range []struct {
		name    string
		content string
		managed bool
		invalid bool
	}{
		{"valid", header + "[Unit]\n", true, false},
		{"CRLF", strings.ReplaceAll(header, "\n", "\r\n"), true, false},
		{"empty", "", false, false},
		{"unmanaged", "[Unit]\n" + header, false, false},
		{"marker prefix", strings.Replace(header, ManagedHeader, ManagedHeader+" manually", 1), false, false},
		{"missing", strings.Replace(header, "# user=bot\n", "", 1), true, true},
		{"missing before section", strings.Replace(header, "# user=bot", "[Unit]\n# user=bot", 1), true, true},
		{"empty field", strings.Replace(header, "# user=bot", "# user= ", 1), true, true},
		{"duplicate", header + "# user=bot\n", true, true},
		{"relative directory", strings.Replace(header, "/mnt/runner/data=infra-01", "./runner", 1), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, managed, err := ParseManagedHeader(tc.content)
			if managed != tc.managed || (err != nil) != tc.invalid {
				t.Fatalf("ParseManagedHeader = %+v, %t, %v", got, managed, err)
			}
			if managed && err == nil && got != want {
				t.Errorf("metadata = %+v; want %+v", got, want)
			}
		})
	}
}

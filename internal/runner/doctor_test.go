package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/WeakNonsense/runpiper/internal/config"
	"github.com/WeakNonsense/runpiper/internal/transport"
)

func doctorTestShells(t *testing.T, names ...string) []string {
	t.Helper()
	var shells []string
	for _, name := range names {
		if shell, err := exec.LookPath(name); err == nil {
			shells = append(shells, shell)
		}
	}
	if len(shells) == 0 {
		t.Skipf("requires one of %v", names)
	}
	return shells
}

func doctorTestCommand(ctx context.Context, shell, script string, args []string) *exec.Cmd {
	if filepath.Base(shell) == "zsh" {
		// zsh still reserves "end" in sh mode, and the shared frame helper uses it.
		flags := []string{"--emulate", "sh", "-c", `disable -r end; script=$1; shift; eval "$script"`, "--", script}
		return exec.CommandContext(ctx, shell, append(flags, args...)...)
	}
	return exec.CommandContext(ctx, shell, append([]string{"-c", script, "--"}, args...)...)
}

func TestParseByteSize(t *testing.T) {
	for input, want := range map[string]uint64{
		"0": 0, " 500MiB ": 500 << 20, "1.5GiB": 3 << 29, "2G": 2 << 30,
		"2GB": 2_000_000_000, "1000B": 1000, "1000": 1000, "1ki": 1024, "1kb": 1000,
		"1m": 1 << 20, "1mb": 1_000_000, "0.5gIb": 1 << 29, "1Ti": 1 << 40,
		"1tb": 1_000_000_000_000, "18446744073709551615B": ^uint64(0), "1.9B": 1,
	} {
		got, err := ParseByteSize(input)
		if err != nil || got != want {
			t.Errorf("ParseByteSize(%q) = %d, %v; want %d", input, got, err, want)
		}
	}
	for _, input := range []string{
		"", "-1", "-0", "+1G", "1EB", "1e3", "2e-2GiB", "NaN", "Inf", "0x20", ".5G", "1.G", "1.5",
		"1 GiB", "18446744073709551616", "18446744073709551615.1B", "16777216TiB",
	} {
		if _, err := ParseByteSize(input); err == nil {
			t.Errorf("ParseByteSize(%q) succeeded", input)
		}
	}
}

func doctorTestOutput(nonce string, sections map[string][]string) string {
	var out strings.Builder
	for name, fields := range sections {
		fmt.Fprintf(&out, "---RP-%s-BEGIN %s---\n", nonce, name)
		for _, field := range fields {
			out.WriteString(field)
			out.WriteByte(0)
		}
		fmt.Fprintf(&out, "\n---RP-%s-END %s---\n", nonce, name)
	}
	fmt.Fprintf(&out, "---RP-%s-BEGIN done---\n\n---RP-%s-END done---\n", nonce, nonce)
	return out.String()
}

func doctorTestCheck(t *testing.T, checks []DoctorCheck, id string, status CheckStatus, fragments ...string) DoctorCheck {
	t.Helper()
	for _, c := range checks {
		if c.ID != id {
			continue
		}
		if c.Status != status {
			t.Errorf("check %s = %+v, want %s", id, c, status)
		}
		for _, fragment := range fragments {
			if !strings.Contains(c.Summary+" "+c.Detail+" "+c.Hint, fragment) {
				t.Errorf("check %s = %+v, missing %q", id, c, fragment)
			}
		}
		return c
	}
	t.Fatalf("missing %s in %+v", id, checks)
	return DoctorCheck{}
}

func TestDoctorNonRootKeepsAllDimensions(t *testing.T) {
	for _, sudo := range []bool{false, true} {
		spec := config.RunnerSpec{
			InstanceID: "selected", User: "missing", Group: "nonexistent", Arch: "x64",
			PlatformHost: "ghes.example", RunnerDir: "/srv/base/runner",
		}
		host := config.HostSpec{Name: "east", Sudo: sudo, BaseDir: "/srv/base", Instances: []config.RunnerSpec{spec}}
		fake := &transport.FakeTransport{
			Name:         host.Name,
			Capabilities: transport.HostCapabilities{OS: "Linux", Arch: "arm64", RemoteUID: 1000, RemoteUser: "deploy"},
			ExecFunc: func(_ context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
				return transport.ExecResult{Stdout: doctorTestOutput(req.Args[0], map[string][]string{
					"sys":   {"", "curl, realpath -e", "no", "file", "su", "no", "restorecon missing"},
					"users": {"", "", "missing"},
					"paths": {"inaccessible", "/srv/base", "", "", "", "inaccessible", "/srv/base", "", "", ""},
					"units": {"ok", spec.UnitName(), "unreadable", "", ""},
				})}, nil
			},
		}
		m := Manager{TransportFactory: func(config.HostSpec) (transport.Transport, error) { return fake, nil }}
		report := m.Doctor(t.Context(), []config.HostSpec{host}, nil, DoctorOptions{})
		got := report.Hosts[0]
		if got.Error != "" || got.RemoteUID == nil || *got.RemoteUID != 1000 || got.CanSudo == nil || *got.CanSudo {
			t.Fatalf("unexpected host result %+v", got)
		}
		calls := fake.Calls()
		if len(calls) != 2 || calls[0].Method != "PreflightExec" || calls[0].RequirePrivilege || !calls[0].PreferRoot || calls[1].Method != "Close" {
			t.Fatalf("unexpected calls %+v", calls)
		}
		wantHint := "sudo: true"
		if sudo {
			wantHint = "/etc/sudoers.d/"
		}
		doctorTestCheck(t, got.Checks, "transport.privilege", CheckFail, wantHint)
		doctorTestCheck(t, got.Checks, "transport.os_arch", CheckFail, "arm64", "selected (x64)")
		doctorTestCheck(t, got.Checks, "transport.systemd", CheckFail)
		doctorTestCheck(t, got.Checks, "tools.core", CheckFail, "curl", "realpath -e", "getent", "/etc/group")
		doctorTestCheck(t, got.Checks, "tools.user_switch", CheckPass, "su fallback")
		doctorTestCheck(t, got.Checks, "tools.useradd", CheckWarn, "--create-users")
		doctorTestCheck(t, got.Checks, "tools.selinux", CheckWarn, "restorecon")
		doctorTestCheck(t, got.Checks, "directories.path:/srv/base/runner", CheckWarn, "/srv/base", doctorPrivilegeHint)
		doctorTestCheck(t, got.Checks, "users.account:missing", CheckWarn, "--create-users")
		doctorTestCheck(t, got.Checks, "users.group:nonexistent", CheckFail)
		doctorTestCheck(t, got.Checks, "network.probes", CheckFail, "curl is missing")
		doctorTestCheck(t, got.Checks, "services.declared_conflict", CheckWarn, spec.UnitName())
		for _, check := range got.Checks {
			if check.Category == "network" && check.ID != "network.probes" {
				t.Errorf("missing curl produced an extra check: %+v", check)
			}
		}
	}
	checks := doctorToolChecks([]string{"", "yes", "file", "", "no", ""}, false, true)
	doctorTestCheck(t, checks, "tools.core", CheckWarn, "/etc/group")
	doctorTestCheck(t, checks, "tools.user_switch", CheckFail)
	doctorTestCheck(t, checks, "tools.useradd", CheckPass, "no runner accounts")
	for _, explicit := range []bool{false, true} {
		checks := doctorToolChecks([]string{"", "yes", "unavailable", "", "no", ""}, false, explicit)
		want := CheckWarn
		if explicit {
			want = CheckFail
		}
		doctorTestCheck(t, checks, "tools.core", want, "explicit groups cannot be verified")
	}
	checks, missing, err := (doctorPlan{users: []string{"runner", "toor"}, groups: []string{"uncertain"}}).
		checkUsers([]string{"1001", "users", "0", "root", "unavailable"}, 2)
	if err != nil || missing {
		t.Fatalf("users: %v, missing=%t", err, missing)
	}
	doctorTestCheck(t, checks, "users.account:runner", CheckPass, "users")
	doctorTestCheck(t, checks, "users.account:toor", CheckFail, "UID 0")
	doctorTestCheck(t, checks, "users.group:uncertain", CheckWarn)
}

func TestDoctorDirectoryChecks(t *testing.T) {
	for _, c := range []struct {
		state, info string
		want        CheckStatus
	}{
		{"blocked", "", CheckFail}, {"not_canonical", "", CheckFail}, {"exists", "", CheckPass},
		{"new", "no_realpath", CheckPass}, {"inaccessible", "", CheckWarn},
	} {
		p := doctorPath{target: "/srv/base/runner"}
		check := p.checkDirectory(c.state, "/srv/base", c.info)
		if check.Status != c.want || (c.state != "exists" && !strings.Contains(check.Detail, "/srv/base")) {
			t.Errorf("%s: %+v", c.state, check)
		}
	}
	for _, c := range []struct {
		opts DoctorOptions
		want CheckStatus
	}{
		{DoctorOptions{}, CheckSkip},
		{DoctorOptions{MinDiskWarn: 1 << 40}, CheckPass},
		{DoctorOptions{MinDiskWarn: 1 << 58, MinDiskFail: 1 << 40}, CheckWarn},
		{DoctorOptions{MinDiskWarn: 1 << 59, MinDiskFail: 1 << 58}, CheckFail},
	} {
		line := "//server/file share copy 9007199254740993 5000000000000000 100000000000000 33% /mnt/public share"
		got := doctorDisk("/path", line, "", c.opts)
		if got.Status != c.want || got.Target != "/mnt/public share" || !strings.Contains(got.Summary, "GiB free") {
			t.Errorf("doctorDisk(%+v) = %+v", c.opts, got)
		}
	}
	for _, c := range []struct {
		line, error string
		want        CheckStatus
	}{
		{"fs 18014398509481984 0 100 0% /", "", CheckFail},
		{"fs 100 0 18446744073709551616 0% /", "", CheckFail},
		{"", "denied:df: Permission denied", CheckWarn},
	} {
		if got := doctorDisk("/target", c.line, c.error, DoctorOptions{}); got.Status != c.want {
			t.Errorf("bad df result %+v", got)
		}
	}
	for _, c := range []struct {
		state, info string
		want        CheckStatus
	}{
		{"missing", "", CheckFail}, {"invalid", "", CheckFail}, {"inaccessible", "", CheckWarn},
		{"ok", "0 640", CheckWarn}, {"ok", "0 600", CheckPass}, {"ok", "1000 600", CheckWarn},
	} {
		if got := (doctorPath{target: "/etc/runner.env"}).checkEnvFile(c.state, "/etc", c.info); got.Status != c.want {
			t.Errorf("env file result %+v", got)
		}
	}
	p := doctorPlan{paths: []doctorPath{{kind: "dir", target: "/a"}, {kind: "dir", target: "/b"}}}
	line := "fs 4000 3000 1000 75% /mount space"
	checks, _ := p.checkPaths([]string{"exists", "/a", "", line, "", "new", "/", "", line, ""}, DoctorOptions{})
	doctorTestCheck(t, checks, "directories.disk:/mount space", CheckSkip, "/a, /b")
	if len(checks) != 3 {
		t.Fatalf("disk was not deduplicated: %+v", checks)
	}
}

func TestDoctorNetworkRules(t *testing.T) {
	for _, c := range []struct {
		kind, endpoint, exit, response, method string
		public, auth                           bool
		want                                   CheckStatus
	}{
		{"platform", "https://ghes.example", "0", "200", "head", false, false, CheckPass},
		{"platform", "https://ghes.example", "0", "401", "head", false, false, CheckPass},
		{"platform", "https://ghes.example", "23", "200", "range", false, false, CheckPass},
		{"platform", "https://ghes.example", "0", "500", "head", false, false, CheckWarn},
		{"platform", "https://ghes.example", "60", "000", "head", false, false, CheckFail},
		{"download", "https://mirror.example", "0", "401", "head", false, false, CheckWarn},
		{"download", "https://mirror.example", "0", "401", "head", false, true, CheckFail},
		{"download", "https://mirror.example", "0", "404", "head", false, false, CheckFail},
		{"download", "https://mirror.example", "0", "503", "head", false, false, CheckFail},
		{"download", "https://mirror.example", "23", "206", "range", false, true, CheckPass},
		{"download", "https://mirror.example", "23", "302", "range", false, true, CheckFail},
		{"download", "https://mirror.example", "23", "206", "head", false, true, CheckFail},
		{"releases", releasesWebBase + "latest", "0", "302\nhttps://github.com/actions/runner/releases/tag/v1.2.3", "head", true, false, CheckPass},
		{"releases", releasesWebBase + "latest", "0", "307", "head", true, false, CheckPass},
		{"releases", releasesWebBase + "latest", "0", "429", "head", true, false, CheckWarn},
		{"releases", releasesWebBase + "latest", "0", "500", "head", true, false, CheckWarn},
		{"releases", releasesWebBase + "latest", "0", "403", "head", true, false, CheckFail},
		{"releases", releasesWebBase + "latest", "0", "404", "head", false, false, CheckWarn},
		{"releases", releasesWebBase + "latest", "60", "000", "head", false, false, CheckWarn},
	} {
		probe := doctorNetwork{kind: c.kind, url: c.endpoint, public: c.public}
		got, err := probe.check([]string{c.endpoint, c.exit, c.response, "curl error", c.method}, c.auth)
		if err != nil || got.Status != c.want {
			t.Errorf("%+v: %+v, %v", c, got, err)
		}
	}

	ghes := config.RunnerSpec{InstanceID: "enterprise", User: "one", PlatformHost: "ghes.example", Arch: "auto",
		Env: map[string]string{"https_proxy": "a", "SSL_CERT_FILE": "/ca", "NODE_EXTRA_CA_CERTS": "/node", "CURL_CA_BUNDLE": ""}}
	public := ghes
	public.InstanceID, public.User, public.PlatformHost = "public", "two", "GitHub.Com"
	otherEnv := public
	otherEnv.Env = map[string]string{"https_proxy": "b", "SSL_CERT_FILE": "/ca"}
	otherEnv.UnsetEnv = []string{"HTTP_PROXY", "NO_PROXY", "IGNORED"}
	host := config.HostSpec{Instances: []config.RunnerSpec{ghes, public, otherEnv}}
	p := newDoctorPlan(host, host.Instances, false, "")
	var releases []doctorNetwork
	var caUser []string
	for _, probe := range p.network {
		if probe.kind == "releases" {
			releases = append(releases, probe)
		}
	}
	for _, path := range p.paths {
		if path.kind == "NODE_EXTRA_CA_CERTS" {
			caUser = path.users
		}
	}
	if len(p.network) != 5 || len(releases) != 2 || !releases[0].public || !releases[1].public ||
		!slices.Equal(releases[1].env.keys(), []string{"HTTP_PROXY", "NO_PROXY", "SSL_CERT_FILE", "https_proxy"}) ||
		!slices.Equal(caUser, []string{"one", "two"}) {
		t.Fatalf("unexpected network plan: %+v, %+v", p.network, p.paths)
	}
	skipped := newDoctorPlan(host, host.Instances, true, "")
	if len(skipped.network) != 0 || len(skipped.paths) != 2 {
		t.Fatalf("skip-network discarded offline CA or allowed connectivity: %+v", skipped)
	}

	for _, c := range []struct {
		kind, state, extra, info string
		want                     CheckStatus
	}{
		{"SSL_CERT_FILE", "ok", "0", "0 644", CheckPass},
		{"SSL_CERT_DIR", "ok", "", "0 775", CheckWarn},
		{"SSL_CERT_DIR", "ok", "", "1000 755", CheckWarn},
		{"CURL_CA_BUNDLE", "ok", "1001", "0 644", CheckWarn},
		{"SSL_CERT_FILE", "inaccessible", "/private", "", CheckWarn},
		{"SSL_CERT_DIR", "invalid", "", "", CheckFail},
		{"NODE_EXTRA_CA_CERTS", "ok", "", "0 640", CheckPass},
		{"NODE_EXTRA_CA_CERTS", "runner_unreadable", "runner", "0 600", CheckFail},
		{"NODE_EXTRA_CA_CERTS", "runner_unknown", "", "0 600", CheckWarn},
		{"NODE_EXTRA_CA_CERTS", "runner_unknown", "", "0 644", CheckPass},
	} {
		got := (doctorPath{kind: c.kind, target: "/ca"}).checkCA(c.state, c.extra, c.info)
		if got.Status != c.want {
			t.Errorf("%+v: %+v", c, got)
		}
	}
}

func TestDoctorAuthAndRedaction(t *testing.T) {
	const token = "Token downloadsecret"
	const proxy = "http://proxyuser:proxy%2Fsecret@proxy.example:3128"
	const mirror = "https://mirroruser:mirrorsecret@mirror.example/{arch}/{version}"
	t.Setenv("RUNNER_DOWNLOAD_TOKEN", token)
	auth, err := transport.BuildCurlAuthConfig(token)
	if err != nil {
		t.Fatal(err)
	}
	spec := config.RunnerSpec{
		InstanceID: "download", User: "runner", Arch: "auto", PlatformHost: "github.com", Version: "1.2.3",
		DownloadURL: mirror, Env: map[string]string{"https_proxy": proxy},
	}
	other := spec
	other.InstanceID, other.DownloadURL = "upstream", ""
	hosts := []config.HostSpec{
		{Name: "mirror", Instances: []config.RunnerSpec{spec}},
		{Name: "upstream", Instances: []config.RunnerSpec{other}},
		{Name: "failed", Instances: []config.RunnerSpec{spec}},
	}
	diagnostic := token + " " + auth + proxy + " proxyuser:proxy/secret proxy/secret proxy%2Fsecret mirrorsecret \x1b[31m" + strings.Repeat("界", 100)
	m := Manager{TransportFactory: func(host config.HostSpec) (transport.Transport, error) {
		f := &transport.FakeTransport{Name: host.Name, Capabilities: transport.HostCapabilities{OS: "Linux", Arch: "arm64", RemoteUser: "root", CanSudo: true}}
		f.ExecFunc = func(_ context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
			if host.Name == "upstream" {
				if req.Stdin != nil || req.Args[3] != "false" {
					t.Error("public releases host received download auth")
				}
			} else {
				if req.Stdin == nil {
					return transport.ExecResult{}, errors.New("missing auth stdin")
				}
				raw, err := io.ReadAll(req.Stdin)
				if err != nil || string(raw) != auth || req.Args[3] != "true" || strings.Contains(strings.Join(req.Args, " "), "downloadsecret") {
					t.Error("invalid auth transport")
				}
				for _, secret := range []string{token, auth, proxy, "proxyuser:proxy%2Fsecret", "proxy/secret", "mirroruser:mirrorsecret", "mirrorsecret"} {
					if !slices.Contains(req.Redact, secret) {
						t.Errorf("missing redaction entry %q", secret)
					}
				}
			}
			if host.Name == "failed" {
				return transport.ExecResult{}, &transport.ExecError{ExitCode: 255, Stderr: diagnostic, Stdout: "raw stdout"}
			}
			probeDiagnostic := diagnostic
			url := "https://mirroruser:mirrorsecret@mirror.example/arm64/1.2.3"
			if host.Name == "upstream" {
				url = releasesWebBase + "latest"
				probeDiagnostic = strings.ReplaceAll(probeDiagnostic, "mirrorsecret", "")
			}
			return transport.ExecResult{Stdout: doctorTestOutput(req.Args[0], map[string][]string{
				"sys":   {"255", "", "yes", "getent", "runuser", "yes", ""},
				"users": {"1000", "runner"}, "paths": {}, "units": {"ok"},
				"net.0": {"https://github.com", "0", "200", "", "head"},
				"net.1": {url, "60", "000", probeDiagnostic, "head"},
			})}, nil
		}
		return f, nil
	}}
	report := m.Doctor(t.Context(), hosts, nil, DoctorOptions{})
	if report.Summary.Fail != 3 || report.Summary.PreflightFailed != 1 || report.Hosts[2].RemoteUID != nil || report.Hosts[2].CanSudo != nil {
		t.Fatalf("unexpected failure counts or fields: %+v", report)
	}
	output, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"downloadsecret", "proxyuser", "proxy%2Fsecret", "proxy/secret", "mirroruser", "mirrorsecret", "raw stdout", "\x1b"} {
		if strings.Contains(string(output), leak) {
			t.Errorf("report leaked %q", leak)
		}
	}
	check := doctorTestCheck(t, report.Hosts[0].Checks, "network.download:https://[REDACTED]@mirror.example/arm64/1.2.3", CheckFail, "[REDACTED]", `\x1b`)
	if len(check.Detail) > 256 || !slices.Equal(check.AppliedEnvKeys, []string{"https_proxy"}) {
		t.Errorf("unexpected network result %+v", check)
	}
	doctorTestCheck(t, report.Hosts[2].Checks, "transport.preflight", CheckFail, "[REDACTED]", `\x1b`)
}

func TestDoctorProxyBypassNamesStayVisible(t *testing.T) {
	proxies := []string{
		"http://httpuser:httpsecret@proxy.example:3128",
		"https://httpsuser:httpssecret@proxy.example:3129",
		"socks5://socksuser:sockssecret@proxy.example:1080",
	}
	host := config.HostSpec{
		Name: "ghes.example",
		Env:  map[string]string{"no_proxy": "ghes.example", "HtTp_PrOxY": proxies[0]},
		Instances: []config.RunnerSpec{{
			InstanceID: "configured", User: "runner", Arch: "auto", PlatformHost: "ghes.example",
			Env: map[string]string{"NO_PROXY": "github.com", "https_proxy": proxies[1], "ALL_PROXY": proxies[2]},
		}},
	}
	credentials := []string{"httpuser:httpsecret", "httpsecret", "httpsuser:httpssecret", "httpssecret", "socksuser:sockssecret", "sockssecret"}
	secrets := append(slices.Clone(proxies), credentials...)
	m := Manager{TransportFactory: func(host config.HostSpec) (transport.Transport, error) {
		return &transport.FakeTransport{
			Name: host.Name, Capabilities: transport.HostCapabilities{OS: "Linux", Arch: "x64", CanSudo: true},
			ExecFunc: func(_ context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
				for _, secret := range secrets {
					if !slices.Contains(req.Redact, secret) {
						t.Errorf("missing redaction entry %q", secret)
					}
				}
				const header = "# Managed by runpiper\n# instance_id=github.com\n# runner_dir=/srv/actions/old\n# user=runner\n"
				return transport.ExecResult{Stdout: doctorTestOutput(req.Args[0], map[string][]string{
					"sys": {"255", "", "yes", "getent", "runuser", "yes", ""}, "paths": {}, "users": {"1000", "runner"},
					"units": {"ok", "runpiper-github.com.service", "readable", header, ""},
					"net.0": {"https://ghes.example", "0", "200", "", "head"},
					"net.1": {releasesWebBase + "latest", "5", "000", strings.Join(secrets, " "), "head"},
				})}, nil
			},
		}, nil
	}}
	report := m.Doctor(t.Context(), []config.HostSpec{host}, nil, DoctorOptions{
		OrphanRemove: func(host string, ids []string) string { return "remove " + strings.Join(ids, " ") + " --host " + host },
	}).Hosts[0]
	if report.Host != "ghes.example" {
		t.Errorf("host = %q", report.Host)
	}
	platform := doctorTestCheck(t, report.Checks, "network.platform:ghes.example", CheckPass)
	releases := doctorTestCheck(t, report.Checks, "network.releases:github.com", CheckWarn, "[REDACTED]")
	if platform.Target != "https://ghes.example" || releases.Target != releasesWebBase+"latest" {
		t.Errorf("unexpected probe targets: %q and %q", platform.Target, releases.Target)
	}
	orphan := doctorTestCheck(t, report.Checks, "services.orphans", CheckWarn, "runpiper-github.com.service")
	if orphan.Hint != "remove github.com --host ghes.example" {
		t.Errorf("orphan removal hint = %q", orphan.Hint)
	}
	output, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range secrets {
		if strings.Contains(string(output), secret) {
			t.Errorf("report leaked %q", secret)
		}
	}
}

func TestDoctorExitError(t *testing.T) {
	for stderr, want := range map[string]string{
		" \n\t":      "remote command exited with status 17",
		" denied \n": "remote command exited with status 17: denied",
	} {
		if got := doctorExitError(17, stderr).Error(); got != want {
			t.Errorf("doctorExitError(17, %q) = %q, want %q", stderr, got, want)
		}
	}
}

func TestDoctorTopologyOrderAndMissingFrame(t *testing.T) {
	reached := make(chan string, 2)
	release := make(chan struct{})
	m := Manager{TransportFactory: func(host config.HostSpec) (transport.Transport, error) {
		return &transport.FakeTransport{
			Name: host.Name, Capabilities: transport.HostCapabilities{OS: "Linux", Arch: "x64", CanSudo: true},
			ExecFunc: func(ctx context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
				if req.Stdin != nil {
					t.Error("--skip-network forwarded auth")
				}
				reached <- host.Name
				select {
				case <-release:
				case <-ctx.Done():
					return transport.ExecResult{}, ctx.Err()
				}
				if host.Name == "first" {
					return transport.ExecResult{Stdout: doctorTestOutput(req.Args[0], map[string][]string{
						"sys": {"255", "", "yes", "getent", "runuser", "yes", ""}, "paths": {}, "units": {"ok"},
					})}, nil
				}
				return transport.ExecResult{Stdout: doctorTestOutput(req.Args[0], map[string][]string{
					"sys": {"255", "", "yes", "getent", "runuser", "yes", ""}, "users": {"1000", "runner"},
					"paths": {"ok", "", "0 644", "", ""}, "units": {"ok"},
				})}, nil
			},
		}, nil
	}}
	t.Setenv("RUNNER_DOWNLOAD_TOKEN", "unused-token")
	spec := config.RunnerSpec{User: "runner", Arch: "auto", DownloadURL: "https://mirror.example", Env: map[string]string{"SSL_CERT_FILE": "/ca"}}
	hosts := []config.HostSpec{{Name: "first"}, {Name: "second", Instances: []config.RunnerSpec{spec}}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan DoctorReport, 1)
	go func() { done <- m.Doctor(ctx, hosts, nil, DoctorOptions{SkipNetwork: true}) }()
	seen := make(map[string]bool)
	for range hosts {
		select {
		case name := <-reached:
			seen[name] = true
		case <-ctx.Done():
			t.Fatal("hosts were not probed concurrently")
		}
	}
	close(release)
	report := <-done
	if len(seen) != 2 || report.Hosts[0].Host != "first" || report.Hosts[1].Host != "second" ||
		report.Hosts[0].Summary.Fail != 1 || report.Hosts[0].RemoteUID != nil || report.Hosts[0].CanSudo != nil ||
		report.Summary.PreflightFailed != 1 || report.Summary.Fail != 1 {
		t.Fatalf("unexpected report: %+v", report)
	}
	doctorTestCheck(t, report.Hosts[1].Checks, "network.ca:SSL_CERT_FILE:/ca", CheckPass)
	doctorTestCheck(t, report.Hosts[1].Checks, "network.probes", CheckSkip, "--skip-network")
}

func TestDoctorScriptPOSIX(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX file permissions")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	in := func(name string) string { return filepath.Join(root, name) }
	write := func(name, data string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(in(name), []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	mkdir := func(name string, mode os.FileMode) {
		t.Helper()
		if err := os.Mkdir(in(name), mode); err != nil {
			t.Fatal(err)
		}
	}
	link := func(target, name string) {
		t.Helper()
		if err := os.Symlink(in(target), in(name)); err != nil {
			t.Fatal(err)
		}
	}
	mkdir("bin", 0o755)
	mkdir("units", 0o755)
	mkdir("ca-dir", 0o755)
	mkdir("existing", 0o755)
	mkdir("denied-df", 0o755)
	mkdir("closed", 0o755)
	mkdir("closed/hidden-ca", 0o755)
	mkdir("units-no-read", 0o755)
	write("units-no-read/runpiper-keep.service", "[Unit]\n", 0o644)
	for name, mode := range map[string]os.FileMode{"closed": 0, "units-no-read": 0o100} {
		if err := os.Chmod(in(name), mode); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(in(name), 0o700) })
	}
	write("blocker", "", 0o644)
	write("runner.env", "SECRET=forbidden-env-file-content", 0o600)
	write("cert", "dummy certificate", 0o644)
	write("private-cert", "dummy certificate", 0o600)
	write("unreadable-cert", "dummy certificate", 0)
	link("cert", "cert-link")
	link("ca-dir", "ca-dir-link")
	link("runner.env", "env-link")
	link("nonexistent", "dangling")
	link("existing", "linked-dir")
	mkdir("existing/child", 0o755)
	header := func(id string) string {
		return "# Managed by runpiper\n# instance_id=" + id + "\n# runner_dir=/srv/actions/" + id + "\n# user=runner\n[Service]\nEnvironment=SECRET=forbidden-unit-content\n"
	}
	write("units/runpiper-keep.service", header("keep"), 0o644)
	write("units/runpiper-other.service", header("other"), 0o644)
	write("units/runpiper-orphan.service", header("orphan"), 0o644)
	write("units/runpiper-conflict.service", "[Unit]\n", 0o644)
	write("units/runpiper-mismatch.service", header("different"), 0o644)
	if err := os.Symlink("/dev/null", in("units/runpiper-masked.service")); err != nil {
		t.Fatal(err)
	}
	mkdir("units/runpiper-directory.service", 0o755)
	link("nonexistent", "units/runpiper-dangling.service")
	mkdir("units/runpiper-invalid-orphan.service", 0o755)
	write("units/actions.runner.acme.\x1b[31m.service", "", 0o644)
	write("units/gh-runner-example.service", "", 0o644)
	if os.Geteuid() != 0 {
		write("units/runpiper-unreadable.service", header("unreadable"), 0)
	}
	stubs := map[string]string{
		"uname": "printf 'aarch64\\n'\n",
		"id": `case "$*" in
		-u) printf '1000\n' ;;
		-un) printf 'deploy\n' ;;
		'-u -- runner') printf '1001\n' ;;
		'-gn -- runner') printf 'runner-group\n' ;;
		'-u -- toor') printf '0\n' ;;
		'-gn -- toor') printf 'root\n' ;;
		*) exit 1 ;;
		esac`,
		"systemctl": `case "$*" in
		'show --property=Version') exit 1 ;;
		*gh-runner-example*) printf 'ActiveState=active\nUnitFileState=enabled\n' ;;
		*) exit 1 ;;
		esac`,
		"realpath": `case "$*" in
		'-e /'|'-m /') exit 0 ;;
		*'/linked-dir/'*) printf '%s\n' "${3%/linked-dir/*}/existing/child" ;;
		*) printf '%s\n' "$3" ;;
		esac`,
		"df": `case "$3" in
		*/denied-df) printf 'df: Permission denied\n' >&2; exit 1 ;;
		esac
		printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\n'
		printf 'df: warning on stderr\n' >&2
		printf 'CIFS share 52428800 5242880 47185920 10%% /srv/mount point\n'`,
		"stat": `case "$*" in
		'-L -c %u %a -- '*cert-link) printf '0 644\n' ;;
		'-c %u -- '*cert-link) printf '0\n' ;;
		'-L -c %u %a -- '*ca-dir) printf '0 775\n' ;;
		'-L -c %u %a -- '*ca-dir-link|'-L -c %u %a -- /') printf '0 755\n' ;;
		'-c %u -- '*ca-dir-link) printf '1000\n' ;;
		'-L -c %u %a -- '*private-cert) printf '0 600\n' ;;
		'-L -c %u %a -- '*unreadable-cert) printf '0 0\n' ;;
		'-c %u %a -- '*runner.env) printf '0 600\n' ;;
		*) exit 1 ;;
		esac`,
		"getent": `[ "$*" = 'group -- runner-group' ] || exit 2`,
		"curl": `[ "$1" = -q ] || exit 2
		case " $* " in *" --connect-timeout 10 --max-time 15 --globoff --proto =http,https --proto-redir =http,https "*) ;; *) exit 2 ;; esac
		[ -z "${SSLKEYLOGFILE:-}" ] || exit 2
		mode=head output= auth=no
		while [ "$#" -gt 0 ]; do
			case "$1" in
				-K) [ "$2" = - ] || exit 2; IFS= read -r line || exit 2
				    [ "$line" = 'header = "Authorization: Bearer example-token"' ] || exit 2
				    auth=yes; shift ;;
				-r) [ "$2" = 0-0 ] || exit 2; mode=range; shift ;;
				-o) output=$2; shift ;;
				-w) shift ;;
				--connect-timeout|--max-time|--proto|--proto-redir) shift ;;
				-L|--location|-X) exit 2 ;;
				--) endpoint=$2; break ;;
			esac
			shift
		done
		case "$endpoint" in
			*github.com/actions/*)
				[ "$auth" = no ] || exit 2
				printf '302\nhttps://github.com/actions/runner/releases/tag/v1.2.3\n' ;;
			*mirror.example/arm64/x-arm64-1.2.3)
				[ "$auth" = yes ] && [ "$https_proxy" = 'http://proxy.example:1234' ] &&
					[ "${HTTPS_PROXY+x}" != x ] && [ "$IGNORED" = inherited ] || exit 2
				if [ "$mode" = head ]; then printf '405\n'; else
					[ "$output" = /dev/fd/5 ] || exit 2
					printf 'body' > "$output"
					printf '206\n'; printf 'write error from curl\n' >&2; exit 23
				fi ;;
			*github.com)
				[ "$auth" = no ] || exit 2
				if [ "${HTTPS_PROXY+x}" = x ]; then
					[ "$HTTPS_PROXY" = restored ] || exit 2
					printf '401\n'
				elif [ "$mode" = head ]; then printf '501\n'; else
					printf 'x' > "$output"
					printf '200\n'
				fi ;;
			*) printf '000\n'; printf 'proxy transport failure\n' >&2; exit 5 ;;
		esac`,
	}
	for name, stub := range stubs {
		write("bin/"+name, "#!/bin/sh\n"+stub+"\n", 0o755)
	}
	spec := config.RunnerSpec{
		InstanceID: "keep", User: "runner", Group: "runner-group", Arch: "auto",
		PlatformHost: "github.com", Version: "1.2.3", BaseDir: in("existing"), CacheDir: in("denied-df"), RunnerDir: in("blocker/one"),
		DownloadURL: "https://mirror.example/{arch}/x-{arch}-{version}",
		Env: map[string]string{
			"https_proxy": "http://proxy.example:1234", "SSL_CERT_FILE": in("cert-link"), "SSL_CERT_DIR": in("ca-dir"),
			"NODE_EXTRA_CA_CERTS": in("private-cert"), "CURL_CA_BUNDLE": "", "IGNORED": "not-applied",
		},
		UnsetEnv: []string{"HTTPS_PROXY", "IGNORED"},
		Systemd:  config.SystemdSpec{EnvironmentFile: in("runner.env")},
	}
	instances := []config.RunnerSpec{spec}
	for i, id := range []string{"conflict", "mismatch", "unreadable"} {
		next := spec
		next.InstanceID, next.User, next.Group = id, "toor", "not-found"
		next.RunnerDir = []string{in("blocker/two"), in("dangling"), in("linked-dir/child")}[i]
		next.Systemd.EnvironmentFile = []string{in("absent.env"), in("env-link"), in("closed/hidden")}[i]
		instances = append(instances, next)
	}
	public := instances[0]
	public.InstanceID, public.DownloadURL, public.RunnerDir = "where", "", in("not-created")
	public.Env, public.UnsetEnv = map[string]string{"HTTPS_PROXY": "restored"}, nil
	instances = append(instances, public)
	for _, id := range []string{"masked", "directory", "dangling"} {
		invalid := public
		invalid.InstanceID = id
		instances = append(instances, invalid)
	}
	unselected := spec
	unselected.InstanceID = "other"
	host := config.HostSpec{
		Name: "test", BaseDir: in("existing"), CacheDir: in("missing-cache"),
		Instances: append(slices.Clone(instances), unselected),
	}
	if os.Geteuid() != 0 {
		host.CacheDir = in("closed/missing-cache")
	}
	p := newDoctorPlan(host, instances, false, "example-token")
	dirLink := in("ca-dir-link") + "///"
	p.paths = append(p.paths, doctorPath{kind: "SSL_CERT_DIR", target: dirLink}, doctorPath{kind: "SSL_CERT_DIR", target: "///"})
	if os.Geteuid() != 0 {
		p.paths = append(p.paths,
			doctorPath{kind: "SSL_CERT_DIR", target: in("closed/hidden-ca")},
			doctorPath{kind: "SSL_CERT_FILE", target: in("unreadable-cert")},
			doctorPath{kind: "NODE_EXTRA_CA_CERTS", target: in("unreadable-cert"), users: []string{"deploy"}},
		)
	}
	for _, shell := range doctorTestShells(t, "sh", "dash", "zsh") {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			runProbe := func(t *testing.T, args []string) string {
				t.Helper()
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				cmd := doctorTestCommand(ctx, shell, doctorScript, args)
				cmd.Env = append(os.Environ(), "PATH="+in("bin")+":/usr/bin:/bin", "HTTPS_PROXY=parent", "IGNORED=inherited", "SSLKEYLOGFILE="+in("forbidden-log"))
				cmd.Stdin = strings.NewReader("header = \"Authorization: Bearer example-token\"\n")
				var stderr strings.Builder
				cmd.Stderr = &stderr
				output, err := cmd.Output()
				if err != nil || stderr.Len() != 0 {
					t.Fatalf("script failed: %v: %q", err, &stderr)
				}
				return string(output)
			}
			nonce := probeNonce()
			args := p.args(nonce, host, instances, true)
			args[1], args[2] = in("existing"), in("units")
			output := runProbe(t, args)
			for _, secret := range []string{"forbidden-env-file-content", "forbidden-unit-content", "example-token"} {
				if strings.Contains(output, secret) {
					t.Errorf("raw probe output contains %q", secret)
				}
			}
			if !strings.HasSuffix(output, "---RP-"+nonce+"-BEGIN done---\n\n---RP-"+nonce+"-END done---\n") {
				t.Fatal("missing done tail frame")
			}
			caps := transport.HostCapabilities{OS: "Linux", Arch: "arm64", RemoteUID: 1000, RemoteUser: "deploy"}
			checks, err := p.checks(output, nonce, caps, host, instances, DoctorOptions{
				OrphanRemove: func(host string, ids []string) string { return "remove " + host + " " + strings.Join(ids, ",") },
			}, true)
			if err != nil {
				t.Fatal(err)
			}
			doctorTestCheck(t, checks, "transport.systemd", CheckFail)
			for _, dir := range []string{"blocker/one", "blocker/two", "dangling", "linked-dir/child"} {
				doctorTestCheck(t, checks, "directories.path:"+in(dir), CheckFail)
			}
			doctorTestCheck(t, checks, "directories.path:"+host.CacheDir,
				map[bool]CheckStatus{true: CheckPass, false: CheckWarn}[os.Geteuid() == 0])
			doctorTestCheck(t, checks, "directories.disk:/srv/mount point", CheckSkip, "45.0 GiB")
			doctorTestCheck(t, checks, "directories.disk:"+in("denied-df"), CheckWarn, "Permission denied")
			doctorTestCheck(t, checks, "directories.envfile:"+in("runner.env"), CheckPass)
			doctorTestCheck(t, checks, "directories.envfile:"+in("absent.env"), CheckFail)
			doctorTestCheck(t, checks, "directories.envfile:"+in("env-link"), CheckFail)
			doctorTestCheck(t, checks, "users.account:runner", CheckPass, "runner-group")
			doctorTestCheck(t, checks, "users.account:toor", CheckFail)
			doctorTestCheck(t, checks, "users.group:runner-group", CheckPass)
			doctorTestCheck(t, checks, "users.group:not-found", CheckFail)
			doctorTestCheck(t, checks, "network.ca:SSL_CERT_FILE:"+in("cert-link"), CheckPass)
			doctorTestCheck(t, checks, "network.ca:SSL_CERT_DIR:"+in("ca-dir"), CheckWarn)
			doctorTestCheck(t, checks, "network.ca:SSL_CERT_DIR:"+dirLink, CheckWarn, "unsafe ownership")
			doctorTestCheck(t, checks, "network.ca:SSL_CERT_DIR:///", CheckPass)
			doctorTestCheck(t, checks, "network.ca:NODE_EXTRA_CA_CERTS:"+in("private-cert"), CheckWarn, "runner access could not be confirmed")
			doctorTestCheck(t, checks, "network.download:https://mirror.example/arm64/x-arm64-1.2.3", CheckPass, "ranged GET", "206")
			doctorTestCheck(t, checks, "network.releases:github.com", CheckPass, "release tag")
			conflict := doctorTestCheck(t, checks, "services.declared_conflict", CheckFail,
				"conflicts: runpiper-conflict.service, runpiper-mismatch.service, runpiper-masked.service, runpiper-directory.service, runpiper-dangling.service")
			if os.Geteuid() != 0 {
				doctorTestCheck(t, checks, "directories.envfile:"+in("closed/hidden"), CheckWarn)
				doctorTestCheck(t, checks, "network.ca:SSL_CERT_DIR:"+in("closed/hidden-ca"), CheckWarn, "cannot access "+in("closed"), doctorPrivilegeHint)
				doctorTestCheck(t, checks, "network.ca:SSL_CERT_FILE:"+in("unreadable-cert"), CheckWarn, "cannot access "+in("unreadable-cert"), doctorPrivilegeHint)
				doctorTestCheck(t, checks, "network.ca:NODE_EXTRA_CA_CERTS:"+in("unreadable-cert"), CheckFail, "cannot read as deploy")
				if !strings.Contains(conflict.Detail, "unreadable: runpiper-unreadable.service") {
					t.Errorf("unreadable unit was not reported separately: %+v", conflict)
				}
			}
			orphan := doctorTestCheck(t, checks, "services.orphans", CheckWarn, "2 orphan", "runpiper-invalid-orphan.service (unit is not a regular file)", "manually")
			if orphan.Hint != "remove test orphan" {
				t.Errorf("unexpected removal hint: %q", orphan.Hint)
			}
			doctorTestCheck(t, checks, "services.unmanaged", CheckWarn, "active/enabled", "unknown/unknown")
			var codes []string
			for _, check := range checks {
				if check.ID == "network.platform:github.com" {
					codes = append(codes, check.Summary)
				}
			}
			if !slices.Equal(codes, []string{"reachable (HTTP 200)", "reachable (HTTP 401)"}) {
				t.Errorf("platform probes: %v", codes)
			}
			if _, err := os.Stat(in("forbidden-log")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("unexpected TLS log file: %v", err)
			}
			if os.Geteuid() != 0 {
				for _, test := range []struct {
					dir  string
					want CheckStatus
					note string
				}{
					{"closed", CheckWarn, doctorPrivilegeHint},
					{"units-no-read", CheckFail, "conflicts: runpiper-keep.service"},
				} {
					t.Run(test.dir, func(t *testing.T) {
						plan := doctorPlan{}
						selected := instances[:1]
						args := plan.args(nonce, host, selected, false)
						args[1], args[2] = in("existing"), in(test.dir)
						checks, err := plan.checks(runProbe(t, args), nonce, caps, host, selected, DoctorOptions{SkipNetwork: true}, false)
						if err != nil {
							t.Fatal(err)
						}
						doctorTestCheck(t, checks, "services.declared_conflict", test.want, test.note)
						doctorTestCheck(t, checks, "services.orphans", CheckWarn, doctorPrivilegeHint)
						doctorTestCheck(t, checks, "services.unmanaged", CheckWarn, doctorPrivilegeHint)
					})
				}
			}
		})
	}
}

func TestDoctorScriptSuFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	dir := t.TempDir()
	for name, stub := range map[string]string{
		"id":    `case "$1" in -u) printf 0 ;; -un) printf root ;; *) exit 1 ;; esac`,
		"uname": "printf 'aarch64\\n'",
		"stat":  "printf '0 600\\n'",
		"su": `[ "$#" -eq 6 ] && [ "$1" = -s ] && [ "$2" = /bin/sh ] &&
		[ "$3" = -c ] && [ "$5" = -- ] && [ "$6" = runner ] || exit 2
		exec /bin/sh -c "$4"`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+stub+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cert := filepath.Join(dir, "ca 'quotes' $HOME\n\n")
	if err := os.WriteFile(cert, []byte("dummy certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Use only the fixture commands so an installed runuser cannot mask the su fallback.
	_, script, _ := strings.Cut(doctorScript, "\n")
	path := doctorPath{kind: "NODE_EXTRA_CA_CERTS", target: cert, users: []string{"runner"}}
	plan := doctorPlan{paths: []doctorPath{path}}
	nonce := probeNonce()
	args := plan.args(nonce, config.HostSpec{}, nil, false)
	args[1], args[2] = dir, dir
	for _, shell := range doctorTestShells(t, "sh", "dash", "zsh") {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cmd := doctorTestCommand(ctx, shell, script, args)
			cmd.Env = append(os.Environ(), "PATH="+dir)
			output, err := cmd.Output()
			if err != nil {
				t.Fatalf("probe failed: %v", err)
			}
			sections, err := parseSections(string(output), nonce)
			if err != nil {
				t.Fatal(err)
			}
			sys, err := doctorFields(sections, "sys")
			if err != nil || len(sys) != 7 || sys[4] != "su" {
				t.Fatalf("expected su fallback, got %q, %v", sys, err)
			}
			fields, err := doctorFields(sections, "paths")
			if err != nil || !slices.Equal(fields, []string{"ok", "", "0 600", "", ""}) {
				t.Fatalf("expected su to read the CA path, got %q, %v", fields, err)
			}
		})
	}
}

func TestDoctorScriptCurlRange(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is unavailable")
	}
	for _, shell := range doctorTestShells(t, "sh", "dash") {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			testDoctorScriptCurlRange(t, shell)
		})
	}
}

func testDoctorScriptCurlRange(t *testing.T, shell string) {
	t.Helper()
	requests := make(chan string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests <- req.Method
		if req.Header.Get("Authorization") != "Bearer local-test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if req.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if req.Header.Get("Range") != "bytes=0-0" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// Ignore the Range header and stream until curl closes its body pipe.
		// The handler would run past the probe timeout if curl consumed the response.
		flush := w.(http.Flusher)
		chunk := strings.Repeat("x", 16*1024)
		for {
			if _, err := io.WriteString(w, chunk); err != nil {
				return
			}
			flush.Flush()
		}
	}))
	defer server.Close()
	nonce := probeNonce()
	p := doctorPlan{network: []doctorNetwork{{
		kind: "download", url: server.URL, env: doctorEnv{Set: [][2]string{{"NO_PROXY", "127.0.0.1"}, {"no_proxy", "127.0.0.1"}}},
	}}}
	dir := t.TempDir()
	args := p.args(nonce, config.HostSpec{}, nil, true)
	args[1], args[2] = dir, dir
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := doctorTestCommand(ctx, shell, doctorScript, args)
	cmd.Stdin = strings.NewReader("header = \"Authorization: Bearer local-test-token\"\n")
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("probe did not complete: %v", err)
	}
	sections, err := parseSections(string(output), nonce)
	if err != nil {
		t.Fatal(err)
	}
	fields, err := doctorFields(sections, "net.0")
	if err != nil || len(fields) != 5 || fields[1] != "23" || fields[2] != "200" || fields[4] != "range" {
		t.Fatalf("unexpected curl result: %q, %v", fields, err)
	}
	wantMethods := []string{http.MethodHead, http.MethodGet}
	for _, want := range wantMethods {
		select {
		case got := <-requests:
			if got != want {
				t.Errorf("method = %s, want %s", got, want)
			}
		default:
			t.Fatalf("missing %s request", want)
		}
	}
}

func TestDoctorNetworkCheckIDsAndEmptyReport(t *testing.T) {
	fake := &transport.FakeTransport{
		Capabilities: transport.HostCapabilities{OS: "Linux", Arch: "x64", CanSudo: true},
		ExecFunc: func(_ context.Context, req transport.ExecRequest) (transport.ExecResult, error) {
			return transport.ExecResult{Stdout: doctorTestOutput(req.Args[0], map[string][]string{
				"sys": {"255", "", "yes", "getent", "runuser", "yes", ""}, "paths": {}, "units": {"ok"},
				"users": {"1000", "runner"},
				"net.0": {"https://github.com", "0", "200", "", "head"},
				"net.1": {releasesWebBase + "latest", "0", "200", "", "head"},
				"net.2": {"https://github.com", "0", "200", "", "head"},
				"net.3": {releasesWebBase + "latest", "0", "200", "", "head"},
			})}, nil
		},
	}
	m := Manager{TransportFactory: func(config.HostSpec) (transport.Transport, error) { return fake, nil }}
	a := config.RunnerSpec{User: "runner", PlatformHost: "github.com", Arch: "auto", Env: map[string]string{"https_proxy": "proxy-a"}}
	b := a
	b.Env = map[string]string{"http_proxy": "proxy-b"}
	host := config.HostSpec{Name: "east", Instances: []config.RunnerSpec{a, a, b}}
	report := m.Doctor(t.Context(), []config.HostSpec{host}, nil, DoctorOptions{})
	for i, key := range []string{"https_proxy", "http_proxy"} {
		for _, kind := range []string{"platform", "releases"} {
			id := fmt.Sprintf("network.%s:github.com#%d", kind, i+1)
			check := doctorTestCheck(t, report.Hosts[0].Checks, id, CheckPass)
			if !slices.Equal(check.AppliedEnvKeys, []string{key}) {
				t.Errorf("%s keys: %v", id, check.AppliedEnvKeys)
			}
		}
	}
	output, err := json.Marshal(m.Doctor(t.Context(), nil, nil, DoctorOptions{}))
	if err != nil || !strings.Contains(string(output), `"hosts":[]`) {
		t.Errorf("empty report = %s, %v", output, err)
	}
}

package transport

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/WeakNonsense/runpiper/internal/config"
)

func requirePOSIXShell(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("test requires POSIX sh")
	}
}

func TestShellQuote(t *testing.T) {
	cases := map[string]string{
		"":                      "''",
		"two words":             "'two words'",
		"a'b":                   `'a'"'"'b'`,
		"-n":                    "'-n'",
		"$HOME `id` \"quoted\"": "'$HOME `id` \"quoted\"'",
		"line 1\nline 2":        "'line 1\nline 2'",
		"🌍":                     "'🌍'",
	}
	for value, want := range cases {
		if got := ShellQuote(value); got != want {
			t.Errorf("ShellQuote(%q) = %q; want %q", value, got, want)
		}
	}
	t.Run("shell round trip", func(t *testing.T) {
		requirePOSIXShell(t)
		for value := range cases {
			out, err := exec.Command("sh", "-c", "printf '%s' "+ShellQuote(value)).Output()
			if err != nil || string(out) != value {
				t.Errorf("round trip for %q: got %q, %v", value, out, err)
			}
		}
	})
}

func TestNormalizeArch(t *testing.T) {
	for machine, want := range map[string]string{
		"x86_64": "x64", "amd64": "x64", "aarch64": "arm64", "arm64": "arm64", "armv7l": "arm", "armhf": "arm",
	} {
		got, err := NormalizeArch(machine)
		if err != nil || got != want {
			t.Errorf("NormalizeArch(%q) = %q, %v; want %q", machine, got, err, want)
		}
	}
	if _, err := NormalizeArch("riscv64"); err == nil {
		t.Fatal("accepted unsupported architecture")
	}
}

func TestRequestValidation(t *testing.T) {
	for _, tc := range []struct {
		req  ExecRequest
		want string
	}{
		{ExecRequest{}, "Command or Script"},
		{ExecRequest{Command: []string{"true"}, Script: "true"}, "Command or Script"},
		{ExecRequest{Command: []string{""}}, "executable is empty"},
		{ExecRequest{Command: []string{"true"}, Args: []string{"arg"}}, "arguments require Script"},
		{ExecRequest{Script: "true", AsRoot: true, AsUser: "bot"}, "mutually exclusive"},
		{ExecRequest{Script: "true", AsUser: "-e"}, "invalid AsUser"},
		{ExecRequest{Script: "true", Env: map[string]string{"x;true": "value"}}, "invalid environment"},
		{ExecRequest{Script: "true", UnsetEnv: []string{"A", "x;true"}}, "invalid environment"},
		{ExecRequest{Script: "true", UnsetEnv: []string{""}}, "invalid environment"},
	} {
		transport := &LocalTransport{}
		_, err := transport.Exec(t.Context(), tc.req)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Exec(%+v) error = %v; want %q", tc.req, err, tc.want)
		}
	}
}

func TestBuildCommandPrivilegeAndOrdering(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps HostCapabilities
		root bool
		user string
		want []string
	}{
		{"root direct", HostCapabilities{RemoteUser: "root"}, true, "", []string{"sh", "-c"}},
		{"sudo root", HostCapabilities{RemoteUID: 1000, CanSudo: true}, true, "", []string{"sudo", "-n", "--", "sh", "-c"}},
		{"root runuser", HostCapabilities{RemoteUser: "root", HasRunuser: true}, false, "bot", []string{"runuser", "-u", "bot", "--", "sh", "-c"}},
		{"sudo runuser", HostCapabilities{RemoteUser: "admin", RemoteUID: 1000, CanSudo: true, HasRunuser: true}, false, "bot",
			[]string{"sudo", "-n", "--", "runuser", "-u", "bot", "--", "sh", "-c"}},
		{"su fallback", HostCapabilities{RemoteUser: "root"}, false, "bot",
			[]string{"su", "-s", "/bin/sh", "bot", "-c", `exec "$@"`, "sh", "--", "sh", "-c"}},
		{"same user", HostCapabilities{RemoteUser: "bot", RemoteUID: 1000, HasRunuser: true}, false, "bot",
			[]string{"sh", "-c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := ExecRequest{
				Command: []string{"printf", "%s", "literal 'arg'"}, Cwd: "/tmp/bot's dir",
				Env: map[string]string{"Z_LAST": "$HOME", "A_FIRST": "a'b"}, AsRoot: tc.root, AsUser: tc.user,
				UnsetEnv: []string{"Z_LAST", "A_FIRST", "Z_LAST"},
			}
			got := buildCommand(req, tc.caps)
			if len(got) <= len(tc.want) || !slices.Equal(got[:len(tc.want)], tc.want) {
				t.Fatalf("argv = %q; want prefix %q", got, tc.want)
			}
			script := got[len(tc.want)]
			if strings.Count(script, "unset -v Z_LAST\n") != 1 || !slices.Equal(req.UnsetEnv, []string{"Z_LAST", "A_FIRST", "Z_LAST"}) {
				t.Fatalf("unset deduplication changed the script or request: %q, %q", script, req.UnsetEnv)
			}
			ordered := []string{"CDPATH= cd -- " + ShellQuote(req.Cwd), "unset -v A_FIRST\n", "unset -v Z_LAST\n",
				"export A_FIRST=" + ShellQuote("a'b"), "export Z_LAST='$HOME'", `exec "$@"`}
			if tc.user != "" {
				ordered = append([]string{"export PATH=/usr/local/sbin:", "getent passwd 'bot'", "export HOME USER='bot' LOGNAME='bot'"}, ordered...)
			}
			for _, part := range ordered {
				_, rest, ok := strings.Cut(script, part)
				if !ok {
					t.Fatalf("missing %q in expected order in %q", part, script)
				}
				script = rest
			}
			if !slices.Equal(got[len(tc.want)+1:], append([]string{"--"}, req.Command...)) {
				t.Errorf("command arguments were changed: %q", got)
			}
		})
	}

	noCwd := buildCommand(ExecRequest{Command: []string{"pwd"}, AsUser: "bot"}, HostCapabilities{RemoteUser: "root", HasRunuser: true})
	if len(noCwd) < 7 || !strings.Contains(noCwd[6], `CDPATH= cd -- "$HOME" 2>/dev/null || CDPATH= cd / || exit $?`) {
		t.Fatalf("AsUser without Cwd should leave privileged cwd (e.g. /root): %q", noCwd)
	}
}

func TestUnsetOnlyRequest(t *testing.T) {
	requirePOSIXShell(t)
	t.Setenv("RP_INHERITED", "inherited")
	req := ExecRequest{Command: []string{"sh", "-c", `printf '%s' "${RP_INHERITED-missing}"`}, UnsetEnv: []string{"RP_INHERITED"}}
	argv := buildCommand(req, HostCapabilities{})
	var out bytes.Buffer
	code, err := runProcess(t.Context(), argv, nil, &out, nil)
	if code != 0 || err != nil || out.String() != "missing" {
		t.Fatalf("unset-only command returned %d, %q, %v", code, out.String(), err)
	}

	t.Setenv("RP_OVERLAP", "old")
	combined := ExecRequest{
		Command:  []string{"sh", "-c", `printf '%s|%s|%s' "${RP_INHERITED-missing}" "${RP_OVERLAP-missing}" "${RP_LITERAL-missing}"`},
		UnsetEnv: []string{"RP_INHERITED", "RP_OVERLAP"},
		Env:      map[string]string{"RP_OVERLAP": "new 'val'", "RP_LITERAL": "$HOME space"},
	}
	out.Reset()
	code, err = runProcess(t.Context(), buildCommand(combined, HostCapabilities{}), nil, &out, nil)
	if code != 0 || err != nil || out.String() != "missing|new 'val'|$HOME space" {
		t.Fatalf("combined unset+env command returned %d, %q, %v", code, out.String(), err)
	}
}

func TestScriptAndStdin(t *testing.T) {
	req := ExecRequest{
		Script: `IFS= read -r line; printf '%s|%s|%s' "$0" "$1" "$line"`,
		Args:   []string{"arg 'with quotes'"}, Stdin: strings.NewReader("private \\ value\n"),
	}
	argv := buildCommand(req, HostCapabilities{})
	if want := []string{"sh", "-c", req.Script, "--", req.Args[0]}; !slices.Equal(argv, want) {
		t.Fatalf("argv = %q; want %q", argv, want)
	}
	requirePOSIXShell(t)
	var out bytes.Buffer
	code, err := runProcess(t.Context(), argv, req.Stdin, &out, nil)
	if code != 0 || err != nil || out.String() != "--|arg 'with quotes'|private \\ value" {
		t.Fatalf("script returned %d, %q, %v", code, out.String(), err)
	}
}

func TestPreflightCachesConcurrentCallsAndChecksPrivilege(t *testing.T) {
	local := &LocalTransport{}
	local.name, local.sudo = "simulated", true
	var probes atomic.Int32
	local.run = func(_ context.Context, argv []string, _ io.Reader, stdout, _ io.Writer) (int, error) {
		probes.Add(1)
		if !slices.Equal(argv, []string{"sh", "-c", preflightScript, "--", "true"}) {
			t.Errorf("unexpected probe or actual execution: %q", argv)
		}
		_, err := io.WriteString(stdout, "Linux\nx86_64\n1000\nbot\nyes\nno\n")
		return 0, err
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			caps, err := local.Preflight(t.Context(), false)
			want := HostCapabilities{OS: "Linux", Arch: "x64", RemoteUID: 1000, RemoteUser: "bot", HasRunuser: true}
			if err != nil || caps != want {
				t.Errorf("Preflight = %+v, %v; want %+v", caps, err, want)
			}
		})
	}
	wg.Wait()
	if _, err := local.Preflight(t.Context(), true); err == nil || !strings.Contains(err.Error(), "passwordless sudo") {
		t.Errorf("privileged preflight error = %v", err)
	}
	if _, err := local.Exec(t.Context(), ExecRequest{Command: []string{"true"}, AsRoot: true}); err == nil {
		t.Error("privileged Exec succeeded without sudo")
	}
	if got := probes.Load(); got != 1 {
		t.Fatalf("preflight calls = %d; want 1", got)
	}
}

func TestLocalTransport(t *testing.T) {
	tr, err := New(config.HostSpec{Name: "local", Local: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := tr.(*LocalTransport); !ok || tr.HostName() != "local" {
		t.Fatalf("New returned %T for host %q", tr, tr.HostName())
	}
	caps, err := tr.Preflight(t.Context(), false)
	if runtime.GOOS != "linux" {
		if err == nil || !strings.Contains(err.Error(), "expected Linux") {
			t.Fatalf("non-Linux preflight = %+v, %v", caps, err)
		}
		req := ExecRequest{Command: []string{"true"}}
		if _, err := tr.Exec(t.Context(), req); err == nil || !strings.Contains(err.Error(), "expected Linux") {
			t.Errorf("non-Linux Exec error = %v", err)
		}
		if err := tr.ExecStream(t.Context(), req, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "expected Linux") {
			t.Errorf("non-Linux ExecStream error = %v", err)
		}
		return
	}
	if err != nil || caps.OS != "Linux" {
		t.Fatalf("Linux preflight = %+v, %v", caps, err)
	}
	if caps.CanSudo != (caps.RemoteUID == 0) {
		t.Fatalf("preflight used sudo with sudo option disabled: %+v", caps)
	}

	req := ExecRequest{
		Script: `printf '%s|%s|%s|%s' "$HOME" "$USER" "$LOGNAME" "$RP_TEST_VALUE"`,
		Cwd:    t.TempDir(), Env: map[string]string{"RP_TEST_VALUE": "quoted 'value'"}, AsUser: caps.RemoteUser,
	}
	result, err := tr.Exec(t.Context(), req)
	if err != nil || !strings.HasPrefix(result.Stdout, "/") ||
		!strings.HasSuffix(result.Stdout, "|"+caps.RemoteUser+"|"+caps.RemoteUser+"|quoted 'value'") {
		t.Fatalf("local Exec returned %+v, %v", result, err)
	}

	source := filepath.Join(t.TempDir(), "source")
	dest := filepath.Join(t.TempDir(), "target's data")
	payload := []byte{0, '\n', 0xff, '\r', 1}
	if err := os.WriteFile(source, payload, 0600); err != nil {
		t.Fatal(err)
	}
	if err := tr.UploadFile(t.Context(), source, dest, 0640, caps.RemoteUID == 0); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dest)
	if err != nil || info.Mode().Perm() != 0640 {
		t.Fatalf("upload destination stat = %v, %v", info, err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("received %v, %v; want %v", got, err, payload)
	}

	_, err = tr.Exec(t.Context(), ExecRequest{Script: uploadScript, Args: []string{dest, "0644", "2"}, Stdin: strings.NewReader("x")})
	var execErr *ExecError
	if !errors.As(err, &execErr) || !strings.Contains(execErr.Stderr, "incomplete upload") {
		t.Fatalf("short upload error = %v", err)
	}
	got, err = os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("short upload changed destination: %v, %v", got, err)
	}
	entries, err := os.ReadDir(filepath.Dir(dest))
	if err != nil || len(entries) != 1 {
		t.Fatalf("short upload left temporary files: %v, %v", entries, err)
	}
}

func TestLocalRootSwitchesUsers(t *testing.T) {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Skip("requires a Linux process with UID 0")
	}
	if err := exec.Command("id", "nobody").Run(); err != nil {
		t.Skip("requires the nobody account")
	}
	local, err := New(config.HostSpec{Name: "local", Local: true})
	if err != nil {
		t.Fatal(err)
	}
	caps, err := local.Preflight(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	req := ExecRequest{
		AsUser: "nobody", Cwd: "/tmp", Env: map[string]string{"RP_TEST_USER_ENV": "a'b"},
		Script: `IFS= read -r line; printf '%s|%s|%s|%s|%s' "$(id -un)" "$USER" "$PWD" "$RP_TEST_USER_ENV" "$line"`,
	}
	for _, hasRunuser := range []bool{false, true} {
		if hasRunuser && !caps.HasRunuser {
			continue
		}
		if !hasRunuser {
			if _, err := exec.LookPath("su"); err != nil {
				continue
			}
		}
		switchCaps := caps
		switchCaps.HasRunuser = hasRunuser
		var out, stderr bytes.Buffer
		code, err := runProcess(t.Context(), buildCommand(req, switchCaps), strings.NewReader("stdin value\n"), &out, &stderr)
		if code != 0 || err != nil || out.String() != "nobody|nobody|/tmp|a'b|stdin value" {
			t.Fatalf("switched command (runuser=%t) = %d, %q, %q, %v", hasRunuser, code, out.String(), stderr.String(), err)
		}
	}
}

func TestSSHArgs(t *testing.T) {
	host := config.HostSpec{Name: "host", SSH: "user@alias", Port: 2222, SSHOptions: []string{"ConnectTimeout=99", "ProxyJump=bastion"}}
	for _, tc := range []struct {
		name    string
		tmpDir  string
		control []string
	}{
		{"Unix", "/tmp/rp-123", []string{"-o", "ControlMaster=auto", "-o", "ControlPersist=60", "-o", "ControlPath=/tmp/rp-123/%C"}},
		{"Windows", "", []string{"-o", "ControlMaster=no", "-o", "ControlPersist=no", "-o", "ControlPath=none"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := append([]string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=15"}, tc.control...)
			want = append(want, "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3", "-T",
				"-o", "ConnectTimeout=99", "-o", "ProxyJump=bastion", "-p", "2222", "--", "user@alias")
			if got := sshArgs(host, tc.tmpDir); !slices.Equal(got, want) {
				t.Fatalf("ssh argv = %q; want %q", got, want)
			}
		})
	}
}

func TestSSHTransportExecutionAndControlPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix ControlMaster ssh stub test")
	}
	bin := t.TempDir()
	stub := `#!/bin/sh
if [ "$1" = -O ]; then
	printf '%s\n' "$@" > "$RP_TEST_CLOSE"
	exit 0
fi
for last do :; done
case "$last" in
	*'uname -s'*) printf 'Linux\naarch64\n0\nroot\nyes\nyes\n' ;;
	*disconnect-marker*) printf 'connection lost\n' >&2; exit 255 ;;
	*) exec sh -c "$last" ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	closeLog := filepath.Join(bin, "close.log")
	t.Setenv("RP_TEST_CLOSE", closeLog)

	host := config.HostSpec{Name: "host", SSH: "user@alias", Port: 2222, SSHOptions: []string{"ConnectTimeout=99", "ControlMaster=no"}}
	tr, err := New(host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := tr.Close(); err != nil {
			t.Error(err)
		}
	})
	ssh, ok := tr.(*SSHTransport)
	if !ok {
		t.Fatalf("New returned %T", tr)
	}
	info, err := os.Stat(ssh.tmpDir)
	path := filepath.Join(ssh.tmpDir, "%C")
	if err != nil || info.Mode().Perm() != 0700 || !strings.HasPrefix(path, "/tmp/rp-") ||
		len(strings.ReplaceAll(path, "%C", strings.Repeat("a", 40))) >= 104 {
		t.Fatalf("unsafe ControlPath %q, directory stat %v, %v", path, info, err)
	}
	wantArgs := []string{
		"-o", "BatchMode=yes", "-o", "ConnectTimeout=15", "-o", "ControlMaster=auto", "-o", "ControlPersist=60",
		"-o", "ControlPath=" + path, "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3", "-T",
		"-o", "ConnectTimeout=99", "-o", "ControlMaster=no", "-p", "2222", "--", "user@alias",
	}
	if !slices.Equal(ssh.args, wantArgs) {
		t.Fatalf("ssh argv = %q; want %q", ssh.args, wantArgs)
	}
	testSSHExecution(t, tr)
	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(closeLog)
	wantClose := append([]string{"-O", "exit"}, wantArgs...)
	if err != nil || string(raw) != strings.Join(wantClose, "\n")+"\n" {
		t.Fatalf("close args = %q, %v; want %q", raw, err, wantClose)
	}
	if _, err := os.Stat(ssh.tmpDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("control directory was not removed: %v", err)
	}
}

const (
	sshTestScript = `IFS= read -r line
printf '%s' "$1"
printf '%s' "$line" >&2
exit 23`
	sshTestArg           = "private 'value"
	sshTestInput         = "second-secret"
	sshTestRemoteExit255 = `printf 'remote error' >&2; exit 255`
)

func testSSHExecution(t *testing.T, tr Transport) {
	t.Helper()
	req := ExecRequest{
		Script: sshTestScript,
		Args:   []string{sshTestArg}, Stdin: strings.NewReader(sshTestInput + "\n"),
		Redact: []string{sshTestArg, sshTestInput},
	}
	result, err := tr.Exec(t.Context(), req)
	var execErr *ExecError
	if !errors.As(err, &execErr) || result.ExitCode != 23 || execErr.ExitCode != 23 ||
		execErr.Stdout != "[REDACTED]" || execErr.Stderr != "[REDACTED]" ||
		!strings.Contains(execErr.Command, "[REDACTED]") || strings.Contains(execErr.Command, "private") {
		t.Fatalf("command failure = %+v, %v", result, err)
	}
	req.Stdin = strings.NewReader(sshTestInput + "\n")
	var stdout, stderr bytes.Buffer
	if err := tr.ExecStream(t.Context(), req, &stdout, &stderr); !errors.As(err, &execErr) || execErr.ExitCode != 23 ||
		execErr.Stdout != "[REDACTED]" || execErr.Stderr != "[REDACTED]" || stdout.String() != sshTestArg || stderr.String() != sshTestInput {
		t.Fatalf("stream returned stdout %q, stderr %q, %v", stdout.String(), stderr.String(), err)
	}

	disconnect := ExecRequest{Command: []string{"disconnect-marker"}, Redact: []string{"connection lost"}}
	result, err = tr.Exec(t.Context(), disconnect)
	if err == nil || errors.As(err, &execErr) || result.ExitCode != 255 ||
		strings.Contains(err.Error(), "connection lost") || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("transport failure = %+v, %v", result, err)
	}
	if err := tr.ExecStream(t.Context(), disconnect, io.Discard, io.Discard); err == nil || errors.As(err, &execErr) ||
		strings.Contains(err.Error(), "connection lost") || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("stream transport failure = %v", err)
	}
	remoteExit := ExecRequest{Script: sshTestRemoteExit255}
	result, err = tr.Exec(t.Context(), remoteExit)
	if !errors.As(err, &execErr) || result.ExitCode != 255 || execErr.ExitCode != 255 ||
		result.Stderr != "remote error" || execErr.Stderr != "remote error" {
		t.Fatalf("remote exit 255 = %+v, %v", result, err)
	}
	stderr.Reset()
	if err := tr.ExecStream(t.Context(), remoteExit, io.Discard, &stderr); !errors.As(err, &execErr) || execErr.ExitCode != 255 ||
		execErr.Stderr != "remote error" || stderr.String() != "remote error" {
		t.Fatalf("stream remote exit 255 = %q, %v", stderr.String(), err)
	}
}

func TestSSHStderrMarkerAcrossWrites(t *testing.T) {
	var out bytes.Buffer
	w := &sshStderr{dest: &out, marker: []byte("\x1eabc\x1f")}
	for _, chunk := range []string{"first", "\x1e", "ab", "X", "\x1ea", "bc\x1flast"} {
		if n, err := io.WriteString(w, chunk); err != nil || n != len(chunk) {
			t.Fatalf("write %q = %d, %v", chunk, n, err)
		}
	}
	if !w.remoteExit || out.String() != "first\x1eabXlast" {
		t.Fatalf("exit marker seen = %t; output = %q", w.remoteExit, out.String())
	}
}

func TestBuildCurlAuthConfig(t *testing.T) {
	for raw, want := range map[string]string{
		"plain":                       `header = "Authorization: Bearer plain"`,
		"Bearer value":                `header = "Authorization: Bearer value"`,
		"token value":                 `header = "Authorization: token value"`,
		"Authorization: Custom value": `header = "Authorization: Custom value"`,
		`a\b"c`:                       `header = "Authorization: Bearer a\\b\"c"`,
	} {
		got, err := BuildCurlAuthConfig(raw)
		if err != nil || got != want+"\n" {
			t.Errorf("curl config = %q, %v; want %q", got, err, want)
		}
	}
	for _, raw := range []string{"value\rheader", "value\nheader", "value\r\nheader"} {
		if got, err := BuildCurlAuthConfig(raw); err == nil || got != "" {
			t.Errorf("curl config accepted a line break: %q, %v", got, err)
		}
	}
}

func TestRedact(t *testing.T) {
	secrets := []string{"", "abc", "abcdef", "other"}
	got := Redact("abcdef / abc / other / abc / safe", secrets)
	if want := "[REDACTED] / [REDACTED] / [REDACTED] / [REDACTED] / safe"; got != want {
		t.Errorf("Redact = %q; want %q", got, want)
	}
	if !slices.Equal(secrets, []string{"", "abc", "abcdef", "other"}) || Redact("safe", nil) != "safe" {
		t.Fatal("Redact changed input or redacted without any secrets")
	}
}

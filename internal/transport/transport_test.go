package transport

import (
	"bytes"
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
	*disconnect-marker*) printf 'connection lost\n' >&2; exit 255 ;;
	*) exec sh -c "$last" ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "uname"), []byte("#!/bin/sh\ncase \"$1\" in -s) printf 'Linux\\n';; -m) printf 'aarch64\\n';; esac\n"), 0700); err != nil {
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
	caps, result, err := tr.PreflightExec(t.Context(), PreflightExecRequest{
		Script: "IFS= read -r line\nprintf '%s' \"$line\" >&2\nexit 255",
		Stdin:  strings.NewReader(sshTestInput + "\n"), Redact: []string{sshTestInput},
	})
	var diagnostic *ExecError
	if !errors.As(err, &diagnostic) || caps.Arch != "arm64" || result.ExitCode != 255 ||
		result.Stderr != sshTestInput || diagnostic.Stderr != "[REDACTED]" {
		t.Fatalf("cold SSH payload exit 255 = %+v, %+v, %v", caps, result, err)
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

func TestPreflightExecSingleRoundtrip(t *testing.T) {
	tr := &shellTransport{name: "test", sudo: true}
	var bootstrap, warm atomic.Int32
	const payload = "printf 'payload\\n'"
	tr.run = func(_ context.Context, argv []string, _ io.Reader, stdout, _ io.Writer) (int, error) {
		if argv[2] == preflightExecScript {
			bootstrap.Add(1)
			_, err := io.WriteString(stdout, preflightTestCaps(argv[4])+"---RP-"+argv[4]+"-BODY-BEGIN---\npayload\n")
			return 0, err
		}
		warm.Add(1)
		if !slices.Equal(argv, []string{"sh", "-c", payload, "--"}) {
			t.Errorf("unexpected warm execution %q", argv)
		}
		_, err := io.WriteString(stdout, "payload\n")
		return 0, err
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 8 {
		wg.Go(func() {
			<-start
			caps, res, err := tr.PreflightExec(t.Context(), PreflightExecRequest{Script: payload})
			if caps.Arch != "x64" || res.Stdout != "payload\n" || res.ExitCode != 0 || err != nil {
				t.Errorf("PreflightExec = %+v, %+v, %v", caps, res, err)
			}
		})
	}
	close(start)
	wg.Wait()
	if bootstrap.Load() != 1 || warm.Load() != 7 {
		t.Fatalf("bootstrap=%d warm=%d, want 1 bootstrap and 7 warm calls", bootstrap.Load(), warm.Load())
	}
	if _, err := tr.Preflight(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Exec(t.Context(), ExecRequest{Script: payload}); err != nil {
		t.Fatal(err)
	}
	if bootstrap.Load() != 1 || warm.Load() != 8 {
		t.Fatalf("cached preflight or exec reprobed: bootstrap=%d warm=%d", bootstrap.Load(), warm.Load())
	}
}

func TestPreflightExecSudoProbePreservesStdin(t *testing.T) {
	requirePOSIXShell(t)
	bin := t.TempDir()
	for name, script := range map[string]string{
		"uname": "case \"$1\" in -s) printf 'Linux\\n' ;; -m) printf 'x86_64\\n' ;; esac",
		"id":    "case \"$1\" in -u) printf '1000\\n' ;; -un) printf 'bot\\n' ;; esac",
		"sudo": `[ "$1" = -n ] || exit 2
shift
if [ "$1" = true ]; then
	while IFS= read -r line; do :; done
	exit 0
fi
[ "$1" = -- ] || exit 2
shift
RUNPIPER_TEST_ELEVATED=yes exec "$@"`,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("RUNPIPER_TEST_ELEVATED", "")
	tr := &shellTransport{name: "test", sudo: true, run: runProcess}
	const line = "  input with a \\ backslash  \n"
	caps, result, err := tr.PreflightExec(t.Context(), PreflightExecRequest{
		Script: `[ "$RUNPIPER_TEST_ELEVATED" = yes ] && IFS= read -r line && printf '%s\n' "$line"`,
		Stdin:  strings.NewReader(line), PreferRoot: true,
	})
	if err != nil || !caps.CanSudo || result != (ExecResult{Stdout: line}) {
		t.Fatalf("PreflightExec = %+v, %+v, %v", caps, result, err)
	}
}

func preflightTestCaps(nonce string) string {
	return "---RP-" + nonce + "-CAPS-BEGIN---\nLinux\nx86_64\n1000\nbot\nyes\nyes\n---RP-" + nonce + "-CAPS-END---\n"
}

func TestPreflightExecPrivilegeAndArchGating(t *testing.T) {
	requirePOSIXShell(t)
	bin := t.TempDir()
	for name, script := range map[string]string{
		"uname": "case \"$1\" in -s) printf '%s\\n' \"$TEST_OS\";; -m) printf '%s\\n' \"$TEST_ARCH\";; esac",
		"id":    "case \"$1\" in -u) printf '%s\\n' \"$TEST_UID\";; -un) printf 'runner\\n';; esac",
		"sudo":  "[ \"$1\" = -n ] && [ \"$TEST_SUDO\" = yes ] || exit 1\n[ \"$2\" != true ] || exit 0\nshift 2\nTEST_ELEVATED=yes; export TEST_ELEVATED\nexec \"$@\"",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEST_ELEVATED", "")
	for _, host := range []struct {
		name, os, arch, uid, sudo string
		allowSudo                 bool
		unavailable               string
	}{
		{"root", "Linux", "x86_64", "0", "no", false, ""},
		{"sudo", "Linux", "amd64", "1000", "yes", true, ""},
		{"no sudo", "Linux", "aarch64", "1000", "no", true, ""},
		{"sudo disabled", "Linux", "armv7l", "1000", "yes", false, ""},
		{"non-Linux", "Darwin", "aarch64", "0", "no", false, "expected Linux"},
		{"unsupported root", "Linux", "riscv64", "0", "no", false, "unsupported machine architecture"},
		{"unsupported sudo", "Linux", "s390x", "1000", "yes", true, "unsupported machine architecture"},
		{"unsupported denied", "Linux", "i686", "1000", "no", false, "unsupported machine architecture"},
	} {
		for _, require := range []bool{false, true} {
			for _, prefer := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/require=%t/prefer=%t", host.name, require, prefer), func(t *testing.T) {
					t.Setenv("TEST_OS", host.os)
					t.Setenv("TEST_ARCH", host.arch)
					t.Setenv("TEST_UID", host.uid)
					t.Setenv("TEST_SUDO", host.sudo)
					input, err := os.CreateTemp(t.TempDir(), "stdin")
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = input.Close() })
					if _, err := input.WriteString("secret input\n"); err != nil {
						t.Fatal(err)
					}
					if _, err := input.Seek(0, io.SeekStart); err != nil {
						t.Fatal(err)
					}
					tr := &shellTransport{name: "gate", sudo: host.allowSudo, run: runProcess}
					req := PreflightExecRequest{
						Script: "IFS= read -r line\nprintf '%s|%s|%s\\n' \"$1\" \"$line\" \"$TEST_ELEVATED\"",
						Args:   []string{"quoted 'argument'"}, Stdin: input, RequirePrivilege: require, PreferRoot: prefer,
					}
					wantErr := host.unavailable
					canSudo := host.uid == "0" || (host.sudo == "yes" && host.allowSudo)
					if wantErr == "" && require && !canSudo {
						wantErr = "requires elevated privileges"
					}
					caps, res, err := tr.PreflightExec(t.Context(), req)
					if wantErr != "" {
						offset, seekErr := input.Seek(0, io.SeekCurrent)
						if err == nil || !strings.Contains(err.Error(), wantErr) || res.Stdout != "" || seekErr != nil || offset != 0 {
							t.Fatalf("gated payload = %+v, %v; stdin offset %d, %v", res, err, offset, seekErr)
						}
						if (tr.caps == nil) != (host.unavailable != "") {
							t.Fatalf("unexpected capability cache %+v", tr.caps)
						}
						if host.unavailable == "" {
							if _, _, err := tr.PreflightExec(t.Context(), req); err == nil || !strings.Contains(err.Error(), wantErr) {
								t.Fatalf("warm privilege gating error = %v", err)
							}
						}
						return
					}
					want := "quoted 'argument'|secret input|"
					if host.uid != "0" && canSudo && (require || prefer) {
						want += "yes"
					}
					if err != nil || res.Stdout != want+"\n" || caps.CanSudo != canSudo {
						t.Fatalf("capabilities=%+v, payload=%+v, err=%v, want %q", caps, res, err, want+"\n")
					}
				})
			}
		}
	}
}

func TestPreflightExecFramingAndRedaction(t *testing.T) {
	const secret = "private'secret"
	for _, tc := range []struct {
		name, mode, want string
		code             int
		wantExecError    bool
	}{
		{"missing CAPS success", "no caps", "invalid capability probe output", 0, false},
		{"missing CAPS failure", "no caps", "capability probe exited with status 19", 19, false},
		{"unanchored CAPS begin", "bad begin", "invalid capability probe output", 0, false},
		{"unanchored CAPS end", "bad end", "invalid capability probe output", 0, false},
		{"missing BODY success", "no body", "incomplete payload frame", 0, false},
		{"missing BODY failure", "no body", "command exited with status 19", 19, true},
		{"unanchored BODY", "bad body", "incomplete payload frame", 0, false},
		{"unsupported architecture redaction", "unsupported", "unsupported machine architecture", 0, false},
		{"banner and payload exit 255", "body", "command exited with status 255", 255, true},
		{"successful payload preserves frame-like text", "body", "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := PreflightExecRequest{Script: "printf '%s' \"$1\"", Args: []string{secret},
				Redact: []string{secret}, RequirePrivilege: true, Stdin: strings.NewReader("stdin\n")}
			tr := &shellTransport{name: "test " + secret}
			tr.run = func(_ context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
				if argv[2] != preflightExecScript || len(argv[4]) != 32 || !slices.Equal(argv[8:], []string{req.Script, secret}) || stdin != req.Stdin {
					t.Fatalf("bootstrap did not pass the payload arguments and stdin through: %q", argv)
				}
				nonce := argv[4]
				frame := preflightTestCaps(nonce)
				switch tc.mode {
				case "no caps":
					frame = secret + "\n"
				case "bad begin":
					frame = "banner" + frame
				case "bad end":
					frame = strings.Replace(frame, "\n---RP-"+nonce+"-CAPS-END", " ---RP-"+nonce+"-CAPS-END", 1)
				case "bad body":
					frame += "banner---RP-" + nonce + "-BODY-BEGIN---\n"
				case "unsupported":
					frame = strings.Replace(frame, "x86_64", secret, 1)
				case "body":
					frame = "login banner\n" + frame + "---RP-" + nonce + "-BODY-BEGIN---\n" + secret + "\n---RP-" + nonce + "-PRIV-DENIED---\n"
				}
				_, outErr := io.WriteString(stdout, frame)
				_, stderrErr := io.WriteString(stderr, secret)
				return tc.code, errors.Join(outErr, stderrErr)
			}
			caps, res, err := tr.PreflightExec(t.Context(), req)
			if tc.want == "" {
				if err != nil || caps.Arch != "x64" || !strings.HasPrefix(res.Stdout, secret+"\n---RP-") {
					t.Fatalf("capabilities=%+v, payload=%+v, err=%v", caps, res, err)
				}
				return
			}
			var diagnostic *ExecError
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), secret) ||
				strings.Contains(err.Error(), "CAPS-BEGIN") || errors.As(err, &diagnostic) != tc.wantExecError {
				t.Fatalf("invalid error: %v", err)
			}
			if diagnostic != nil {
				wantCommand := shellJoin([]string{"sudo", "-n", "--", "sh", "-c", req.Script, "--", "[REDACTED]"})
				if diagnostic.Command != wantCommand || diagnostic.ExitCode != tc.code ||
					diagnostic.Stderr != "[REDACTED]" || (tc.mode == "no body" && diagnostic.Stdout != "") {
					t.Fatalf("invalid payload diagnostic: %+v", diagnostic)
				}
			}
		})
	}
}

func TestPreflightExecColdPrivilegeEnforcement(t *testing.T) {
	const secret = "private host"
	for _, tc := range []struct {
		name, want string
		hasBody    bool
		code       int
		runErr     error
		wantCode   int
	}{
		{name: "unexpected payload", hasBody: true, want: "requires elevated privileges", wantCode: -1},
		{name: "missing body with exit status", code: 19, want: "command exited with status 19", wantCode: 19},
		{name: "missing body with transport error", code: -1, runErr: errors.New("connection lost"), want: "command transport: connection lost", wantCode: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &shellTransport{name: secret}
			tr.run = func(_ context.Context, argv []string, _ io.Reader, stdout, stderr io.Writer) (int, error) {
				nonce := argv[4]
				frame := strings.Replace(preflightTestCaps(nonce), "\nyes\nyes\n", "\nyes\nno\n", 1)
				if tc.hasBody {
					frame += "---RP-" + nonce + "-BODY-BEGIN---\npayload\n"
				}
				_, outErr := io.WriteString(stdout, frame)
				_, stderrErr := io.WriteString(stderr, secret)
				return tc.code, errors.Join(tc.runErr, outErr, stderrErr)
			}
			caps, res, err := tr.PreflightExec(t.Context(), PreflightExecRequest{
				Script: "true", RequirePrivilege: true, Redact: []string{secret},
			})
			if caps.CanSudo || caps.RemoteUID != 1000 || res != (ExecResult{ExitCode: tc.wantCode}) ||
				err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), secret) {
				t.Fatalf("capabilities=%+v, payload=%+v, err=%v", caps, res, err)
			}
		})
	}
}

type preflightObservedContext struct {
	context.Context
	checked chan struct{}
	once    sync.Once
}

func (c *preflightObservedContext) Err() error {
	err := c.Context.Err()
	c.once.Do(func() { close(c.checked) })
	return err
}

func TestPreflightExecCanceledWaitingForColdLock(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	observed := &preflightObservedContext{Context: ctx, checked: make(chan struct{})}
	tr := &shellTransport{name: "test"}
	tr.run = func(context.Context, []string, io.Reader, io.Writer, io.Writer) (int, error) {
		t.Error("canceled request started the capability probe")
		return -1, context.Canceled
	}
	tr.mu.Lock()
	var wg sync.WaitGroup
	wg.Go(func() {
		caps, res, err := tr.PreflightExec(observed, PreflightExecRequest{Script: "true", Redact: []string{"canceled"}})
		if caps != (HostCapabilities{}) || res != (ExecResult{ExitCode: -1}) ||
			!errors.Is(err, context.Canceled) || err.Error() != "context [REDACTED]" {
			t.Errorf("canceled preflight capabilities=%+v, result=%+v, err=%v", caps, res, err)
		}
	})
	<-observed.checked
	cancel()
	tr.mu.Unlock()
	wg.Wait()
}

func TestPreflightExecValidationAndTransportError(t *testing.T) {
	const secret = "sensitive context detail"
	tr := &shellTransport{name: "test", run: func(_ context.Context, _ []string, _ io.Reader, _, _ io.Writer) (int, error) {
		return -1, fmt.Errorf("%s: %w", secret, context.Canceled)
	}}
	if _, _, err := tr.PreflightExec(t.Context(), PreflightExecRequest{}); err == nil || err.Error() != "set Script" {
		t.Fatalf("empty script returned %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := tr.PreflightExec(ctx, PreflightExecRequest{Script: "true"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context returned %v", err)
	}
	if runtime.GOOS != "linux" {
		tr.requireLocalLinux = true
		if _, _, err := tr.PreflightExec(t.Context(), PreflightExecRequest{Script: "true"}); err == nil || !strings.Contains(err.Error(), "local mode requires Linux") {
			t.Fatalf("local platform check returned %v", err)
		}
		tr.requireLocalLinux = false
	}
	_, res, err := tr.PreflightExec(t.Context(), PreflightExecRequest{Script: "true", Redact: []string{secret}})
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), secret) || res.ExitCode != -1 {
		t.Fatalf("transport error = %v, result = %+v", err, res)
	}
}

func TestFakeTransportPreflightExecRecordsOneCall(t *testing.T) {
	fake := &FakeTransport{Name: "test"}
	fake.ExecFunc = func(_ context.Context, req ExecRequest) (ExecResult, error) {
		if !req.AsRoot || req.Script != "true" || !slices.Equal(req.Args, []string{"arg"}) || len(fake.Calls()) != 2 {
			t.Fatalf("unexpected fake payload: %+v", req)
		}
		return ExecResult{Stdout: "payload"}, nil
	}
	req := PreflightExecRequest{Script: "true", Args: []string{"arg"}, RequirePrivilege: true, PreferRoot: true}
	if _, _, err := fake.PreflightExec(t.Context(), req); err == nil || !strings.Contains(err.Error(), "requires elevated privileges") {
		t.Fatalf("fake accepted an unprivileged request: %v", err)
	}
	fake.PreflightFunc = func(_ context.Context, require bool) (HostCapabilities, error) {
		if !require {
			t.Fatal("fake preflight was missing RequirePrivilege")
		}
		return HostCapabilities{CanSudo: true}, nil
	}
	if caps, res, err := fake.PreflightExec(t.Context(), req); err != nil || !caps.CanSudo || res.Stdout != "payload" {
		t.Fatalf("fake returned %+v, %+v, %v", caps, res, err)
	}
	fake.PreflightExecFunc = func(_ context.Context, got PreflightExecRequest) (HostCapabilities, ExecResult, error) {
		if !got.PreferRoot || !got.RequirePrivilege || got.Script != req.Script {
			t.Fatalf("fake custom handler received %+v", got)
		}
		return HostCapabilities{}, ExecResult{Stdout: "custom"}, nil
	}
	if _, res, err := fake.PreflightExec(t.Context(), req); err != nil || res.Stdout != "custom" {
		t.Fatalf("fake custom probe returned %+v, %v", res, err)
	}
	calls := fake.Calls()
	if len(calls) != 3 || calls[0].Request.AsRoot || !calls[1].Request.AsRoot || calls[2].Request.AsRoot {
		t.Fatalf("fake privileges or call count: %+v", calls)
	}
	for _, call := range calls {
		if call.Method != "PreflightExec" || !call.PreferRoot || !call.RequirePrivilege {
			t.Fatalf("unexpected fake call: %+v", call)
		}
	}
}

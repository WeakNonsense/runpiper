package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/WeakNonsense/runpiper/internal/config"
)

type ExecRequest struct {
	Command  []string
	Script   string
	Args     []string
	Cwd      string
	Env      map[string]string
	UnsetEnv []string
	Stdin    io.Reader
	AsRoot   bool
	AsUser   string
	Redact   []string
}

type ExecResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// ExecError reports a nonzero exit from a command, with secrets removed.
type ExecError struct {
	Command  string
	ExitCode int
	Stdout   string
	Stderr   string
}

func (e *ExecError) Error() string {
	message := fmt.Sprintf("command exited with status %d: %s", e.ExitCode, e.Command)
	if detail := strings.TrimSpace(e.Stderr); detail != "" {
		message += "\nstderr: " + detail
	}
	if detail := strings.TrimSpace(e.Stdout); detail != "" {
		message += "\nstdout: " + detail
	}
	return message
}

type HostCapabilities struct {
	OS         string
	Arch       string
	RemoteUID  int
	RemoteUser string
	CanSudo    bool
	HasRunuser bool
}

type Transport interface {
	HostName() string
	Preflight(ctx context.Context, requirePrivilege bool) (HostCapabilities, error)
	Exec(ctx context.Context, req ExecRequest) (ExecResult, error)
	ExecStream(ctx context.Context, req ExecRequest, stdout, stderr io.Writer) error
	UploadFile(ctx context.Context, localPath, remotePath string, mode fs.FileMode, asRoot bool) error
	Close() error
}

func New(host config.HostSpec) (Transport, error) {
	if host.Local == (host.SSH != "") {
		return nil, fmt.Errorf("host %q must set exactly one of local or ssh", host.Name)
	}
	if host.Local {
		local := &LocalTransport{}
		local.shellTransport = shellTransport{name: host.Name, sudo: host.Sudo, run: runProcess, requireLocalLinux: true}
		return local, nil
	}
	return newSSH(host)
}

func ShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func shellJoin(argv []string) string {
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		quoted[i] = ShellQuote(arg)
	}
	return strings.Join(quoted, " ")
}

func Redact(text string, secrets []string) string {
	if len(secrets) == 0 {
		return text
	}
	return secretReplacer(secrets).Replace(text)
}

func secretReplacer(secrets []string) *strings.Replacer {
	sorted := slices.Clone(secrets)
	slices.SortStableFunc(sorted, func(a, b string) int { return len(b) - len(a) })
	pairs := make([]string, 0, 2*len(sorted))
	for _, secret := range sorted {
		if secret != "" {
			pairs = append(pairs, secret, "[REDACTED]")
		}
	}
	return strings.NewReplacer(pairs...)
}

func NormalizeArch(machine string) (string, error) {
	switch strings.TrimSpace(machine) {
	case "x86_64", "amd64":
		return "x64", nil
	case "aarch64", "arm64":
		return "arm64", nil
	case "armv7l", "armhf":
		return "arm", nil
	default:
		return "", fmt.Errorf("unsupported machine architecture %q", machine)
	}
}

func BuildCurlAuthConfig(rawToken string) (string, error) {
	if strings.ContainsAny(rawToken, "\r\n") {
		return "", errors.New("download token contains a line break")
	}

	header := rawToken
	switch lower := strings.ToLower(rawToken); {
	case strings.HasPrefix(lower, "authorization:"):
	case strings.HasPrefix(lower, "bearer "), strings.HasPrefix(lower, "token "):
		header = "Authorization: " + rawToken
	default:
		header = "Authorization: Bearer " + rawToken
	}
	escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(header)
	return "header = \"" + escaped + "\"\n", nil
}

var (
	accountPattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	envKeyPattern  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

func validateRequest(req ExecRequest) error {
	switch {
	case (len(req.Command) == 0) == (req.Script == ""):
		return errors.New("set exactly one of Command or Script")
	case len(req.Command) != 0 && req.Command[0] == "":
		return errors.New("command executable is empty")
	case req.Script == "" && len(req.Args) != 0:
		return errors.New("positional arguments require Script")
	case req.AsRoot && req.AsUser != "":
		return errors.New("AsRoot and AsUser are mutually exclusive")
	case req.AsUser != "" && !accountPattern.MatchString(req.AsUser):
		return errors.New("invalid AsUser account name")
	}
	for key := range req.Env {
		if !envKeyPattern.MatchString(key) {
			return errors.New("invalid environment variable name")
		}
	}
	for _, key := range req.UnsetEnv {
		if !envKeyPattern.MatchString(key) {
			return errors.New("invalid environment variable name to unset")
		}
	}
	return nil
}

func buildCommand(req ExecRequest, caps HostCapabilities) []string {
	argv := req.Command
	if req.Script != "" {
		argv = append([]string{"sh", "-c", req.Script, "--"}, req.Args...)
	}

	switchUser := req.AsUser != "" && req.AsUser != caps.RemoteUser
	if req.AsUser != "" || req.Cwd != "" || len(req.Env) != 0 || len(req.UnsetEnv) != 0 {
		script := targetShell(req)
		switch {
		case switchUser && caps.HasRunuser:
			argv = append([]string{"runuser", "-u", req.AsUser, "--", "sh", "-c", script, "--"}, argv...)
		case switchUser:
			argv = append([]string{"su", "-s", "/bin/sh", req.AsUser, "-c", `exec "$@"`, "sh", "--", "sh", "-c", script, "--"}, argv...)
		default:
			argv = append([]string{"sh", "-c", script, "--"}, argv...)
		}
	}
	if (req.AsRoot || switchUser) && caps.RemoteUID != 0 {
		argv = append([]string{"sudo", "-n", "--"}, argv...)
	}
	return argv
}

func targetShell(req ExecRequest) string {
	var script strings.Builder
	if req.AsUser != "" {
		user := ShellQuote(req.AsUser)
		script.WriteString("export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin\n")
		fmt.Fprintf(&script, `if home=$(getent passwd %s 2>/dev/null) && [ -n "$home" ]; then
	home=${home%%:*}
	HOME=${home##*:}
else
	HOME=~%s
fi
case "$HOME" in /*) ;; *) printf 'cannot resolve target user home\n' >&2; exit 1 ;; esac
export HOME USER=%s LOGNAME=%s
`, user, req.AsUser, user, user)
	}
	if req.Cwd != "" {
		fmt.Fprintf(&script, "CDPATH= cd -- %s || exit $?\n", ShellQuote(req.Cwd))
	} else if req.AsUser != "" {
		script.WriteString("CDPATH= cd -- \"$HOME\" 2>/dev/null || CDPATH= cd / || exit $?\n")
	}
	unset := slices.Clone(req.UnsetEnv)
	slices.Sort(unset)
	for _, key := range slices.Compact(unset) {
		fmt.Fprintf(&script, "unset -v %s\n", key)
	}
	for _, key := range slices.Sorted(maps.Keys(req.Env)) {
		fmt.Fprintf(&script, "export %s=%s\n", key, ShellQuote(req.Env[key]))
	}
	script.WriteString(`exec "$@"`)
	return script.String()
}

const preflightScript = `set -e
os=$(uname -s)
printf '%s\n' "$os"
[ "$os" = Linux ] || exit 0
uname -m
uid=$(id -u)
printf '%s\n' "$uid"
id -un
if command -v runuser >/dev/null 2>&1; then printf 'yes\n'; else printf 'no\n'; fi
if [ "$uid" = 0 ] || { [ "$1" = true ] && sudo -n true >/dev/null 2>&1; }; then
	printf 'yes\n'
else
	printf 'no\n'
fi`

type shellTransport struct {
	name              string
	sudo              bool
	run               func(context.Context, []string, io.Reader, io.Writer, io.Writer) (int, error)
	requireLocalLinux bool

	mu   sync.Mutex
	caps *HostCapabilities
}

func (t *shellTransport) HostName() string { return t.name }

func (t *shellTransport) Preflight(ctx context.Context, requirePrivilege bool) (HostCapabilities, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return HostCapabilities{}, err
	}
	if t.requireLocalLinux && runtime.GOOS != "linux" {
		return HostCapabilities{}, fmt.Errorf("host %q preflight: local mode requires Linux (expected Linux, got %q)", t.name, runtime.GOOS)
	}
	if t.caps == nil {
		var stdout, stderr bytes.Buffer
		argv := []string{"sh", "-c", preflightScript, "--", strconv.FormatBool(t.sudo)}
		code, err := t.run(ctx, argv, nil, &stdout, &stderr)
		if err == nil && code != 0 {
			err = fmt.Errorf("capability probe exited with status %d", code)
		}
		if err != nil {
			err = t.commandError(argv, code, err, nil, "", stderr.String())
			return HostCapabilities{}, fmt.Errorf("host %q preflight: %w", t.name, err)
		}
		caps, err := parseCapabilities(stdout.String())
		if err != nil {
			return HostCapabilities{}, fmt.Errorf("host %q preflight: %w", t.name, err)
		}
		t.caps = &caps
	}

	if requirePrivilege && !t.caps.CanSudo {
		return *t.caps, t.privilegeError()
	}
	return *t.caps, nil
}

func parseCapabilities(output string) (HostCapabilities, error) {
	lines := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
	if lines[0] != "Linux" {
		return HostCapabilities{}, fmt.Errorf("expected Linux, got %q", lines[0])
	}
	if len(lines) != 6 || lines[3] == "" ||
		(lines[4] != "yes" && lines[4] != "no") || (lines[5] != "yes" && lines[5] != "no") {
		return HostCapabilities{}, errors.New("invalid capability probe output")
	}
	arch, err := NormalizeArch(lines[1])
	if err != nil {
		return HostCapabilities{}, err
	}
	uid, err := strconv.Atoi(lines[2])
	if err != nil || uid < 0 {
		return HostCapabilities{}, fmt.Errorf("invalid host UID %q", lines[2])
	}
	return HostCapabilities{
		OS: lines[0], Arch: arch, RemoteUID: uid, RemoteUser: lines[3],
		HasRunuser: lines[4] == "yes", CanSudo: uid == 0 || lines[5] == "yes",
	}, nil
}

func (t *shellTransport) privilegeError() error {
	return fmt.Errorf("host %q requires elevated privileges: enable passwordless sudo with sudo: true, or connect as root", t.name)
}

func (t *shellTransport) prepare(ctx context.Context, req ExecRequest) ([]string, error) {
	if err := validateRequest(req); err != nil {
		return nil, err
	}
	caps, err := t.Preflight(ctx, false)
	if err != nil {
		if message := Redact(err.Error(), req.Redact); message != err.Error() {
			return nil, errors.New(message)
		}
		return nil, err
	}
	if (req.AsRoot || (req.AsUser != "" && req.AsUser != caps.RemoteUser)) && caps.RemoteUID != 0 && !caps.CanSudo {
		return nil, t.privilegeError()
	}
	return buildCommand(req, caps), nil
}

func (t *shellTransport) commandError(argv []string, code int, err error, secrets []string, stdout, stderr string) error {
	if err != nil {
		message := fmt.Sprintf("host %q command transport: %v", t.name, err)
		if detail := strings.TrimSpace(stderr); detail != "" {
			message += "\nstderr: " + detail
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("%s: %w", Redact(message, secrets), err)
		}
		return errors.New(Redact(message, secrets))
	}
	if code == 0 {
		return nil
	}
	// Redact before shell quoting so quoting cannot split a secret across tokens.
	redactor := secretReplacer(secrets)
	args := slices.Clone(argv)
	for i, arg := range args {
		args[i] = redactor.Replace(arg)
	}
	return &ExecError{
		Command: redactor.Replace(shellJoin(args)), ExitCode: code,
		Stdout: redactor.Replace(stdout), Stderr: redactor.Replace(stderr),
	}
}

func (t *shellTransport) Exec(ctx context.Context, req ExecRequest) (ExecResult, error) {
	argv, err := t.prepare(ctx, req)
	if err != nil {
		return ExecResult{ExitCode: -1}, err
	}

	var stdout, stderr bytes.Buffer
	code, runErr := t.run(ctx, argv, req.Stdin, &stdout, &stderr)
	result := ExecResult{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: code}
	return result, t.commandError(argv, code, runErr, req.Redact, result.Stdout, result.Stderr)
}

func (t *shellTransport) ExecStream(ctx context.Context, req ExecRequest, stdout, stderr io.Writer) error {
	argv, err := t.prepare(ctx, req)
	if err != nil {
		return err
	}
	var mu sync.Mutex
	out := &streamOutput{mu: &mu, dest: stdout}
	errOut := &streamOutput{mu: &mu, dest: stderr}
	code, runErr := t.run(ctx, argv, req.Stdin, out, errOut)
	return t.commandError(argv, code, runErr, req.Redact, out.diagnostic(), errOut.diagnostic())
}

const diagnosticLimit = 8192

type streamOutput struct {
	mu       *sync.Mutex
	dest     io.Writer
	buf      bytes.Buffer
	overflow bool
}

func (w *streamOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if !w.overflow {
		if w.buf.Len()+len(p) > diagnosticLimit {
			w.overflow = true
			w.buf.Reset()
		} else {
			_, _ = w.buf.Write(p)
		}
	}
	if w.dest != nil {
		return w.dest.Write(p)
	}
	return len(p), nil
}

func (w *streamOutput) diagnostic() string {
	if w.overflow {
		return "[stream output exceeded diagnostic limit]"
	}
	return w.buf.String()
}

const uploadScript = `set -eu
dest=$1
case "$dest" in
	*/*) part=${dest%/*}/.${dest##*/}.part.$$ ;;
	*) part=./.$dest.part.$$ ;;
esac
umask 077
set -C
exec 3>"$part"
trap 'rm -f -- "$part"' EXIT
trap 'exit 1' HUP INT TERM
cat >&3
exec 3>&-
if [ "$(wc -c < "$part")" -ne "$3" ]; then
	printf 'incomplete upload\n' >&2
	exit 1
fi
chmod -- "$2" "$part"
mv -fT -- "$part" "$dest"
trap - EXIT
`

func (t *shellTransport) UploadFile(ctx context.Context, localPath, remotePath string, mode fs.FileMode, asRoot bool) error {
	if remotePath == "" || strings.HasSuffix(remotePath, "/") {
		return errors.New("upload destination must name a file")
	}
	file, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("open upload source: %w", err)
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("stat upload source: %w", err)
	}
	if !info.Mode().IsRegular() {
		return errors.New("upload source must be a regular file")
	}
	_, err = t.Exec(ctx, ExecRequest{
		Script: uploadScript, Stdin: file, AsRoot: asRoot,
		Args: []string{remotePath, fmt.Sprintf("%04o", mode.Perm()), strconv.FormatInt(info.Size(), 10)},
	})
	return err
}

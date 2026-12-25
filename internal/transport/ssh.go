package transport

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/WeakNonsense/runpiper/internal/config"
)

type SSHTransport struct {
	shellTransport

	tmpDir    string
	args      []string
	closeOnce sync.Once
	closeErr  error
}

func sshSupportsControlMaster() bool { return runtime.GOOS != "windows" }

func newSSH(host config.HostSpec) (*SSHTransport, error) {
	var tmpDir string
	if sshSupportsControlMaster() {
		var err error
		tmpDir, err = os.MkdirTemp("/tmp", "rp-")
		if err != nil {
			return nil, fmt.Errorf("create SSH control directory: %w", err)
		}
	}
	t := &SSHTransport{tmpDir: tmpDir, args: sshArgs(host, tmpDir)}
	t.shellTransport = shellTransport{name: host.Name, sudo: host.Sudo, run: t.runSSH}
	return t, nil
}

func sshArgs(host config.HostSpec, tmpDir string) []string {
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=15",
	}
	if tmpDir != "" {
		args = append(args, "-o", "ControlMaster=auto", "-o", "ControlPersist=60", "-o", "ControlPath="+path.Join(tmpDir, "%C"))
	} else {
		args = append(args, "-o", "ControlMaster=no", "-o", "ControlPersist=no", "-o", "ControlPath=none")
	}
	args = append(args,
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-T",
	)
	for _, option := range host.SSHOptions {
		args = append(args, "-o", option)
	}
	if host.Port != 0 {
		args = append(args, "-p", strconv.Itoa(host.Port))
	}
	return append(args, "--", host.SSH)
}

func (t *SSHTransport) runSSH(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	// A remote exit of 255 otherwise looks identical to an OpenSSH failure.
	nonce := rand.Text()
	argv = append([]string{"sh", "-c", exitStatusScript, "--", nonce}, argv...)
	args := append([]string{"ssh"}, t.args...)
	args = append(args, shellJoin(argv))
	diagnostic := &sshStderr{dest: stderr, marker: []byte("\x1e" + nonce + "\x1f")}
	code, err := runProcess(ctx, args, stdin, stdout, diagnostic)
	if len(diagnostic.pending) != 0 {
		err = errors.Join(err, diagnostic.forward(diagnostic.pending))
	}
	if err == nil && code == 255 && !diagnostic.remoteExit {
		err = errors.New("ssh exited with status 255")
	}
	return code, err
}

const exitStatusScript = `nonce=$1
shift
("$@")
code=$?
if [ "$code" -eq 255 ]; then printf '\036%s\037' "$nonce" >&2; fi
exit "$code"`

// sshStderr strips the exit marker without delaying ordinary streamed output.
type sshStderr struct {
	dest       io.Writer
	marker     []byte
	pending    []byte
	remoteExit bool
}

func (w *sshStderr) Write(p []byte) (int, error) {
	n := len(p)
	if len(w.pending) != 0 {
		p = append(w.pending, p...)
		w.pending = nil
	}
	for len(p) != 0 {
		start := bytes.IndexByte(p, w.marker[0])
		if start == -1 {
			return n, w.forward(p)
		}
		if err := w.forward(p[:start]); err != nil {
			return 0, err
		}
		p = p[start:]
		switch {
		case bytes.HasPrefix(p, w.marker):
			w.remoteExit = true
			p = p[len(w.marker):]
		case bytes.HasPrefix(w.marker, p):
			w.pending = bytes.Clone(p)
			return n, nil
		default:
			if err := w.forward(p[:1]); err != nil {
				return 0, err
			}
			p = p[1:]
		}
	}
	return n, nil
}

func (w *sshStderr) forward(p []byte) error {
	if w.dest == nil || len(p) == 0 {
		return nil
	}
	n, err := w.dest.Write(p)
	if err == nil && n != len(p) {
		return io.ErrShortWrite
	}
	return err
}

func (t *SSHTransport) Close() error {
	if t.tmpDir == "" {
		return nil
	}
	t.closeOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		args := append([]string{"-O", "exit"}, t.args...)
		output, err := exec.CommandContext(ctx, "ssh", args...).CombinedOutput()
		if err != nil {
			// There is no master to close before the first successful connection.
			entries, readErr := os.ReadDir(t.tmpDir)
			if readErr != nil || len(entries) != 0 {
				t.closeErr = fmt.Errorf("close SSH master for host %q: %w: %s", t.name, err, strings.TrimSpace(string(output)))
			}
		}
		t.closeErr = errors.Join(t.closeErr, os.RemoveAll(t.tmpDir))
	})
	return t.closeErr
}

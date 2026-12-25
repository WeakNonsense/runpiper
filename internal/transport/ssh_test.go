package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WeakNonsense/runpiper/internal/config"
)

func TestMain(m *testing.M) {
	switch os.Getenv("RP_SSH_TEST_HELPER") {
	case "1":
		code, err := runSSHTestHelper(os.Args[1:])
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(code)
	case "binary":
		if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		for i := range 20 {
			if _, err := fmt.Fprintf(os.Stderr, "stderr-line-%d\n", i); err != nil {
				os.Exit(1)
			}
		}
		os.Exit(0)
	case "block":
		_, _ = io.WriteString(os.Stdout, "ready\n")
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runSSHTestHelper(args []string) (int, error) {
	if len(args) == 0 {
		return 1, errors.New("missing ssh arguments")
	}
	if args[0] == "-O" {
		return 0, os.WriteFile(os.Getenv("RP_TEST_CLOSE"), []byte(strings.Join(args, "\n")+"\n"), 0o600)
	}
	// The wrapper places the nonce between the exit script and the remote command.
	command := args[len(args)-1]
	rest, ok := strings.CutPrefix(command, shellJoin([]string{"sh", "-c", exitStatusScript, "--"})+" '")
	if !ok {
		return 1, fmt.Errorf("missing SSH exit wrapper in %q", command)
	}
	nonce, command, ok := strings.Cut(rest, "' ")
	if !ok || nonce == "" {
		return 1, fmt.Errorf("missing SSH exit nonce in %q", rest)
	}
	switch command {
	case shellJoin([]string{"sh", "-c", preflightScript, "--", "false"}):
		_, err := io.WriteString(os.Stdout, "Linux\naarch64\n0\nroot\nyes\nyes\n")
		return 0, err
	case shellJoin([]string{"sh", "-c", sshTestScript, "--", sshTestArg}):
		input, err := io.ReadAll(os.Stdin)
		if err != nil {
			return 1, err
		}
		if string(input) != sshTestInput+"\n" {
			return 1, fmt.Errorf("unexpected stdin %q", input)
		}
		_, outErr := io.WriteString(os.Stdout, sshTestArg)
		_, err = io.WriteString(os.Stderr, strings.TrimSuffix(string(input), "\n"))
		return 23, errors.Join(outErr, err)
	case shellJoin([]string{"sh", "-c", sshTestRemoteExit255, "--"}):
		_, err := io.WriteString(os.Stderr, "remote error\x1e"+nonce+"\x1f")
		return 255, err
	case shellJoin([]string{"disconnect-marker"}):
		_, err := io.WriteString(os.Stderr, "connection lost\n")
		return 255, err
	default:
		return 1, fmt.Errorf("unexpected remote command %q", command)
	}
}

func TestSSHTransportNativeExecution(t *testing.T) {
	bin := t.TempDir()
	sshBinaryName := "ssh"
	if runtime.GOOS == "windows" {
		sshBinaryName = "ssh.exe"
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(executable)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := os.OpenFile(filepath.Join(bin, sshBinaryName), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		t.Fatal(errors.Join(err, src.Close()))
	}
	_, copyErr := io.Copy(dst, src)
	// Close both files before executing the copy on Windows.
	if err := errors.Join(copyErr, dst.Close(), src.Close()); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("RP_SSH_TEST_HELPER", "1")
	closeLog := filepath.Join(bin, "close.log")
	t.Setenv("RP_TEST_CLOSE", closeLog)

	host := config.HostSpec{Name: "host", SSH: "user@alias"}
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
	if runtime.GOOS == "windows" && (ssh.tmpDir != "" || !slices.Equal(ssh.args, sshArgs(host, ""))) {
		t.Fatalf("Windows SSH control directory = %q, args = %q", ssh.tmpDir, ssh.args)
	}
	caps, err := tr.Preflight(t.Context(), true)
	want := HostCapabilities{OS: "Linux", Arch: "arm64", RemoteUser: "root", HasRunuser: true, CanSudo: true}
	if err != nil || caps != want {
		t.Fatalf("Preflight = %+v, %v; want %+v", caps, err, want)
	}
	testSSHExecution(t, tr)
	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		if _, err := os.Stat(closeLog); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Close invoked ssh -O exit or could not check close log: %v", err)
		}
	}
}

type signalWriter struct {
	once sync.Once
	ch   chan struct{}
}

func (w *signalWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		w.once.Do(func() { close(w.ch) })
	}
	return len(p), nil
}

func TestRunProcessBinaryAndCancel(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("large binary stdin and multiline stderr", func(t *testing.T) {
		t.Setenv("RP_SSH_TEST_HELPER", "binary")
		payload := make([]byte, 128*1024)
		for i := range payload {
			payload[i] = byte(i % 256)
		}
		var stdout, stderr bytes.Buffer
		code, err := runProcess(t.Context(), []string{executable}, bytes.NewReader(payload), &stdout, &stderr)
		if err != nil || code != 0 {
			t.Fatalf("runProcess = %d, %v", code, err)
		}
		if !bytes.Equal(stdout.Bytes(), payload) {
			t.Fatalf("stdout length = %d, want %d with identical bytes", stdout.Len(), len(payload))
		}
		if got := strings.Count(stderr.String(), "\n"); got != 20 {
			t.Fatalf("stderr lines = %d, want 20", got)
		}
	})

	t.Run("cancel streaming child", func(t *testing.T) {
		t.Setenv("RP_SSH_TEST_HELPER", "block")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ready := &signalWriter{ch: make(chan struct{})}
		go func() {
			<-ready.ch
			cancel()
		}()
		code, err := runProcess(ctx, []string{executable}, nil, ready, nil)
		if !errors.Is(err, context.Canceled) || code != -1 {
			t.Fatalf("runProcess = %d, %v; want -1, context.Canceled", code, err)
		}
	})
}

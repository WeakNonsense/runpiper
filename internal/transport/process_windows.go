//go:build windows

package transport

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
	modkernel32          = syscall.NewLazyDLL("kernel32.dll")
	procCreateNamedPipeW = modkernel32.NewProc("CreateNamedPipeW")
	procCreateFileW      = modkernel32.NewProc("CreateFileW")
)

const (
	pipeAccessInbound         = 0x00000001
	pipeAccessOutbound        = 0x00000002
	pipeTypeByte              = 0x00000000
	pipeReadmodeByte          = 0x00000000
	pipeWait                  = 0x00000000
	pipeRejectRemoteClient    = 0x00000008
	fileFlagOverlapped        = 0x40000000
	fileFlagFirstPipeInstance = 0x00080000
	pipeBufferSize            = 65536
)

// makeOverlappedPipe creates a unidirectional named pipe with FILE_FLAG_OVERLAPPED on both ends.
// Win32-OpenSSH uses ReadFileEx/WriteFileEx on PIPE stdio handles, which hangs on the
// non-overlapped anonymous pipes created by Go's os/exec (PowerShell/Win32-OpenSSH#1427).
func makeOverlappedPipe(forChildWrite bool) (parent *os.File, child *os.File, err error) {
	name := fmt.Sprintf(`\\.\pipe\runpiper-%d-%s`, os.Getpid(), rand.Text())
	nameUTF16, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return nil, nil, err
	}

	openMode := uint32(pipeAccessOutbound | fileFlagOverlapped | fileFlagFirstPipeInstance)
	childAccess := uint32(syscall.GENERIC_READ)
	if forChildWrite {
		openMode = uint32(pipeAccessInbound | fileFlagOverlapped | fileFlagFirstPipeInstance)
		childAccess = uint32(syscall.GENERIC_WRITE)
	}

	// Both handles are created non-inheritable; Go's syscall.StartProcess duplicates only
	// cmd.Stdin/Stdout/Stderr into PROC_THREAD_ATTRIBUTE_HANDLE_LIST, preventing leaks across
	// concurrent child spawns.
	hServer, _, e1 := procCreateNamedPipeW.Call(
		uintptr(unsafe.Pointer(nameUTF16)),
		uintptr(openMode),
		uintptr(pipeTypeByte|pipeReadmodeByte|pipeWait|pipeRejectRemoteClient),
		1,
		pipeBufferSize,
		pipeBufferSize,
		0,
		0,
	)
	if syscall.Handle(hServer) == syscall.InvalidHandle {
		return nil, nil, fmt.Errorf("create overlapped pipe: %w", e1)
	}

	hClient, _, e2 := procCreateFileW.Call(
		uintptr(unsafe.Pointer(nameUTF16)),
		uintptr(childAccess),
		0,
		0,
		uintptr(syscall.OPEN_EXISTING),
		uintptr(fileFlagOverlapped),
		0,
	)
	if syscall.Handle(hClient) == syscall.InvalidHandle {
		_ = syscall.CloseHandle(syscall.Handle(hServer))
		return nil, nil, fmt.Errorf("connect overlapped pipe: %w", e2)
	}

	return os.NewFile(hServer, name+"-parent"), os.NewFile(hClient, name+"-child"), nil
}

func runProcess(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	inParent, inChild, err := makeOverlappedPipe(false)
	if err != nil {
		return -1, err
	}
	outParent, outChild, err := makeOverlappedPipe(true)
	if err != nil {
		_ = inParent.Close()
		_ = inChild.Close()
		return -1, err
	}
	errParent, errChild, err := makeOverlappedPipe(true)
	if err != nil {
		_ = inParent.Close()
		_ = inChild.Close()
		_ = outParent.Close()
		_ = outChild.Close()
		return -1, err
	}

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.WaitDelay = processWaitDelay
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inChild, outChild, errChild

	if err := cmd.Start(); err != nil {
		_ = inParent.Close()
		_ = inChild.Close()
		_ = outParent.Close()
		_ = outChild.Close()
		_ = errParent.Close()
		_ = errChild.Close()
		return -1, err
	}
	_ = inChild.Close()
	_ = outChild.Close()
	_ = errChild.Close()

	var stdinDone chan struct{}
	if stdin == nil {
		_ = inParent.Close()
	} else {
		stdinDone = make(chan struct{})
		go func() {
			defer close(stdinDone)
			_, _ = io.Copy(inParent, stdin)
			_ = inParent.Close()
		}()
	}

	outDst := stdout
	if outDst == nil {
		outDst = io.Discard
	}
	errDst := stderr
	if errDst == nil {
		errDst = io.Discard
	}

	var outErr, errErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, outErr = io.Copy(outDst, outParent)
		_ = outParent.Close()
	}()
	go func() {
		defer wg.Done()
		_, errErr = io.Copy(errDst, errParent)
		_ = errParent.Close()
	}()

	waitErr := cmd.Wait()
	_ = inParent.Close()

	outputDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(outputDone)
	}()

	var ioTimeoutErr error
	timer := time.NewTimer(processWaitDelay)
	select {
	case <-outputDone:
		if stdinDone != nil {
			select {
			case <-stdinDone:
			case <-timer.C:
			}
		}
		timer.Stop()
	case <-timer.C:
		_ = outParent.Close()
		_ = errParent.Close()
		<-outputDone
		ioTimeoutErr = exec.ErrWaitDelay
	}

	if waitErr != nil {
		if ctx.Err() != nil {
			return -1, ctx.Err()
		}
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			return exitErr.ExitCode(), nil
		}
		return -1, waitErr
	}
	if ioTimeoutErr != nil {
		return -1, ioTimeoutErr
	}
	if err := errors.Join(outErr, errErr); err != nil {
		return -1, err
	}
	return 0, nil
}

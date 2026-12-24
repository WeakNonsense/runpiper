package transport

import (
	"context"
	"io"
	"io/fs"
	"slices"
	"sync"
)

type FakeCall struct {
	Method           string
	RequirePrivilege bool
	Request          ExecRequest
	LocalPath        string
	RemotePath       string
	Mode             fs.FileMode
	AsRoot           bool
}

// FakeTransport records calls before invoking their optional handlers.
type FakeTransport struct {
	Name         string
	Capabilities HostCapabilities

	PreflightFunc  func(context.Context, bool) (HostCapabilities, error)
	ExecFunc       func(context.Context, ExecRequest) (ExecResult, error)
	ExecStreamFunc func(context.Context, ExecRequest, io.Writer, io.Writer) error
	UploadFileFunc func(context.Context, string, string, fs.FileMode, bool) error
	CloseFunc      func() error

	mu    sync.Mutex
	calls []FakeCall
}

var _ Transport = (*FakeTransport)(nil)

func (f *FakeTransport) Calls() []FakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *FakeTransport) record(call FakeCall) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *FakeTransport) HostName() string { return f.Name }

func (f *FakeTransport) Preflight(ctx context.Context, requirePrivilege bool) (HostCapabilities, error) {
	f.record(FakeCall{Method: "Preflight", RequirePrivilege: requirePrivilege})
	if f.PreflightFunc != nil {
		return f.PreflightFunc(ctx, requirePrivilege)
	}
	return f.Capabilities, nil
}

func (f *FakeTransport) Exec(ctx context.Context, req ExecRequest) (ExecResult, error) {
	f.record(FakeCall{Method: "Exec", Request: req})
	if f.ExecFunc != nil {
		return f.ExecFunc(ctx, req)
	}
	return ExecResult{}, nil
}

func (f *FakeTransport) ExecStream(ctx context.Context, req ExecRequest, stdout, stderr io.Writer) error {
	f.record(FakeCall{Method: "ExecStream", Request: req})
	if f.ExecStreamFunc != nil {
		return f.ExecStreamFunc(ctx, req, stdout, stderr)
	}
	return nil
}

func (f *FakeTransport) UploadFile(ctx context.Context, localPath, remotePath string, mode fs.FileMode, asRoot bool) error {
	f.record(FakeCall{Method: "UploadFile", LocalPath: localPath, RemotePath: remotePath, Mode: mode, AsRoot: asRoot})
	if f.UploadFileFunc != nil {
		return f.UploadFileFunc(ctx, localPath, remotePath, mode, asRoot)
	}
	return nil
}

func (f *FakeTransport) Close() error {
	f.record(FakeCall{Method: "Close"})
	if f.CloseFunc != nil {
		return f.CloseFunc()
	}
	return nil
}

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
	PreferRoot       bool
	Request          ExecRequest
	LocalPath        string
	RemotePath       string
	Mode             fs.FileMode
	AsRoot           bool
}

// FakeTransport records calls and delegates to optional handlers.
type FakeTransport struct {
	Name         string
	Capabilities HostCapabilities

	PreflightFunc     func(context.Context, bool) (HostCapabilities, error)
	PreflightExecFunc func(context.Context, PreflightExecRequest) (HostCapabilities, ExecResult, error)
	ExecFunc          func(context.Context, ExecRequest) (ExecResult, error)
	ExecStreamFunc    func(context.Context, ExecRequest, io.Writer, io.Writer) error
	UploadFileFunc    func(context.Context, string, string, fs.FileMode, bool) error
	CloseFunc         func() error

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

func (f *FakeTransport) PreflightExec(ctx context.Context, req PreflightExecRequest) (HostCapabilities, ExecResult, error) {
	call := FakeCall{
		Method: "PreflightExec", RequirePrivilege: req.RequirePrivilege, PreferRoot: req.PreferRoot,
		Request: ExecRequest{Script: req.Script, Args: req.Args, Stdin: req.Stdin, Redact: req.Redact},
	}
	if f.PreflightExecFunc != nil {
		caps, res, err := f.PreflightExecFunc(ctx, req)
		f.record(call)
		return caps, res, err
	}
	caps := f.Capabilities
	var err error
	if f.PreflightFunc != nil {
		caps, err = f.PreflightFunc(ctx, req.RequirePrivilege)
	} else if req.RequirePrivilege && !caps.CanSudo {
		t := shellTransport{name: f.Name}
		err = redactError(t.privilegeError(), req.Redact)
	}
	call.Request.AsRoot = (req.RequirePrivilege || req.PreferRoot) && caps.CanSudo
	f.record(call)
	if err != nil {
		return caps, ExecResult{ExitCode: -1}, err
	}
	if f.ExecFunc != nil {
		res, err := f.ExecFunc(ctx, call.Request)
		return caps, res, err
	}
	return caps, ExecResult{}, nil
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

package runner

import (
	"context"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/WeakNonsense/runpiper/internal/config"
	"github.com/WeakNonsense/runpiper/internal/systemd"
	"github.com/WeakNonsense/runpiper/internal/token"
	"github.com/WeakNonsense/runpiper/internal/transport"
)

type ConfigState string

const (
	StateUnreadable   ConfigState = "unreadable"
	StateUnconfigured ConfigState = "unconfigured"
	StateBroken       ConfigState = "broken"
	StateConflict     ConfigState = "conflict"
	StateDrifted      ConfigState = "drifted"
	StateMatched      ConfigState = "matched"
)

type DotRunner struct {
	GitHubURL  string `json:"gitHubUrl"`
	AgentName  string `json:"agentName"`
	PoolName   string `json:"poolName"`
	WorkFolder string `json:"workFolder"`
}

type DeployMeta struct {
	InstanceID    string   `json:"instance_id"`
	TargetURL     string   `json:"target_url"`
	Scope         string   `json:"scope"`
	RunnerName    string   `json:"runner_name"`
	RunnerGroup   string   `json:"runner_group"`
	Labels        []string `json:"labels"`
	WorkFolder    string   `json:"work_folder"`
	Ephemeral     bool     `json:"ephemeral"`
	DisableUpdate bool     `json:"disable_update"`
}

type UnitState struct {
	Exists           bool
	ActiveState      string
	SubState         string
	UnitFileState    string
	MainPID          int
	ControlGroup     string
	NeedDaemonReload string
	PendingRestart   bool
	Content          string
}

type UserProbe struct {
	Exists       bool
	PrimaryGroup string
}

type PurgeCheck struct {
	Checked bool
	OK      bool
	Error   string
}

type InstanceProbe struct {
	Spec             config.RunnerSpec
	DirExists        bool
	DirReadable      bool
	RunnerExists     bool
	CredentialsExist bool
	MetaExists       bool
	runnerUnreadable bool
	metaUnreadable   bool
	RunnerRaw        []byte
	MetaRaw          []byte
	Runner           *DotRunner
	Meta             *DeployMeta
	RunnerError      error
	MetaError        error
	ListenerExists   bool
	RunSvcSynced     bool
	runSvcOwner      string
	DotEnvOK         bool
	DotEnvContent    string
	DotEnvMode       string
	DotEnvOwner      string
	DotPathOK        bool
	DotPathContent   string
	DotPathMode      string
	DotPathOwner     string
	InstalledVersion string
	Unit             UnitState
	Busy             bool
	WorkSize         string
	State            ConfigState
	Diffs            []string
	PurgeCheck       PurgeCheck
}

type OrphanUnit struct {
	Metadata      systemd.UnitMetadata
	UnitName      string
	ActiveState   string
	UnitFileState string
	Busy          bool
	HeaderError   error
	Probe         *InstanceProbe
	content       string
}

type HostOrphans struct {
	Host  string
	Units []OrphanUnit
}

type ApplyReport struct {
	Summaries []RunnerSummary
	Orphans   []HostOrphans
}

type UnmanagedUnit struct {
	UnitName      string
	ActiveState   string
	UnitFileState string
}

type HostProbe struct {
	Host           config.HostSpec
	Capabilities   transport.HostCapabilities
	Instances      []InstanceProbe
	Users          map[string]UserProbe
	OrphanUnits    []OrphanUnit
	UnmanagedUnits []UnmanagedUnit
	Err            error
}

type ProbeOptions struct {
	IncludeWorkSize   bool
	RequirePrivilege  bool
	IncludeUsers      bool
	IncludeOrphanDirs bool
	IncludePurgeCheck bool
}

type ApplyOptions struct {
	Hosts, Only []string
	IdleOptions
	DryRun, Reconfigure, ReinstallBinary, Replace, CreateUsers, TokenStdin bool
	Diff, Upgrade                                                          bool
	Tarball                                                                string
}

type RemoveOptions struct {
	Hosts       []string
	InstanceIDs []string
	Only        []string
	Orphans     bool
	IdleOptions
	LocalOnly, PurgeDir, DryRun, TokenStdin bool
}

type ServiceAction string

const (
	ServiceStart   ServiceAction = "start"
	ServiceStop    ServiceAction = "stop"
	ServiceRestart ServiceAction = "restart"
)

type IdleOptions struct {
	WaitIdle    bool
	WaitTimeout time.Duration
	Force       bool
}

type ServiceOptions struct {
	Hosts, Only []string
	Action      ServiceAction
	IdleOptions
}

type LogsOptions struct {
	Hosts      []string
	InstanceID string
	Follow     bool
	Lines      int
	Since      string
}

type CleanOptions struct {
	Hosts, Only                    []string
	Work, Diag, Cache, All, DryRun bool
	DiagDays                       int
	WaitIdle                       bool
	WaitTimeout                    time.Duration
}

type RunnerSummary struct {
	Host, InstanceID string
	Actions          []string
	Diff             string
	Err              error
}

type Manager struct {
	Config           *config.Config
	TransportFactory func(config.HostSpec) (transport.Transport, error)
	HTTPClient       *http.Client
	Stdout           io.Writer
	Stderr           io.Writer
	Clock            func() time.Time
	Sleep            func(context.Context, time.Duration) error
	PollInterval     time.Duration
	TokenOptions     token.Options
}

func (m *Manager) stdout() io.Writer {
	if m.Stdout != nil {
		return m.Stdout
	}
	return os.Stdout
}

func (m *Manager) stderr() io.Writer {
	if m.Stderr != nil {
		return m.Stderr
	}
	return os.Stderr
}

func (m *Manager) tokenProvider(stdin bool) *token.Provider {
	options := m.TokenOptions
	options.TokenStdin = stdin
	if options.Stdout == nil {
		options.Stdout = m.stdout()
	}
	return token.New(options)
}

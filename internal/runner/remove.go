package runner

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/WeakNonsense/runpiper/internal/config"
	"github.com/WeakNonsense/runpiper/internal/systemd"
	"github.com/WeakNonsense/runpiper/internal/token"
	"github.com/WeakNonsense/runpiper/internal/transport"
)

var (
	instanceIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	userPattern       = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
)

func (m *Manager) singleTarget(hostNames []string, id string) (config.HostSpec, bool, error) {
	if !instanceIDPattern.MatchString(id) {
		return config.HostSpec{}, false, fmt.Errorf("invalid instance ID %q", id)
	}
	hosts, err := m.Config.SelectHosts(hostNames)
	if err != nil {
		return config.HostSpec{}, false, err
	}
	var matches []string
	var selected config.HostSpec
	for _, host := range hosts {
		for _, spec := range host.Instances {
			if spec.InstanceID == id {
				matches = append(matches, host.Name)
				selected = host
				break
			}
		}
	}
	switch {
	case len(matches) == 1:
		return selected, true, nil
	case len(matches) > 1:
		return config.HostSpec{}, false, fmt.Errorf("instance %q matches hosts %s; specify one --host", id, strings.Join(matches, ", "))
	case len(hosts) != 1:
		return config.HostSpec{}, false, fmt.Errorf("instance %q is not configured; specify one --host to look for its managed unit", id)
	default:
		return hosts[0], false, nil
	}
}

// RemovableID validates that an orphan unit carries trustworthy runpiper
// ownership metadata matching its unit filename and returns its instance ID.
func (u OrphanUnit) RemovableID() (string, error) {
	if u.HeaderError != nil {
		return "", fmt.Errorf("%s: %w", u.UnitName, u.HeaderError)
	}
	id := u.Metadata.InstanceID
	if !instanceIDPattern.MatchString(id) ||
		u.UnitName != (config.RunnerSpec{InstanceID: id}).UnitName() ||
		!userPattern.MatchString(u.Metadata.User) ||
		u.Metadata.User == "root" ||
		config.ValidateRunnerDir(u.Metadata.RunnerDir) != nil {
		return "", fmt.Errorf("invalid ownership metadata in %s", u.UnitName)
	}
	return id, nil
}

func findOrphan(host HostProbe, id string) (OrphanUnit, error) {
	name := (config.RunnerSpec{InstanceID: id}).UnitName()
	for _, unit := range host.OrphanUnits {
		if unit.UnitName != name {
			continue
		}
		removableID, err := unit.RemovableID()
		if err != nil {
			return OrphanUnit{}, err
		}
		if removableID != id {
			return OrphanUnit{}, fmt.Errorf("invalid ownership metadata in %s", name)
		}
		return unit, nil
	}
	return OrphanUnit{}, fmt.Errorf("no managed unit %s on %s", name, host.Host.Name)
}

func orphanProbe(ctx context.Context, t transport.Transport, host config.HostSpec, unit OrphanUnit) (InstanceProbe, error) {
	spec := config.RunnerSpec{
		Host: host.Name, InstanceID: unit.Metadata.InstanceID, RunnerDir: unit.Metadata.RunnerDir, User: unit.Metadata.User,
	}
	nonce := probeNonce()
	result, err := execProbe(ctx, t, transport.ExecRequest{
		Script: frameScript + `
nonce=$1 sizes=false
runner_section orphan "$2" ""
begin done
end done
`,
		Args: []string{nonce, spec.RunnerDir}, AsRoot: true,
	})
	if err != nil {
		return InstanceProbe{}, err
	}
	sections, err := parseSections(result.Stdout, nonce)
	if err != nil {
		return InstanceProbe{}, err
	}
	if _, ok := sections["orphan.state"]; !ok {
		return InstanceProbe{}, fmt.Errorf("probe omitted orphan %s", unit.UnitName)
	}
	p := parseInstance(spec, sections, "orphan")
	p.Unit = UnitState{Exists: true, ActiveState: unit.ActiveState, UnitFileState: unit.UnitFileState, Content: unit.content}
	p.Busy = unit.Busy
	return p, nil
}

func (m *Manager) Remove(ctx context.Context, options RemoveOptions) error {
	hostSpec, configured, err := m.singleTarget(options.Hosts, options.InstanceID)
	if err != nil {
		return err
	}
	hosts := m.inspectHosts(ctx, []config.HostSpec{hostSpec}, ProbeOptions{RequirePrivilege: true})
	defer closeHosts(hosts)
	host := hosts[0]
	if host.Err != nil {
		return fmt.Errorf("%s: %w", host.Host.Name, host.Err)
	}
	var p InstanceProbe
	if configured {
		for _, probe := range host.Instances {
			if probe.Spec.InstanceID == options.InstanceID {
				p = probe
				break
			}
		}
	} else {
		orphan, err := findOrphan(host.HostProbe, options.InstanceID)
		if err != nil {
			return err
		}
		p, err = orphanProbe(ctx, host.transport, host.Host, orphan)
		if err != nil {
			return err
		}
	}
	return m.removeInstance(ctx, host, p, configured, options)
}

func (m *Manager) removeInstance(ctx context.Context, host inspectedHost, p InstanceProbe, configured bool, options RemoveOptions) (err error) {
	spec, t := p.Spec, host.transport
	if p.DirExists && !p.DirReadable {
		return fmt.Errorf("runner directory %s is unreadable", spec.RunnerDir)
	}
	if configured && p.Unit.Exists {
		metadata, managed, err := systemd.ParseManagedHeader(p.Unit.Content)
		if err != nil || !managed || metadata != (systemd.UnitMetadata{
			InstanceID: spec.InstanceID, RunnerDir: spec.RunnerDir, User: spec.User,
		}) {
			return fmt.Errorf("ownership of %s does not match the configured instance", spec.UnitPath())
		}
	}
	if options.PurgeDir {
		if err := validatePurge(host.Host, spec); err != nil {
			return err
		}
		if err := execRoot(ctx, t, purgeGuard, spec.RunnerDir, spec.User); err != nil {
			return fmt.Errorf("verify purge directory: %w", err)
		}
	}

	var request tokenRequest
	if !options.LocalOnly && (p.RunnerExists || p.CredentialsExist) {
		if p.Runner == nil {
			return fmt.Errorf("cannot determine removal URL from .runner; use --local-only to clear local registration")
		}
		url := p.Runner.GitHubURL
		uiURL := token.RemovalUIURLFromGitHubURL(url)
		if uiURL == "" {
			return fmt.Errorf("invalid removal URL in .runner")
		}
		if !configured {
			spec.Env, spec.UnsetEnv = m.Config.ResolveOrphanEnv(host.Host.Name, url)
		}
		request = tokenRequest{removal, url, uiURL}
	}

	if options.DryRun {
		action := "stop and disable unit, remove unit and pending marker, reload systemd"
		if !options.Force {
			action = "check idle, " + action
		}
		actions := []string{action}
		if options.LocalOnly {
			actions = append(actions, "clear local registration")
		} else if request.purpose != "" {
			actions = append(actions, "request removal token at "+request.uiURL, "unregister runner")
		}
		if options.PurgeDir {
			actions = append(actions, "purge "+spec.RunnerDir)
		}
		return m.report([]RunnerSummary{{Host: host.Host.Name, InstanceID: spec.InstanceID, Actions: actions}})
	}

	if err := m.ensureIdle(ctx, t, spec.UnitName(), p.Busy, options.IdleOptions); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var provider *token.Provider
	var secret string
	if request.purpose != "" {
		provider = m.tokenProvider(options.TokenStdin)
		var err error
		secret, err = provider.Get(request.purpose, request.targetURL, request.uiURL, 1)
		if err != nil {
			return err
		}
	}

	unit := spec.UnitName()
	if p.Unit.Exists || p.Unit.ActiveState == "active" || p.Unit.ActiveState == "activating" || p.Unit.ActiveState == "deactivating" {
		if err := changeService(ctx, t, unit, ServiceStop, options.Force); err != nil {
			return err
		}
	}
	if p.Unit.Exists {
		if err := rootCommand(ctx, t, "systemctl", "disable", "--", unit); err != nil {
			return err
		}
	}
	if err := rootCommand(ctx, t, "rm", "-f", "--", spec.UnitPath(), systemd.PendingMarkerPath(spec.InstanceID)); err != nil {
		return err
	}
	if !configured {
		defer func() {
			if err == nil {
				return
			}
			// Keep the ownership header discoverable so a failed removal can be retried.
			restore, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			_, restoreErr := t.Exec(restore, transport.ExecRequest{
				Script: restoreOrphanScript, Args: []string{spec.UnitPath()}, AsRoot: true,
				Stdin: strings.NewReader(p.Unit.Content),
			})
			if restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("restore disabled orphan unit for retry: %w", restoreErr))
			}
		}()
	}
	if err := rootCommand(ctx, t, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if options.LocalOnly && p.DirExists {
		if err := clearRegistration(ctx, t, spec); err != nil {
			return err
		}
	} else if provider != nil {
		if err := runnerConfig(ctx, t, spec, secret, provider.Secrets(), "remove", "--unattended"); err != nil {
			return fmt.Errorf("unregister runner: %w", err)
		}
	}
	if options.PurgeDir {
		return execRoot(ctx, t, purgeGuard+`rm -rf -- "$1"`, spec.RunnerDir, spec.User)
	}
	return nil
}

const restoreOrphanScript = `set -eu
part=$(mktemp -- "${1%/*}/.${1##*/}.part.XXXXXXXX")
trap 'rm -f -- "$part"' EXIT
cat > "$part"
chmod 0644 -- "$part"
ln -T -- "$part" "$1"
` + restoreUnitContextScript

func clearRegistration(ctx context.Context, t transport.Transport, spec config.RunnerSpec) error {
	_, err := t.Exec(ctx, transport.ExecRequest{
		Command: []string{"rm", "-f", "--", ".runner", ".credentials", ".credentials_rsaparams", MetaFilename},
		Cwd:     spec.RunnerDir, AsUser: spec.User,
	})
	return err
}

func validatePurge(host config.HostSpec, spec config.RunnerSpec) error {
	if err := config.ValidateRunnerDir(spec.RunnerDir); err != nil {
		return err
	}
	if len(host.Instances) == 0 && host.CacheDir == "" {
		return fmt.Errorf("cannot verify --purge-dir against cache_dir: host %q has no effective cache_dir", host.Name)
	}
	if spec.RunnerDir == host.BaseDir {
		return fmt.Errorf("runner_dir %q is the base_dir", spec.RunnerDir)
	}
	if pathsOverlap(spec.RunnerDir, host.CacheDir) {
		return fmt.Errorf("runner_dir %q overlaps cache_dir %q", spec.RunnerDir, host.CacheDir)
	}
	for _, other := range host.Instances {
		switch {
		case pathsOverlap(spec.RunnerDir, other.CacheDir):
			return fmt.Errorf("runner_dir %q overlaps cache_dir %q", spec.RunnerDir, other.CacheDir)
		case spec.RunnerDir == other.BaseDir:
			return fmt.Errorf("runner_dir %q is the base_dir", spec.RunnerDir)
		case other.InstanceID != spec.InstanceID && pathsOverlap(spec.RunnerDir, other.RunnerDir):
			return fmt.Errorf("runner_dir %q overlaps instance %q at %q", spec.RunnerDir, other.InstanceID, other.RunnerDir)
		}
	}
	return nil
}

func pathsOverlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return a == b || strings.HasPrefix(a, strings.TrimSuffix(b, "/")+"/") ||
		strings.HasPrefix(b, strings.TrimSuffix(a, "/")+"/")
}

const purgeGuard = `set -eu
if ! [ -d "$1" ] || [ -L "$1" ] || [ "$(realpath -e -- "$1")" != "$1" ]; then
	printf 'runner directory must exist and have no symlink components: %s\n' "$1" >&2
	exit 1
fi
if [ "$(stat -c %u -- "$1")" != "$(id -u -- "$2")" ]; then
	printf 'runner directory %s is not owned by %s\n' "$1" "$2" >&2
	exit 1
fi
`

func workPath(spec config.RunnerSpec) string {
	return path.Join(spec.RunnerDir, spec.WorkFolder)
}

package runner

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/WeakNonsense/runpiper/internal/config"
	"github.com/WeakNonsense/runpiper/internal/systemd"
	"github.com/WeakNonsense/runpiper/internal/token"
	"github.com/WeakNonsense/runpiper/internal/transport"
)

const (
	registration = "registration"
	removal      = "removal"
)

type tokenRequest struct {
	purpose, targetURL, uiURL string
}

type applyPlan struct {
	probe InstanceProbe
	spec  config.RunnerSpec
	group string
	unit  string

	skip                                                        bool
	createUser, install, register, unregister, stop, syncRunSvc bool
	syncDotEnv, syncDotPath                                     bool
	hasUnitAction                                               bool
	upgradeFrom, upgradeTo, upgradeWarning                      string
	removeToken, registerToken                                  tokenRequest
	summary                                                     RunnerSummary
}

func (m *Manager) Apply(ctx context.Context, options ApplyOptions) (ApplyReport, error) {
	if options.Upgrade && options.ReinstallBinary {
		return ApplyReport{}, fmt.Errorf("--upgrade and --reinstall-binary are mutually exclusive")
	}
	hosts, selected, err := m.selectTargets(options.Hosts, options.Only)
	if err != nil {
		return ApplyReport{}, err
	}
	var local localTarball
	if options.Tarball != "" {
		local, err = readLocalTarball(options.Tarball)
		if err != nil {
			return ApplyReport{}, err
		}
		if options.Upgrade && local.version == "" {
			return ApplyReport{}, fmt.Errorf("--upgrade with --tarball requires filename matching actions-runner-linux-<arch>-<version>.tar.gz")
		}
	}
	inspected := m.inspectHosts(ctx, hosts, ProbeOptions{RequirePrivilege: true})
	defer closeHosts(inspected)
	if local.path != "" {
		if err := validateTarballTargets(inspected, selected, local, options.Upgrade); err != nil {
			return ApplyReport{}, err
		}
	}

	releaseCache := make(map[releaseCacheKey]cachedRelease)
	plans := make([][]applyPlan, len(inspected))
	distinct := make(map[[2]string]bool)
	for i, host := range inspected {
		if host.Err != nil {
			continue
		}
		for _, p := range host.Instances {
			if !selected[p.Spec.Host][p.Spec.InstanceID] {
				continue
			}
			plan := m.planApply(ctx, host, p, options, local, releaseCache)
			plans[i] = append(plans[i], plan)
			if plan.summary.Err != nil {
				continue
			}
			for _, request := range []tokenRequest{plan.removeToken, plan.registerToken} {
				if request.purpose != "" {
					distinct[[2]string{request.purpose, config.NormalizeURL(request.targetURL)}] = true
				}
			}
		}
	}

	var provider *token.Provider
	if !options.DryRun && len(distinct) != 0 {
		provider = m.tokenProvider(options.TokenStdin)
	}
	var report ApplyReport
	for i, host := range inspected {
		if host.Err != nil {
			report.Summaries = append(report.Summaries, RunnerSummary{Host: host.Host.Name, Err: host.Err})
			continue
		}
		for _, plan := range plans[i] {
			if plan.summary.Err == nil && !options.DryRun {
				if err := ctx.Err(); err != nil {
					plan.summary.Err = err
				} else {
					plan.summary.Err = m.executeApply(ctx, host.transport, &plan, local, releaseCache, provider, len(distinct), options)
				}
			}
			report.Summaries = append(report.Summaries, plan.summary)
		}
	}
	if len(options.Only) == 0 && ctx.Err() == nil {
		for _, host := range inspected {
			if host.Err == nil && len(host.OrphanUnits) > 0 {
				report.Orphans = append(report.Orphans, HostOrphans{
					Host:  host.Host.Name,
					Units: slices.Clone(host.OrphanUnits),
				})
			}
		}
	}
	return report, m.report(report.Summaries)
}

func resolvedSpec(spec config.RunnerSpec, caps transport.HostCapabilities) config.RunnerSpec {
	if spec.Arch == "auto" {
		spec.Arch = caps.Arch
	}
	return spec
}

func validateTarballTargets(hosts []inspectedHost, selected map[string]map[string]bool, local localTarball, upgrade bool) error {
	arch := ""
	for _, host := range hosts {
		for _, p := range host.Instances {
			if !selected[p.Spec.Host][p.Spec.InstanceID] {
				continue
			}
			spec := resolvedSpec(p.Spec, host.Capabilities)
			if arch != "" && arch != spec.Arch {
				return fmt.Errorf("--tarball requires a single target architecture, found %s and %s", arch, spec.Arch)
			}
			arch = spec.Arch
			if err := local.validate(spec); err != nil {
				return fmt.Errorf("%s/%s: %w", spec.Host, spec.InstanceID, err)
			}
			if upgrade && spec.Version != "latest" && local.version != spec.Version {
				return fmt.Errorf("%s/%s: tarball version %s differs from configured version %s", spec.Host, spec.InstanceID, local.version, spec.Version)
			}
		}
	}
	return nil
}

func (m *Manager) planApply(ctx context.Context, host inspectedHost, p InstanceProbe, options ApplyOptions, local localTarball, releaseCache map[releaseCacheKey]cachedRelease) (plan applyPlan) {
	spec := resolvedSpec(p.Spec, host.Capabilities)
	plan.spec, plan.probe = spec, p
	plan.summary = RunnerSummary{Host: host.Host.Name, InstanceID: spec.InstanceID}
	switch p.State {
	case StateUnreadable:
		plan.summary.Err = fmt.Errorf("%s is unreadable", spec.RunnerDir)
		return plan
	case StateConflict, StateBroken, StateDrifted:
		if !options.Reconfigure {
			if p.State == StateDrifted {
				plan.skip = true
				plan.summary.Actions = []string{"warning: configuration drift: " + strings.Join(p.Diffs, "; ")}
			} else {
				plan.summary.Err = fmt.Errorf("configuration is %s: %s; use --reconfigure", p.State, strings.Join(p.Diffs, "; "))
			}
			return plan
		}
	}
	if p.Unit.Exists {
		header, managed, err := systemd.ParseManagedHeader(p.Unit.Content)
		if err != nil || !managed || header.InstanceID != spec.InstanceID {
			plan.summary.Err = fmt.Errorf("verify runpiper ownership of %s", spec.UnitPath())
			return plan
		}
	}

	plan.register = p.State == StateUnconfigured || options.Reconfigure
	plan.unregister = options.Reconfigure && p.State != StateUnconfigured && p.State != StateBroken
	if plan.unregister {
		oldURL := p.Runner.GitHubURL
		uiURL := token.RemovalUIURLFromGitHubURL(oldURL)
		if uiURL == "" {
			plan.summary.Err = fmt.Errorf("invalid removal URL in .runner")
			return plan
		}
		plan.removeToken = tokenRequest{removal, oldURL, uiURL}
	}
	if plan.register {
		plan.registerToken = tokenRequest{registration, spec.TargetURL(), spec.NewRunnerUIURL()}
	}
	switch {
	case !p.ListenerExists:
		plan.install = true
	case options.ReinstallBinary || (options.Tarball != "" && !options.Upgrade):
		plan.install = true
	case options.Upgrade:
		if p.InstalledVersion == "" {
			plan.summary.Err = fmt.Errorf("cannot determine installed runner version for --upgrade; use --reinstall-binary")
			return plan
		}
		targetVersion := spec.Version
		var upstream upstreamRelease
		hasUpstream := false
		if local.path != "" {
			targetVersion = local.version
		} else if spec.Version == "latest" {
			var err error
			upstream, err = m.resolveReleaseCached(ctx, releaseCache, "latest", spec.Arch)
			if err != nil {
				plan.summary.Err = err
				return plan
			}
			targetVersion = upstream.Version
			hasUpstream = true
		}
		order, err := compareSemver(p.InstalledVersion, targetVersion)
		if err != nil {
			plan.summary.Err = err
			return plan
		}
		switch {
		case order < 0:
			if hasUpstream {
				if _, err := validateUpstreamRelease(upstream, spec.Arch, strings.ToLower(spec.SHA256)); err != nil {
					plan.summary.Err = err
					return plan
				}
			}
			plan.install = true
			plan.upgradeFrom = p.InstalledVersion
			plan.upgradeTo = targetVersion
		case order > 0:
			plan.upgradeWarning = fmt.Sprintf("warning: installed version %s is newer than target %s; skipping upgrade (use --reinstall-binary to downgrade)", p.InstalledVersion, targetVersion)
		}
	}
	plan.stop = p.Unit.Exists && (plan.register || plan.install)

	plan.group, plan.createUser, plan.summary.Err = resolveUser(ctx, host.transport, spec, options.CreateUsers)
	if plan.summary.Err != nil {
		return plan
	}
	plan.planRunnerFiles()
	plan.unit, plan.summary.Err = systemd.RenderUnit(spec, plan.group)
	if plan.summary.Err != nil {
		return plan
	}
	if p.Unit.Exists && p.Busy && !plan.stop && !options.WaitIdle && !options.Force && plan.needsRuntimeRestart() {
		plan.skip = true
		if plan.upgradeWarning != "" {
			plan.summary.Actions = []string{plan.upgradeWarning, "warning: runner is busy; skipping unit update"}
		} else {
			plan.summary.Actions = []string{"warning: runner is busy; skipping unit update"}
		}
		return plan
	}
	plan.summary.Actions = plan.actions(options)
	if options.Diff {
		plan.summary.Diff = buildPlanDiff(plan)
	}
	return plan
}

func (p *applyPlan) planRunnerFiles() {
	owner := p.spec.User + ":" + p.group
	probe := p.probe
	p.syncRunSvc = p.register || p.install || !probe.RunSvcSynced || probe.runSvcOwner != owner
	p.syncDotEnv = p.register || !probe.DotEnvOK || probe.DotEnvContent != "" || probe.DotEnvMode != "644" || probe.DotEnvOwner != owner
	p.syncDotPath = p.spec.Path != "" && (p.register || !probe.DotPathOK || probe.DotPathContent != p.spec.Path+"\n" ||
		probe.DotPathMode != "644" || probe.DotPathOwner != owner)
}

func (p applyPlan) needsRuntimeRestart() bool {
	return needsUnitRestart(p.probe.Unit, p.unit) || p.syncDotEnv || p.syncDotPath
}

func (p applyPlan) hasMutations() bool {
	return p.createUser || p.stop || p.unregister || p.probe.State == StateBroken ||
		p.install || p.register || p.syncRunSvc || p.hasUnitAction
}

func (p *applyPlan) actions(options ApplyOptions) []string {
	var actions []string
	p.hasUnitAction = false
	if p.upgradeWarning != "" {
		actions = append(actions, p.upgradeWarning)
	}
	if p.createUser {
		actions = append(actions, fmt.Sprintf("create user %s", p.spec.User))
	}
	if p.stop {
		action := "stop " + p.spec.UnitName()
		if !options.Force {
			action = "check idle and " + action
		}
		actions = append(actions, action)
	}
	if p.unregister {
		actions = append(actions, "request removal token at "+p.removeToken.uiURL, "unregister runner")
	}
	if p.probe.State == StateBroken {
		actions = append(actions, "clear leftover local registration")
	}
	if p.install {
		if p.upgradeFrom != "" {
			switch {
			case options.Tarball != "":
				actions = append(actions, fmt.Sprintf("upgrade from %s (%s -> %s)", options.Tarball, p.upgradeFrom, p.upgradeTo))
			case p.spec.DownloadURL != "":
				actions = append(actions, fmt.Sprintf("upgrade custom runner release %s -> %s (%s)", p.upgradeFrom, p.upgradeTo, p.spec.Arch))
			default:
				actions = append(actions, fmt.Sprintf("upgrade runner release %s -> %s (%s)", p.upgradeFrom, p.upgradeTo, p.spec.Arch))
			}
			actions = append(actions, "extract runner binaries")
		} else {
			source := options.Tarball
			if source == "" {
				source = "runner release " + p.spec.Version + " (" + p.spec.Arch + ")"
				if p.spec.DownloadURL != "" {
					source = "custom runner release " + p.spec.Version + " (" + p.spec.Arch + ")"
				}
			}
			actions = append(actions, "verify cache or acquire "+source, "extract runner binaries")
		}
	}
	if p.register {
		actions = append(actions, "request registration token at "+p.registerToken.uiURL, "register runner", "write "+MetaFilename)
	}
	if p.syncRunSvc {
		actions = append(actions, "sync runsvc.sh")
	}
	switch {
	case !p.probe.Unit.Exists || p.needsRuntimeRestart():
		p.hasUnitAction = true
		var steps []string
		if p.probe.Unit.Exists && !options.Force {
			steps = append(steps, "check idle")
		}
		steps = append(steps, "mark pending")
		if p.syncDotEnv {
			steps = append(steps, "sync .env")
		}
		if p.syncDotPath {
			steps = append(steps, "sync .path")
		}
		if !p.probe.Unit.Exists || p.probe.Unit.Content != p.unit {
			steps = append(steps, "write unit")
		}
		steps = append(steps, "restore unit context", "reload systemd")
		if p.probe.Unit.Exists {
			steps = append(steps, "enable and restart")
		} else {
			steps = append(steps, "enable and start")
		}
		actions = append(actions, strings.Join(append(steps, "clear pending"), ", "))
	default:
		if p.probe.Unit.UnitFileState != "enabled" {
			p.hasUnitAction = true
			actions = append(actions, "enable unit")
		}
		if p.stop || p.probe.Unit.ActiveState != "active" {
			p.hasUnitAction = true
			actions = append(actions, "start unit")
		}
	}
	return actions
}

const resolveUserScript = `set -eu
if ! id -u -- "$1" >/dev/null 2>&1; then
	printf 'missing\n'
	exit 0
fi
if [ -n "$2" ]; then group=$2; else group=$(id -gn -- "$1"); fi
printf 'group=%s\n' "$group"
`

func resolveUser(ctx context.Context, t transport.Transport, spec config.RunnerSpec, allowCreate bool) (string, bool, error) {
	result, err := t.Exec(ctx, transport.ExecRequest{Script: resolveUserScript, Args: []string{spec.User, spec.Group}, AsRoot: true})
	if err != nil {
		return "", false, err
	}
	output := strings.TrimSuffix(result.Stdout, "\n")
	if output == "missing" {
		if allowCreate {
			if spec.Group != "" {
				return spec.Group, true, nil
			}
			return spec.User, true, nil
		}
		return "", false, fmt.Errorf("user %q does not exist; use --create-users", spec.User)
	}
	group, ok := strings.CutPrefix(output, "group=")
	if !ok || group == "" {
		return "", false, fmt.Errorf("could not resolve group of %q", spec.User)
	}
	return group, false, nil
}

const createUserScript = `set -eu
if ! id -u -- "$1" >/dev/null 2>&1; then
	useradd -m -s /bin/bash -- "$1"
fi
`

func (m *Manager) executeApply(ctx context.Context, t transport.Transport, plan *applyPlan, local localTarball, releaseCache map[releaseCacheKey]cachedRelease, provider *token.Provider, distinct int, options ApplyOptions) error {
	if plan.skip || !plan.hasMutations() {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	spec := plan.spec
	if plan.stop {
		if err := m.ensureIdle(ctx, t, spec.UnitName(), plan.probe.Busy, options.IdleOptions); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var secret string
	var err error
	// Validate the token source before making changes. Fetch the registration
	// token after successful unregister when both purposes are required.
	if plan.unregister {
		secret, err = provider.Get(removal, plan.removeToken.targetURL, plan.removeToken.uiURL, distinct)
	} else if plan.register {
		secret, err = provider.Get(registration, plan.registerToken.targetURL, plan.registerToken.uiURL, distinct)
	}
	if err != nil {
		return err
	}
	if plan.createUser {
		if err := execRoot(ctx, t, createUserScript, spec.User); err != nil {
			return err
		}
		plan.group, _, err = resolveUser(ctx, t, spec, false)
		if err != nil {
			return err
		}
		plan.planRunnerFiles()
		plan.unit, err = systemd.RenderUnit(spec, plan.group)
		if err != nil {
			return err
		}
		plan.summary.Actions = plan.actions(options)
		if options.Diff {
			plan.summary.Diff = buildPlanDiff(*plan)
		}
	}
	if plan.stop {
		if err := changeService(ctx, t, spec.UnitName(), ServiceStop, options.Force); err != nil {
			return err
		}
		plan.probe.Unit.ActiveState, plan.probe.Busy = "inactive", false
	}
	if plan.unregister {
		removeSpec := spec
		if oldURL, parseErr := url.Parse(strings.TrimSpace(plan.removeToken.targetURL)); parseErr == nil &&
			oldURL.Host != "" && !strings.EqualFold(oldURL.Host, spec.PlatformHost) && m.Config != nil {
			removeSpec.Env, removeSpec.UnsetEnv = m.Config.ResolveOrphanEnv(spec.Host, plan.removeToken.targetURL)
		}
		if err := runnerConfig(ctx, t, removeSpec, secret, provider.Secrets(), "remove", "--unattended"); err != nil {
			return fmt.Errorf("unregister runner: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		secret, err = provider.Get(registration, plan.registerToken.targetURL, plan.registerToken.uiURL, distinct)
		if err != nil {
			return err
		}
	}
	if plan.probe.State == StateBroken {
		if err := clearRegistration(ctx, t, spec); err != nil {
			return err
		}
	}
	if plan.install {
		tarball, err := m.ensureTarball(ctx, t, spec, local, releaseCache)
		if err != nil {
			return err
		}
		if err := installRunner(ctx, t, spec, plan.group, tarball); err != nil {
			return err
		}
	}
	if plan.register {
		if err := runnerConfig(ctx, t, spec, secret, provider.Secrets(), registrationArgs(spec, options.Replace)...); err != nil {
			return fmt.Errorf("register runner: %w", err)
		}
		meta, err := MarshalDeployMeta(spec)
		if err != nil {
			return err
		}
		if err := writeFile(ctx, t, path.Join(spec.RunnerDir, MetaFilename), string(meta), spec.User); err != nil {
			return err
		}
	}
	if plan.syncRunSvc {
		_, err := t.Exec(ctx, transport.ExecRequest{Script: syncRunSvcScript, Cwd: spec.RunnerDir, AsUser: spec.User})
		if err != nil {
			return err
		}
		if err := execRoot(ctx, t, chgrpRunnerFileScript, spec.RunnerDir, plan.group, "runsvc.sh"); err != nil {
			return err
		}
	}
	return m.convergeUnit(ctx, t, plan, options.IdleOptions)
}

func registrationArgs(spec config.RunnerSpec, replace bool) []string {
	args := []string{"--unattended", "--url", spec.TargetURL(), "--name", spec.RunnerName, "--work", spec.WorkFolder}
	if spec.Scope != "repo" && spec.RunnerGroup != "" {
		args = append(args, "--runnergroup", spec.RunnerGroup)
	}
	if len(spec.Labels) != 0 {
		args = append(args, "--labels", strings.Join(spec.Labels, ","))
	}
	if spec.Replace || replace {
		args = append(args, "--replace")
	}
	if spec.Ephemeral {
		args = append(args, "--ephemeral")
	}
	if spec.DisableUpdate {
		args = append(args, "--disableupdate")
	}
	return args
}

const runnerConfigScript = `set -eu
unset -v _rp_tok
IFS= read -r _rp_tok
exec ./config.sh "$@" --token "$_rp_tok"
`

func runnerConfig(ctx context.Context, t transport.Transport, spec config.RunnerSpec, secret string, redact []string, args ...string) error {
	_, err := t.Exec(ctx, transport.ExecRequest{
		Script: runnerConfigScript, Args: args, AsUser: spec.User, Cwd: spec.RunnerDir,
		Env: spec.Env, UnsetEnv: spec.UnsetEnv,
		Stdin: strings.NewReader(secret + "\n"), Redact: redact,
	})
	return err
}

const extractRunnerScript = `set -eu
exec tar --extract --gzip --file "$1" --no-same-owner --anchored \
	--no-wildcards --exclude=.runner --exclude=./.runner \
	--exclude=.env --exclude=./.env --exclude=.path --exclude=./.path \
	--exclude=.runpiper-meta.json --exclude=./.runpiper-meta.json \
	--exclude=_work --exclude=./_work --exclude="$2" --exclude="./$2" \
	--wildcards --exclude='.credentials*' --exclude='./.credentials*'
`

const prepareRunnerDirScript = `set -eu
[ "$(realpath -m -- "$1")" = "$1" ]
if [ ! -e "$1" ] && [ ! -L "$1" ]; then
	parent=${1%/*}
	[ -z "$parent" ] || mkdir -p -- "$parent"
	install -d -m 0755 -o "$2" -g "$3" -- "$1"
fi
[ -d "$1" ] && [ ! -L "$1" ]
`

func installRunner(ctx context.Context, t transport.Transport, spec config.RunnerSpec, group, tarball string) error {
	if err := execRoot(ctx, t, prepareRunnerDirScript, spec.RunnerDir, spec.User, group); err != nil {
		return err
	}
	_, err := t.Exec(ctx, transport.ExecRequest{
		Script: extractRunnerScript, Args: []string{tarball, spec.WorkFolder}, AsUser: spec.User, Cwd: spec.RunnerDir,
	})
	return err
}

const syncRunSvcScript = `set -eu
part=$(mktemp -- .runsvc.sh.part.XXXXXXXX)
trap 'rm -f -- "$part"' EXIT
install -m 0755 -- bin/runsvc.sh "$part"
mv -fT -- "$part" runsvc.sh
`

const writeFileScript = `set -eu
part=$(mktemp -- "${1%/*}/.${1##*/}.part.XXXXXXXX")
trap 'rm -f -- "$part"' EXIT
trap 'exit 1' HUP INT TERM
cat > "$part"
chmod 0644 -- "$part"
mv -fT -- "$part" "$1"
`

const writeRunnerFileScript = `set -eu
if [ -d "$1" ] && [ ! -L "$1" ]; then
	printf 'runner file is a directory: %s\n' "$1" >&2
	exit 1
fi
` + writeFileScript

const chgrpRunnerFileScript = `set -eu
if ! [ -d "$1" ] || [ -L "$1" ] || [ "$(realpath -e -- "$1")" != "$1" ]; then
	printf 'runner directory must exist and have no symlink components: %s\n' "$1" >&2
	exit 1
fi
exec chgrp --no-dereference -- "$2" "$1/$3"
`

func writeRunnerFile(ctx context.Context, t transport.Transport, spec config.RunnerSpec, group, name, content string) error {
	_, err := t.Exec(ctx, transport.ExecRequest{
		Script: writeRunnerFileScript, Args: []string{path.Join(spec.RunnerDir, name)},
		AsUser: spec.User, Stdin: strings.NewReader(content),
	})
	if err != nil {
		return err
	}
	return execRoot(ctx, t, chgrpRunnerFileScript, spec.RunnerDir, group, name)
}

const restoreUnitContextScript = `set -eu
if command -v getenforce >/dev/null && command -v restorecon >/dev/null && [ "$(getenforce)" = Enforcing ]; then
	restorecon -- "$1"
fi
`

func writeFile(ctx context.Context, t transport.Transport, filename, content, user string) error {
	_, err := t.Exec(ctx, transport.ExecRequest{
		Script: writeFileScript, Args: []string{filename},
		Stdin: strings.NewReader(content), AsRoot: user == "", AsUser: user,
	})
	return err
}

const markPendingScript = `set -eu
install -d -m 0755 -- "${1%/*}"
install -m 0644 -- /dev/null "$1"
`

func needsUnitRestart(unit UnitState, content string) bool {
	return unit.Content != content || unit.NeedDaemonReload == "yes" || unit.PendingRestart
}

func (m *Manager) convergeUnit(ctx context.Context, t transport.Transport, plan *applyPlan, options IdleOptions) error {
	spec, unit, busy := plan.spec, plan.probe.Unit, plan.probe.Busy
	name := spec.UnitName()
	if unit.Exists && !plan.needsRuntimeRestart() {
		if unit.UnitFileState != "enabled" {
			if err := rootCommand(ctx, t, "systemctl", "enable", "--", name); err != nil {
				return err
			}
		}
		if unit.ActiveState != "active" {
			return changeService(ctx, t, name, ServiceStart, options.Force)
		}
		return nil
	}

	if unit.Exists {
		if !plan.stop && !busy && !options.Force && (plan.syncDotEnv || plan.syncDotPath) {
			var err error
			busy, err = probeBusy(ctx, t, name)
			if err != nil {
				return err
			}
		}
		if busy && !plan.stop && !options.WaitIdle && !options.Force {
			if plan.hasUnitAction && len(plan.summary.Actions) > 0 {
				plan.summary.Actions[len(plan.summary.Actions)-1] = "warning: runner is busy; skipping unit update"
			} else {
				plan.summary.Actions = append(plan.summary.Actions, "warning: runner is busy; skipping unit update")
			}
			plan.summary.Diff = ""
			return nil
		}
		if err := m.ensureIdle(ctx, t, name, busy, options); err != nil {
			return err
		}
	}
	marker := systemd.PendingMarkerPath(spec.InstanceID)
	if err := execRoot(ctx, t, markPendingScript, marker); err != nil {
		return err
	}
	if plan.syncDotEnv {
		if err := writeRunnerFile(ctx, t, spec, plan.group, ".env", ""); err != nil {
			return err
		}
	}
	if plan.syncDotPath {
		if err := writeRunnerFile(ctx, t, spec, plan.group, ".path", spec.Path+"\n"); err != nil {
			return err
		}
	}
	if unit.Content != plan.unit || !unit.Exists {
		if err := writeFile(ctx, t, spec.UnitPath(), plan.unit, ""); err != nil {
			return err
		}
	}
	if err := execRoot(ctx, t, restoreUnitContextScript, spec.UnitPath()); err != nil {
		return err
	}
	if err := rootCommand(ctx, t, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if unit.Exists {
		if err := rootCommand(ctx, t, "systemctl", "enable", "--", name); err != nil {
			return err
		}
		if err := changeService(ctx, t, name, ServiceRestart, options.Force); err != nil {
			return err
		}
	} else if err := rootCommand(ctx, t, "systemctl", "enable", "--now", "--", name); err != nil {
		return err
	}
	return rootCommand(ctx, t, "rm", "-f", "--", marker)
}

func rootCommand(ctx context.Context, t transport.Transport, args ...string) error {
	_, err := t.Exec(ctx, transport.ExecRequest{Command: args, AsRoot: true})
	return err
}

func (m *Manager) selectTargets(hosts, only []string) ([]config.HostSpec, map[string]map[string]bool, error) {
	selectedHosts, err := m.Config.SelectHosts(hosts)
	if err != nil {
		return nil, nil, err
	}
	instances, err := m.Config.SelectInstances(hosts, only)
	if err != nil {
		return nil, nil, err
	}
	selected := make(map[string]map[string]bool)
	for _, spec := range instances {
		if selected[spec.Host] == nil {
			selected[spec.Host] = make(map[string]bool)
		}
		selected[spec.Host][spec.InstanceID] = true
	}
	if len(only) != 0 {
		selectedHosts = slices.DeleteFunc(slices.Clone(selectedHosts), func(host config.HostSpec) bool {
			return len(selected[host.Name]) == 0
		})
	}
	return selectedHosts, selected, nil
}

func (m *Manager) report(results []RunnerSummary) error {
	failed := 0
	var errs []error
	for _, result := range results {
		target := result.Host
		if result.InstanceID != "" {
			target += "/" + result.InstanceID
		}
		if result.Err != nil {
			failed++
			_, err := fmt.Fprintf(m.stderr(), "%s: %v\n", target, result.Err)
			errs = append(errs, err)
			continue
		}
		if len(result.Actions) == 0 {
			_, err := fmt.Fprintf(m.stdout(), "%s: no changes\n", target)
			errs = append(errs, err)
			continue
		}
		for _, action := range result.Actions {
			writer := m.stdout()
			if strings.HasPrefix(action, "warning:") {
				writer = m.stderr()
			}
			_, err := fmt.Fprintf(writer, "%s: %s\n", target, action)
			errs = append(errs, err)
		}
		if result.Diff != "" {
			_, err := fmt.Fprint(m.stdout(), result.Diff)
			errs = append(errs, err)
		}
	}
	if failed > 0 {
		errs = append(errs, fmt.Errorf("%d target(s) failed", failed))
	}
	return errors.Join(errs...)
}

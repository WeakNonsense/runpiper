package runner

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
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

// SanitizedError returns a clean, untrusted-metadata-free error description for
// an unremovable orphan unit, or empty string when the unit is removable.
func (u OrphanUnit) SanitizedError() string {
	_, err := u.RemovableID()
	if err == nil {
		return ""
	}
	msg := strings.TrimPrefix(err.Error(), u.UnitName+": ")
	msg = strings.TrimSuffix(msg, " in "+u.UnitName)
	return msg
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

const orphanBatchProbeScript = frameScript + `
nonce=$1 sizes=false
shift
index=0
while [ "$#" -gt 0 ]; do
	runner_section "o.$index" "$1" ""
	index=$((index + 1))
	shift
done
begin done
end done
`

func orphanProbeBatch(ctx context.Context, t transport.Transport, host config.HostSpec, units []OrphanUnit) ([]InstanceProbe, error) {
	if len(units) == 0 {
		return nil, nil
	}
	nonce := probeNonce()
	args := make([]string, 0, len(units)+1)
	args = append(args, nonce)
	for _, unit := range units {
		args = append(args, unit.Metadata.RunnerDir)
	}
	result, err := execProbe(ctx, t, transport.ExecRequest{
		Script: orphanBatchProbeScript,
		Args:   args,
		AsRoot: true,
	})
	if err != nil {
		return nil, err
	}
	sections, err := parseSections(result.Stdout, nonce)
	if err != nil {
		return nil, err
	}
	probes := make([]InstanceProbe, len(units))
	for i, unit := range units {
		tag := "o." + strconv.Itoa(i)
		if _, ok := sections[tag+".state"]; !ok {
			return nil, fmt.Errorf("probe omitted orphan %s", unit.UnitName)
		}
		probes[i] = parseOrphanInstance(host, unit, sections, tag)
	}
	return probes, nil
}

func parseOrphanInstance(host config.HostSpec, unit OrphanUnit, sections map[string]string, tag string) InstanceProbe {
	spec := config.RunnerSpec{
		Host: host.Name, InstanceID: unit.Metadata.InstanceID, RunnerDir: unit.Metadata.RunnerDir, User: unit.Metadata.User,
	}
	p := parseInstance(spec, sections, tag)
	p.Unit = UnitState{Exists: true, ActiveState: unit.ActiveState, UnitFileState: unit.UnitFileState, Content: unit.content}
	p.Busy = unit.Busy
	return p
}

type removeTarget struct {
	id         string
	configured bool
}

type removePlan struct {
	probe       InstanceProbe
	spec        config.RunnerSpec
	configured  bool
	noOp        bool
	removeToken tokenRequest
	summary     RunnerSummary
}

func (m *Manager) Remove(ctx context.Context, options RemoveOptions) ([]RunnerSummary, error) {
	modes := 0
	if len(options.InstanceIDs) > 0 {
		modes++
	}
	if len(options.Only) > 0 {
		modes++
	}
	if options.Orphans {
		modes++
	}
	switch {
	case modes == 0:
		return nil, fmt.Errorf("specify one or more instance IDs, --only, or --orphans")
	case modes > 1:
		return nil, fmt.Errorf("instance IDs, --only, and --orphans are mutually exclusive")
	}

	var hosts []config.HostSpec
	var perHostTargets map[string][]removeTarget
	var err error
	switch {
	case len(options.Only) > 0:
		var selected map[string]map[string]bool
		hosts, selected, err = m.selectTargets(options.Hosts, options.Only)
		if err != nil {
			return nil, err
		}
		perHostTargets = make(map[string][]removeTarget, len(hosts))
		for _, host := range hosts {
			for _, spec := range host.Instances {
				if selected[host.Name][spec.InstanceID] {
					perHostTargets[host.Name] = append(perHostTargets[host.Name], removeTarget{id: spec.InstanceID, configured: true})
				}
			}
		}
	case len(options.InstanceIDs) > 0:
		hosts, perHostTargets, err = m.resolvePositionalRemoveTargets(options.Hosts, options.InstanceIDs)
		if err != nil {
			return nil, err
		}
	case options.Orphans:
		hosts, err = m.Config.SelectHosts(options.Hosts)
		if err != nil {
			return nil, err
		}
	}

	includeOrphans := options.Orphans
	for _, targets := range perHostTargets {
		includeOrphans = includeOrphans || slices.ContainsFunc(targets, func(target removeTarget) bool { return !target.configured })
	}
	inspected := m.inspectHosts(ctx, hosts, ProbeOptions{
		RequirePrivilege: true, IncludeOrphanDirs: includeOrphans, IncludePurgeCheck: options.PurgeDir,
	})
	defer closeHosts(inspected)

	plans := make([][]removePlan, len(inspected))
	distinct := make(map[[2]string]bool)
	for i, host := range inspected {
		if host.Err != nil {
			continue
		}
		hostPlans := m.planHostRemove(ctx, host, perHostTargets[host.Host.Name], options)
		for _, plan := range hostPlans {
			if plan.summary.Err == nil && plan.removeToken.purpose != "" {
				distinct[[2]string{plan.removeToken.purpose, config.NormalizeURL(plan.removeToken.targetURL)}] = true
			}
		}
		plans[i] = hostPlans
	}

	var provider *token.Provider
	if !options.DryRun && len(distinct) > 0 {
		provider = m.tokenProvider(options.TokenStdin)
		if err := provider.Validate(len(distinct)); err != nil {
			var failed []RunnerSummary
			for i, host := range inspected {
				if host.Err != nil {
					failed = append(failed, RunnerSummary{Host: host.Host.Name, Err: host.Err})
					continue
				}
				for _, plan := range plans[i] {
					if plan.summary.Err != nil {
						failed = append(failed, plan.summary)
					}
				}
			}
			if len(failed) > 0 {
				return failed, errors.Join(m.report(failed), err)
			}
			return nil, err
		}
	}

	var results []RunnerSummary
	for i, host := range inspected {
		if host.Err != nil {
			results = append(results, RunnerSummary{Host: host.Host.Name, Err: host.Err})
			continue
		}
		for _, plan := range plans[i] {
			if plan.summary.Err == nil && !plan.noOp && !options.DryRun {
				if err := ctx.Err(); err != nil {
					plan.summary.Err = err
				} else {
					plan.summary.Err = m.executeRemoveOne(ctx, host.transport, &plan, provider, len(distinct), options)
				}
			}
			results = append(results, plan.summary)
		}
	}
	return results, m.report(results)
}

func (m *Manager) resolvePositionalRemoveTargets(hostNames, ids []string) ([]config.HostSpec, map[string][]removeTarget, error) {
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !instanceIDPattern.MatchString(id) {
			return nil, nil, fmt.Errorf("invalid instance ID %q", id)
		}
		if seen[id] {
			return nil, nil, fmt.Errorf("duplicate instance ID %q", id)
		}
		seen[id] = true
	}
	hosts, err := m.Config.SelectHosts(hostNames)
	if err != nil {
		return nil, nil, err
	}
	perHost := make(map[string][]removeTarget)
	for _, id := range ids {
		var matches []string
		for _, host := range hosts {
			for _, spec := range host.Instances {
				if spec.InstanceID == id {
					matches = append(matches, host.Name)
					break
				}
			}
		}
		switch {
		case len(matches) == 1:
			perHost[matches[0]] = append(perHost[matches[0]], removeTarget{id: id, configured: true})
		case len(matches) > 1:
			return nil, nil, fmt.Errorf("instance %q matches hosts %s; specify one --host", id, strings.Join(matches, ", "))
		case len(hosts) != 1:
			return nil, nil, fmt.Errorf("instance %q is not configured; specify one --host to look for its managed unit", id)
		default:
			perHost[hosts[0].Name] = append(perHost[hosts[0].Name], removeTarget{id: id, configured: false})
		}
	}
	selected := slices.DeleteFunc(slices.Clone(hosts), func(host config.HostSpec) bool {
		return len(perHost[host.Name]) == 0
	})
	return selected, perHost, nil
}

func (m *Manager) planHostRemove(ctx context.Context, host inspectedHost, targets []removeTarget, options RemoveOptions) []removePlan {
	if options.Orphans {
		return m.planHostOrphansRemove(ctx, host, options)
	}

	// Collect any unconfigured positional IDs to probe in a single batch.
	var orphanUnits []OrphanUnit
	orphanIndex := make(map[string]int)
	inlineProbes := make(map[string]*InstanceProbe)
	orphanLookupErr := make(map[string]error)
	for _, target := range targets {
		if target.configured {
			continue
		}
		unit, err := findOrphan(host.HostProbe, target.id)
		if err != nil {
			orphanLookupErr[target.id] = err
			continue
		}
		if unit.Probe != nil {
			inlineProbes[target.id] = unit.Probe
			continue
		}
		orphanIndex[target.id] = len(orphanUnits)
		orphanUnits = append(orphanUnits, unit)
	}

	var orphanProbes []InstanceProbe
	var batchErr error
	if len(orphanUnits) > 0 {
		orphanProbes, batchErr = orphanProbeBatch(ctx, host.transport, host.Host, orphanUnits)
	}

	plans := make([]removePlan, 0, len(targets))
	for _, target := range targets {
		if target.configured {
			var found InstanceProbe
			for _, probe := range host.Instances {
				if probe.Spec.InstanceID == target.id {
					found = probe
					break
				}
			}
			plans = append(plans, m.planRemoveOne(ctx, host, found, true, options))
			continue
		}
		if err := orphanLookupErr[target.id]; err != nil {
			plans = append(plans, removePlan{summary: RunnerSummary{Host: host.Host.Name, InstanceID: target.id, Err: err}})
			continue
		}
		if probe := inlineProbes[target.id]; probe != nil {
			plans = append(plans, m.planRemoveOne(ctx, host, *probe, false, options))
			continue
		}
		if batchErr != nil {
			plans = append(plans, removePlan{summary: RunnerSummary{Host: host.Host.Name, InstanceID: target.id, Err: batchErr}})
			continue
		}
		plans = append(plans, m.planRemoveOne(ctx, host, orphanProbes[orphanIndex[target.id]], false, options))
	}
	return plans
}

func (m *Manager) planHostOrphansRemove(ctx context.Context, host inspectedHost, options RemoveOptions) []removePlan {
	if len(host.OrphanUnits) == 0 {
		return []removePlan{{
			noOp:    true,
			summary: RunnerSummary{Host: host.Host.Name, Actions: []string{"no orphan units"}},
		}}
	}

	type entry struct {
		unit      OrphanUnit
		id        string
		errDetail string
		probeIdx  int
	}
	entries := make([]entry, len(host.OrphanUnits))
	var removableUnits []OrphanUnit
	for i, unit := range host.OrphanUnits {
		id, err := unit.RemovableID()
		if err != nil {
			entries[i] = entry{unit: unit, errDetail: unit.SanitizedError(), probeIdx: -1}
			continue
		}
		entries[i] = entry{unit: unit, id: id, probeIdx: len(removableUnits)}
		if unit.Probe == nil {
			removableUnits = append(removableUnits, unit)
		}
	}

	var orphanProbes []InstanceProbe
	var batchErr error
	if len(removableUnits) > 0 {
		orphanProbes, batchErr = orphanProbeBatch(ctx, host.transport, host.Host, removableUnits)
	}

	plans := make([]removePlan, 0, len(entries))
	for _, e := range entries {
		if e.probeIdx < 0 {
			plans = append(plans, removePlan{
				summary: RunnerSummary{Host: host.Host.Name, InstanceID: e.unit.UnitName, Err: errors.New(e.errDetail)},
			})
			continue
		}
		if e.unit.Probe != nil {
			plans = append(plans, m.planRemoveOne(ctx, host, *e.unit.Probe, false, options))
			continue
		}
		if batchErr != nil {
			plans = append(plans, removePlan{
				summary: RunnerSummary{Host: host.Host.Name, InstanceID: e.id, Err: batchErr},
			})
			continue
		}
		plans = append(plans, m.planRemoveOne(ctx, host, orphanProbes[e.probeIdx], false, options))
	}
	return plans
}

func (m *Manager) planRemoveOne(ctx context.Context, host inspectedHost, p InstanceProbe, configured bool, options RemoveOptions) removePlan {
	spec := p.Spec
	plan := removePlan{
		probe:      p,
		spec:       spec,
		configured: configured,
		summary:    RunnerSummary{Host: host.Host.Name, InstanceID: spec.InstanceID},
	}

	if p.DirExists && !p.DirReadable {
		plan.summary.Err = fmt.Errorf("runner directory %s is unreadable", spec.RunnerDir)
		return plan
	}
	if configured && p.Unit.Exists {
		metadata, managed, err := systemd.ParseManagedHeader(p.Unit.Content)
		if err != nil || !managed || metadata != (systemd.UnitMetadata{
			InstanceID: spec.InstanceID, RunnerDir: spec.RunnerDir, User: spec.User,
		}) {
			plan.summary.Err = fmt.Errorf("ownership of %s does not match the configured instance", spec.UnitPath())
			return plan
		}
	}
	if options.PurgeDir {
		if err := validatePurge(host.Host, host.OrphanUnits, spec); err != nil {
			plan.summary.Err = err
			return plan
		}
		var err error
		if !p.PurgeCheck.Checked {
			err = execRoot(ctx, host.transport, purgeGuard, spec.RunnerDir, spec.User)
		} else if !p.PurgeCheck.OK {
			err = errors.New(p.PurgeCheck.Error)
		}
		if err != nil {
			plan.summary.Err = fmt.Errorf("verify purge directory: %w", err)
			return plan
		}
	}

	if !options.LocalOnly && (p.RunnerExists || p.CredentialsExist) {
		if p.Runner == nil {
			plan.summary.Err = fmt.Errorf("cannot determine removal URL from .runner; use --local-only to clear local registration")
			return plan
		}
		rawURL := p.Runner.GitHubURL
		uiURL := token.RemovalUIURLFromGitHubURL(rawURL)
		if uiURL == "" {
			plan.summary.Err = fmt.Errorf("invalid removal URL in .runner")
			return plan
		}
		if !configured {
			spec.Env, spec.UnsetEnv = m.Config.ResolveOrphanEnv(host.Host.Name, rawURL)
			plan.spec = spec
		}
		plan.removeToken = tokenRequest{removal, rawURL, uiURL}
	}

	if options.DryRun {
		action := "stop and disable unit, remove unit and pending marker, reload systemd"
		if !options.Force {
			action = "check idle, " + action
		}
		actions := []string{action}
		if options.LocalOnly {
			actions = append(actions, "clear local registration")
		} else if plan.removeToken.purpose != "" {
			actions = append(actions, "request removal token at "+plan.removeToken.uiURL, "unregister runner")
		}
		if options.PurgeDir {
			actions = append(actions, "purge "+spec.RunnerDir)
		}
		plan.summary.Actions = actions
	}
	return plan
}

func (m *Manager) executeRemoveOne(ctx context.Context, t transport.Transport, plan *removePlan, provider *token.Provider, distinct int, options RemoveOptions) (err error) {
	p, spec := plan.probe, plan.spec
	if err := m.ensureIdle(ctx, t, spec.UnitName(), p.Busy, options.IdleOptions); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var secret string
	if plan.removeToken.purpose != "" {
		secret, err = provider.Get(plan.removeToken.purpose, plan.removeToken.targetURL, plan.removeToken.uiURL, distinct)
		if err != nil {
			return err
		}
	}

	unit := spec.UnitName()
	unitActive := p.Unit.ActiveState == "active" || p.Unit.ActiveState == "activating" || p.Unit.ActiveState == "deactivating"
	res, err := t.Exec(ctx, transport.ExecRequest{
		Script: teardownUnitScript, AsRoot: true,
		Args: []string{unit, spec.UnitPath(), systemd.PendingMarkerPath(spec.InstanceID),
			strconv.FormatBool(p.Unit.Exists || unitActive), strconv.FormatBool(p.Unit.Exists), strconv.FormatBool(options.Force)},
	})
	if !plan.configured && hasLine(res.Stdout, "unit_removed=yes") {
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
	if err != nil {
		return err
	}
	if options.LocalOnly && p.DirExists {
		if err := clearRegistration(ctx, t, spec); err != nil {
			return err
		}
	} else if plan.removeToken.purpose != "" {
		if err := runnerConfig(ctx, t, spec, secret, provider.Secrets(), "remove", "--unattended"); err != nil {
			return fmt.Errorf("unregister runner: %w", err)
		}
	}
	if options.PurgeDir {
		if err := execRoot(ctx, t, purgeGuard+`rm -rf -- "$1"`, spec.RunnerDir, spec.User); err != nil {
			return err
		}
	}

	var actions []string
	switch {
	case p.Unit.Exists:
		actions = append(actions, "stop and disable unit, remove unit and pending marker, reload systemd")
	case unitActive:
		actions = append(actions, "stop unit, remove pending marker, reload systemd")
	default:
		actions = append(actions, "remove pending marker, reload systemd")
	}
	if options.LocalOnly && p.DirExists {
		actions = append(actions, "clear local registration")
	} else if plan.removeToken.purpose != "" {
		actions = append(actions, "unregister runner")
	}
	if options.PurgeDir {
		actions = append(actions, "purge "+spec.RunnerDir)
	}
	plan.summary.Actions = actions
	return nil
}

const teardownUnitScript = `set -eu
` + workerScript + idleGuardScript + `
if [ "$4" = true ]; then
	if [ "$6" = false ]; then guard_idle "$1" false; fi
	systemctl stop -- "$1"
fi
if [ "$5" = true ]; then systemctl disable -- "$1"; fi
rm -f -- "$2" "$3"
printf 'unit_removed=yes\n'
systemctl daemon-reload
`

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

func validatePurge(host config.HostSpec, orphans []OrphanUnit, spec config.RunnerSpec) error {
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
	for _, orphan := range orphans {
		id, err := orphan.RemovableID()
		if err != nil || id == spec.InstanceID {
			continue
		}
		if pathsOverlap(spec.RunnerDir, orphan.Metadata.RunnerDir) {
			return fmt.Errorf("runner_dir %q overlaps orphan instance %q at %q", spec.RunnerDir, id, orphan.Metadata.RunnerDir)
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
if ! dir_uid=$(stat -c %u -- "$1") || ! user_uid=$(id -u -- "$2") ||
	[ -z "$dir_uid" ] || [ -z "$user_uid" ] || [ "$dir_uid" != "$user_uid" ]; then
	printf 'runner directory %s is not owned by %s\n' "$1" "$2" >&2
	exit 1
fi
`

func workPath(spec config.RunnerSpec) string {
	return path.Join(spec.RunnerDir, spec.WorkFolder)
}

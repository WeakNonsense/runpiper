package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/WeakNonsense/runpiper/internal/config"
	"github.com/WeakNonsense/runpiper/internal/systemd"
	"github.com/WeakNonsense/runpiper/internal/transport"
)

const idleGuardScript = `
guard_idle_workers() {
	rc=0
	worker_busy "/system.slice/$1" || rc=$?
	case "$rc" in
		0)
			if [ "$2" = true ]; then printf 'busy\n'; exit 0; fi
			printf '%s is busy with Runner.Worker\n' "$1" >&2
			exit 1 ;;
		1) ;;
		*) printf 'cannot check Runner.Worker for %s\n' "$1" >&2; exit 1 ;;
	esac
}
guard_idle() {
	unit_properties "$1" || exit 1
	guard_idle_workers "$@"
}
`

func hasLine(output, line string) bool {
	for got := range strings.SplitSeq(output, "\n") {
		if got == line {
			return true
		}
	}
	return false
}

const checkWorkerScript = workerScript + `
unit_properties "$1" || exit 1
rc=0
worker_busy "/system.slice/$1" || rc=$?
case "$rc" in 0) printf 'busy\n';; 1) printf 'idle\n';; *) exit 1;; esac
`

func probeBusy(ctx context.Context, t transport.Transport, unit string) (bool, error) {
	res, err := t.Exec(ctx, transport.ExecRequest{Script: checkWorkerScript, Args: []string{unit}, AsRoot: true})
	if err != nil {
		return false, err
	}
	switch strings.TrimSpace(res.Stdout) {
	case "busy":
		return true, nil
	case "idle":
		return false, nil
	default:
		return false, fmt.Errorf("invalid busy probe for %s", unit)
	}
}

func (m *Manager) ensureIdle(ctx context.Context, t transport.Transport, unit string, busy bool, options IdleOptions) error {
	if !busy || options.Force {
		return nil
	}
	if !options.WaitIdle {
		return fmt.Errorf("%s is busy with Runner.Worker; use --wait-idle or --force", unit)
	}
	return m.WaitIdle(ctx, t, unit, options.WaitTimeout)
}

func (m *Manager) WaitIdle(ctx context.Context, t transport.Transport, unit string, timeout time.Duration) error {
	clock := m.Clock
	if clock == nil {
		clock = time.Now
	}
	sleep := m.Sleep
	if sleep == nil {
		sleep = sleepWithContext
	}
	deadline := clock().Add(cmp.Or(timeout, 30*time.Minute))
	interval := cmp.Or(m.PollInterval, 5*time.Second)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		busy, err := probeBusy(ctx, t, unit)
		if err != nil || !busy {
			return err
		}
		remaining := deadline.Sub(clock())
		if remaining <= 0 {
			return fmt.Errorf("timed out waiting for %s to become idle", unit)
		}
		if _, err := fmt.Fprintf(m.stdout(), "%s/%s: waiting for Runner.Worker to exit\n", t.HostName(), unit); err != nil {
			return err
		}
		if err := sleep(ctx, min(interval, remaining)); err != nil {
			return err
		}
	}
}

func sleepWithContext(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

const guardedServiceScript = workerScript + idleGuardScript + `
guard_idle "$1" false
exec systemctl "$2" -- "$1"
`

func changeService(ctx context.Context, t transport.Transport, unit string, action ServiceAction, force bool) error {
	if action == ServiceStart || force {
		return rootCommand(ctx, t, "systemctl", string(action), "--", unit)
	}
	return execRoot(ctx, t, guardedServiceScript, unit, string(action))
}

func (m *Manager) Service(ctx context.Context, options ServiceOptions) ([]RunnerSummary, error) {
	switch options.Action {
	case ServiceStart, ServiceStop, ServiceRestart:
	default:
		return nil, fmt.Errorf("invalid service action %q", options.Action)
	}
	hosts, selected, err := m.selectTargets(options.Hosts, options.Only)
	if err != nil {
		return nil, err
	}
	inspected := m.inspectHosts(ctx, hosts, ProbeOptions{RequirePrivilege: true})
	defer closeHosts(inspected)
	var results []RunnerSummary
	for _, host := range inspected {
		if host.Err != nil {
			results = append(results, RunnerSummary{Host: host.Host.Name, Err: host.Err})
			continue
		}
		for _, p := range host.Instances {
			if !selected[host.Host.Name][p.Spec.InstanceID] {
				continue
			}
			result := RunnerSummary{Host: host.Host.Name, InstanceID: p.Spec.InstanceID, Actions: []string{string(options.Action)}}
			metadata, managed, err := systemd.ParseManagedHeader(p.Unit.Content)
			if !p.Unit.Exists || err != nil || !managed || metadata.InstanceID != p.Spec.InstanceID {
				result.Err = fmt.Errorf("%s is not a managed unit for this instance", p.Spec.UnitName())
			} else if options.Action != ServiceStart {
				result.Err = m.ensureIdle(ctx, host.transport, p.Spec.UnitName(), p.Busy, options.IdleOptions)
			}
			if result.Err == nil {
				result.Err = changeService(ctx, host.transport, p.Spec.UnitName(), options.Action, options.Force)
			}
			results = append(results, result)
		}
	}
	return results, m.report(results)
}

func (m *Manager) Logs(ctx context.Context, options LogsOptions) error {
	host, configured, err := m.singleTarget(options.Hosts, options.InstanceID)
	if err != nil {
		return err
	}
	if options.Lines < 0 {
		return fmt.Errorf("log line count must be non-negative")
	}
	t, err := m.newTransport(host)
	if err != nil {
		return err
	}
	defer func() { _ = t.Close() }()
	var caps transport.HostCapabilities
	if configured {
		caps, err = t.Preflight(ctx, false)
		if err != nil {
			return err
		}
	} else {
		p := inspectHost(ctx, t, host, ProbeOptions{})
		if p.Err != nil {
			return p.Err
		}
		if _, err := findOrphan(p, options.InstanceID); err != nil {
			return err
		}
		caps = p.Capabilities
	}
	unit := (config.RunnerSpec{InstanceID: options.InstanceID}).UnitName()
	args := []string{"journalctl", "--no-pager", "-u", unit, "-n", strconv.Itoa(options.Lines)}
	if options.Follow {
		args = append(args, "-f")
	}
	if options.Since != "" {
		args = append(args, "--since", options.Since)
	}
	return t.ExecStream(ctx, transport.ExecRequest{Command: args, AsRoot: caps.CanSudo}, m.stdout(), m.stderr())
}

const cleanGuard = `set -eu
if [ "$(id -u)" = 0 ]; then
	printf 'runner files must be cleaned by a non-root user\n' >&2
	exit 1
fi
if ! [ -d "$1" ] || [ -L "$1" ] || [ "$(realpath -e -- "$1")" != "$1" ]; then
	printf 'invalid or symlinked runner directory: %s\n' "$1" >&2
	exit 1
fi
if [ ! -e "$2" ] && [ ! -L "$2" ]; then exit 0; fi
if ! [ -d "$2" ] || [ -L "$2" ] || [ "$(realpath -e -- "$2")" != "$2" ]; then
	printf 'invalid or symlinked cleanup directory: %s\n' "$2" >&2
	exit 1
fi
`

const stopAndConfirmStoppedScript = `set -eu
` + workerScript + idleGuardScript + `
pre_cg=$2 pre_pid=$3
if [ "$4" = true ]; then
	unit_properties "$1" || exit 1
	pre_cg=${cg:-$pre_cg}
	case "${pid:-0}" in ''|0) ;; *) pre_pid=$pid ;; esac
	guard_idle_workers "$1" false
	systemctl stop -- "$1"
	printf 'unit_stopped=yes\n'
fi
unit_properties "$1" || exit 1
case "$active" in inactive|failed) ;; *)
	printf '%s is still running (%s)\n' "$1" "$active" >&2
	exit 1 ;;
esac
rc=0
worker_busy "${pre_cg:-/system.slice/$1}" "$pre_pid" || rc=$?
case "$rc" in
	0) printf '%s still has Runner.Worker\n' "$1" >&2; exit 1 ;;
	1) exit 0 ;;
	*) exit 1 ;;
esac
`

func (m *Manager) cleanWork(ctx context.Context, t transport.Transport, p InstanceProbe, options CleanOptions) (err error) {
	spec := p.Spec
	if p.Runner == nil || p.Runner.WorkFolder != spec.WorkFolder {
		return fmt.Errorf(".runner workFolder must match configured work_folder %q", spec.WorkFolder)
	}
	name := spec.UnitName()
	metadata, managed, headerErr := systemd.ParseManagedHeader(p.Unit.Content)
	if !p.Unit.Exists || headerErr != nil || !managed || metadata.InstanceID != spec.InstanceID {
		return fmt.Errorf("%s is not a managed unit for this instance", name)
	}
	if options.DryRun {
		return nil
	}
	idle := IdleOptions{WaitIdle: options.WaitIdle, WaitTimeout: options.WaitTimeout}
	if err := m.ensureIdle(ctx, t, name, p.Busy, idle); err != nil {
		return err
	}
	res, err := t.Exec(ctx, transport.ExecRequest{
		Script: stopAndConfirmStoppedScript, AsRoot: true,
		Args: []string{name, p.Unit.ControlGroup, strconv.Itoa(p.Unit.MainPID), strconv.FormatBool(p.Unit.ActiveState == "active")},
	})
	if p.Unit.ActiveState == "active" && hasLine(res.Stdout, "unit_stopped=yes") {
		defer func() {
			restore, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			if startErr := changeService(restore, t, name, ServiceStart, false); startErr != nil {
				err = errors.Join(err, fmt.Errorf("restore active unit: %w", startErr))
			}
		}()
	}
	if err != nil {
		return err
	}
	_, err = t.Exec(ctx, transport.ExecRequest{
		Script: cleanGuard + `exec find -P "$2" -mindepth 1 -delete`,
		Args:   []string{spec.RunnerDir, workPath(spec)}, Cwd: spec.RunnerDir, AsUser: spec.User,
	})
	return err
}

func cleanDiag(ctx context.Context, t transport.Transport, spec config.RunnerSpec, days int) error {
	_, err := t.Exec(ctx, transport.ExecRequest{
		Script: cleanGuard + `exec find -P "$2" -type f -mtime "+$3" -delete`,
		Args:   []string{spec.RunnerDir, spec.RunnerDir + "/_diag", strconv.Itoa(days)}, Cwd: spec.RunnerDir, AsUser: spec.User,
	})
	return err
}

func (m *Manager) Clean(ctx context.Context, options CleanOptions) ([]RunnerSummary, error) {
	if !options.Work && !options.Diag && !options.Cache && !options.All {
		return nil, fmt.Errorf("select at least one of --work, --diag, --cache or --all")
	}
	if options.DiagDays < 0 {
		return nil, fmt.Errorf("--diag-days must be non-negative")
	}
	hosts, selected, err := m.selectTargets(options.Hosts, options.Only)
	if err != nil {
		return nil, err
	}
	inspected := m.inspectHosts(ctx, hosts, ProbeOptions{RequirePrivilege: true})
	defer closeHosts(inspected)
	var results []RunnerSummary
	for _, host := range inspected {
		if host.Err != nil {
			results = append(results, RunnerSummary{Host: host.Host.Name, Err: host.Err})
			continue
		}
		for _, p := range host.Instances {
			if !selected[host.Host.Name][p.Spec.InstanceID] {
				continue
			}
			if options.Work || options.All {
				actions := []string{"confirm no Runner.Worker and clean work directory"}
				if p.Unit.ActiveState == "active" {
					actions = []string{"check idle and stop unit", actions[0], "restore active unit"}
				}
				err := m.cleanWork(ctx, host.transport, p, options)
				results = append(results, RunnerSummary{Host: host.Host.Name, InstanceID: p.Spec.InstanceID, Actions: actions, Err: err})
				if err == nil && !options.DryRun && options.WaitIdle {
					p.Busy = false
				}
			}
			if options.Diag || options.All {
				result := RunnerSummary{Host: host.Host.Name, InstanceID: p.Spec.InstanceID, Actions: []string{"clean diagnostic logs"}}
				if p.Busy {
					result.Actions = []string{"warning: runner is busy; skipping diagnostic cleanup"}
				} else if !options.DryRun && p.DirExists {
					result.Err = cleanDiag(ctx, host.transport, p.Spec, options.DiagDays)
				}
				results = append(results, result)
			}
		}
		if options.Cache || options.All {
			results = append(results, cleanCaches(ctx, host, selected[host.Host.Name], options.DryRun)...)
		}
	}
	return results, m.report(results)
}

type cacheReferences struct {
	pinned map[string]bool
	latest map[string]bool
}

// Keep references from the entire host even when --only targets a subset.
func cleanCaches(ctx context.Context, host inspectedHost, selected map[string]bool, dryRun bool) []RunnerSummary {
	caches := make(map[string]cacheReferences)
	if host.Host.CacheDir != "" {
		caches[host.Host.CacheDir] = cacheReferences{pinned: make(map[string]bool), latest: make(map[string]bool)}
	}
	for _, spec := range host.Host.Instances {
		if selected[spec.InstanceID] {
			caches[spec.CacheDir] = cacheReferences{pinned: make(map[string]bool), latest: make(map[string]bool)}
		}
	}
	if len(caches) == 0 {
		return []RunnerSummary{{Host: host.Host.Name, Err: fmt.Errorf("cannot determine cache_dir")}}
	}
	for _, spec := range host.Host.Instances {
		refs, ok := caches[spec.CacheDir]
		if !ok {
			continue
		}
		spec = resolvedSpec(spec, host.Capabilities)
		if spec.Version == "latest" {
			refs.latest[spec.Arch] = true
		} else {
			refs.pinned[tarballName(spec.Arch, spec.Version)] = true
		}
	}
	dirs := slices.Sorted(maps.Keys(caches))
	results := make([]RunnerSummary, len(dirs))
	nonce := probeNonce()
	args := []string{nonce, tarballPattern.String(), strconv.FormatBool(dryRun)}
	var batch []int
	for i, cache := range dirs {
		results[i].Host = host.Host.Name
		if cache == "/" {
			results[i].Err = fmt.Errorf("refusing to clean cache_dir %q", cache)
			continue
		}
		refs := caches[cache]
		args = append(args, cache, strings.Join(slices.Sorted(maps.Keys(refs.pinned)), "|"),
			strings.Join(slices.Sorted(maps.Keys(refs.latest)), "|"))
		batch = append(batch, i)
	}
	if len(batch) == 0 {
		return results
	}
	res, err := host.transport.Exec(ctx, transport.ExecRequest{Script: cleanCacheBatchScript, Args: args, AsRoot: true})
	var sections map[string]string
	if err == nil {
		sections, err = parseSections(res.Stdout, nonce)
	}
	for i, resultIdx := range batch {
		summary := &results[resultIdx]
		if err != nil {
			summary.Err = err
			continue
		}
		tag := "c." + strconv.Itoa(i)
		output, ok := sections[tag+".out"]
		code, parseErr := strconv.Atoi(strings.TrimSpace(sections[tag+".rc"]))
		switch {
		case !ok || parseErr != nil:
			summary.Err = fmt.Errorf("incomplete cleanup result for cache_dir %q", dirs[resultIdx])
		case code != 0:
			summary.Err = &transport.ExecError{Command: "clean cache_dir " + transport.ShellQuote(dirs[resultIdx]),
				ExitCode: code, Stderr: output}
		case strings.TrimSuffix(output, "\n") != "":
			summary.Actions = strings.Split(strings.TrimSuffix(output, "\n"), "\n")
		}
	}
	return results
}

const cleanCacheBatchScript = frameHelpers + `
nonce=$1 pattern=$2 dry_run=$3
shift 3
index=0
while [ "$#" -gt 0 ]; do
	begin "c.$index.out"
	(
		set -- "$1" "$pattern" "$2" "$3" "$dry_run"
` + cleanCacheScript + `
	) 2>&1
	rc=$?
	end "c.$index.out"
	begin "c.$index.rc"
	printf '%s' "$rc"
	end "c.$index.rc"
	index=$((index + 1))
	shift 3
done
begin done
end done
`

const cleanCacheScript = `set -eu
dir=$1 pattern=$2 pinned=$3 latest=$4 dry_run=$5
if [ ! -e "$dir" ] && [ ! -L "$dir" ]; then exit 0; fi
if ! [ -d "$dir" ] || [ -L "$dir" ] || [ "$(realpath -e -- "$dir")" != "$dir" ]; then
	printf 'invalid or symlinked cache directory: %s\n' "$dir" >&2
	exit 1
fi
cd -- "$dir"
remove() {
	printf 'remove %s/%s\n' "$dir" "$1"
	if [ "$dry_run" = false ]; then rm -f -- "$1"; fi
}
for arch in x64 arm64 arm; do
	newest=
	case "|$latest|" in
		*"|$arch|"*)
			newest=$(
				for file in actions-runner-linux-"$arch"-*.tar.gz; do
					[ -f "$file" ] && [ ! -L "$file" ] || continue
					if printf '%s\n' "$file" | grep -qE "$pattern"; then printf '%s\n' "$file"; fi
				done | LC_ALL=C sort -V | tail -n 1
			) ;;
	esac
	for file in actions-runner-linux-"$arch"-*.tar.gz; do
		[ -f "$file" ] && [ ! -L "$file" ] || continue
		if ! printf '%s\n' "$file" | grep -qE "$pattern"; then continue; fi
		case "|$pinned|$newest|" in *"|$file|"*) continue ;; esac
		remove "$file"
		if [ -f "$file.sha256" ] && [ ! -L "$file.sha256" ]; then remove "$file.sha256"; fi
	done
done
for file in ./*.sha256 ./.*.sha256; do
	[ -f "$file" ] && [ ! -L "$file" ] || continue
	[ -e "${file%.sha256}" ] || remove "${file#./}"
done
find -P . -maxdepth 1 -type f -name '*.part.*' -mmin +1440 \
	-exec sh -c '
		dry_run=$1 dir=$2
		shift 2
		for file do
			printf "remove %s/%s\n" "$dir" "${file#./}"
			if [ "$dry_run" = false ]; then rm -f -- "$file" || exit 1; fi
		done
	' sh "$dry_run" "$dir" {} +
`

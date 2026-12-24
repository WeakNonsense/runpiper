package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/WeakNonsense/runpiper/internal/config"
	"github.com/WeakNonsense/runpiper/internal/systemd"
	"github.com/WeakNonsense/runpiper/internal/transport"
)

// worker_busy returns 0 for a worker, 1 for idle, and 2 if inspection failed.
// For a stopped unit, callers can also supply the cgroup and PID seen before stop.
const workerScript = `
unit_properties() {
	props=$(systemctl show -p LoadState -p ActiveState -p SubState -p UnitFileState -p MainPID -p ControlGroup -p NeedDaemonReload -- "$1") ||
		case "$props" in LoadState=not-found|*'LoadState=not-found
'*|*'
LoadState=not-found') ;; *) return 1 ;; esac
	case "$props" in *LoadState=*) ;; *) return 1 ;; esac
	active= cg= pid=
	while IFS='=' read -r key value; do
		case "$key" in ActiveState) active=$value;; ControlGroup) cg=$value;; MainPID) pid=$value;; esac
	done <<EOF_PROPS
$props
EOF_PROPS
}
worker_busy() {
	found=false
	for group in "$cg" "${1:-}"; do
		case "$group" in /*) ;; *) continue ;; esac
		for file in "/sys/fs/cgroup$group/cgroup.procs" "/sys/fs/cgroup/systemd$group/cgroup.procs"; do
			[ -e "$file" ] || continue
			found=true
			{
				while IFS= read -r proc; do
					[ -r "/proc/$proc/comm" ] || continue
					IFS= read -r comm < "/proc/$proc/comm" 2>/dev/null || continue
					[ "$comm" != Runner.Worker ] || return 0
				done
			} < "$file" || return 2
		done
	done
	[ "$found" = false ] || return 1
	case "${pid:-0}" in ''|0) pid=${2:-0} ;; esac
	[ "$pid" -gt 0 ] || return 1
	processes=$(ps -eo pid=,ppid=,comm=) || return 2
	result=$(printf '%s\n' "$processes" | awk -v root="$pid" '
		{ parent[$1] = $2; if (NF == 3 && $3 == "Runner.Worker") worker[$1] = 1 }
		END {
			for (id in worker)
				for (p = id; p in parent && p > 1; p = parent[p])
					if (parent[p] == root) { print "busy"; exit }
		}') || return 2
	[ "$result" = busy ]
}
`

const frameScript = `
begin() { printf '%s\n' "---RP-$nonce-BEGIN $1---"; }
end() { printf '\n%s\n' "---RP-$nonce-END $1---"; }
file_section() {
	begin "$1"
	cat -- "$2" || exit 1
	end "$1"
}
runner_section() {
	begin "$1.state"
	dir=$2
	if [ -d "$dir" ] || [ -e "$dir" ] || [ -L "$dir" ]; then
		printf 'directory=yes\n'
		if [ -d "$dir" ] && [ -r "$dir" ] && [ -x "$dir" ]; then
			printf 'readable=yes\n'
		fi
	else
		parent=${dir%/*}
		while [ -n "$parent" ] && [ ! -d "$parent" ]; do parent=${parent%/*}; done
		if [ ! -x "${parent:-/}" ]; then printf 'directory=yes\n'; fi
	fi
	if [ -d "$dir" ] && [ -r "$dir" ] && [ -x "$dir" ]; then
		for entry in .runner .credentials .runpiper-meta.json bin/Runner.Listener; do
			if [ -e "$dir/$entry" ] || [ -L "$dir/$entry" ]; then printf '%s=yes\n' "$entry"; fi
		done
		if [ -f "$dir/.runner" ] && [ ! -L "$dir/.runner" ] && [ ! -r "$dir/.runner" ]; then
			printf 'runner_readable=no\n'
		fi
		if [ -f "$dir/.runpiper-meta.json" ] && [ ! -L "$dir/.runpiper-meta.json" ] && [ ! -r "$dir/.runpiper-meta.json" ]; then
			printf 'meta_readable=no\n'
		fi
		if [ -f "$dir/runsvc.sh" ] && [ ! -L "$dir/runsvc.sh" ] &&
			[ "$(stat -c %a -- "$dir/runsvc.sh")" = 755 ] &&
			cmp -s -- "$dir/bin/runsvc.sh" "$dir/runsvc.sh"; then
			printf 'runsvc=yes\nrunsvc_owner=%s\n' "$(stat -c '%U:%G' -- "$dir/runsvc.sh")"
		fi
		for entry in env path; do
			file="$dir/.$entry"
			if [ -f "$file" ] && [ ! -L "$file" ]; then
				printf 'dot%s_regular=yes\ndot%s_mode=%s\ndot%s_owner=%s\n' \
					"$entry" "$entry" "$(stat -c %a -- "$file")" "$entry" "$(stat -c '%U:%G' -- "$file")"
				if [ -r "$file" ]; then printf 'dot%s_readable=yes\n' "$entry"; fi
			fi
		done
		if [ -r "$dir/bin/Runner.Listener.deps.json" ]; then
			version=$(grep -m 1 -E '"Runner\.Listener/[0-9]+\.[0-9]+\.[0-9]+"' "$dir/bin/Runner.Listener.deps.json" |
				sed -nE 's/.*"Runner\.Listener\/([0-9]+\.[0-9]+\.[0-9]+)".*/\1/p')
			printf 'version=%s\n' "$version"
		fi
		if [ "$sizes" = true ] && [ -n "$3" ] && [ -d "$dir/$3" ]; then
			if size=$(du -sh -- "$dir/$3" 2>/dev/null); then
				(set -f; set -- $size; printf 'size=%s\n' "${1:-}")
			fi
		fi
	fi
	end "$1.state"
	if [ -f "$dir/.runner" ] && [ ! -L "$dir/.runner" ] && [ -r "$dir/.runner" ]; then file_section "$1.runner" "$dir/.runner"; fi
	if [ -f "$dir/.runpiper-meta.json" ] && [ ! -L "$dir/.runpiper-meta.json" ] && [ -r "$dir/.runpiper-meta.json" ]; then
		file_section "$1.meta" "$dir/.runpiper-meta.json"
	fi
	if [ -d "$dir" ] && [ -r "$dir" ] && [ -x "$dir" ]; then
		for entry in env path; do
			file="$dir/.$entry"
			if [ -f "$file" ] && [ ! -L "$file" ] && [ -r "$file" ]; then
				file_section "$1.dot$entry" "$file"
			fi
		done
	fi
}
unit_section() {
	begin "$1.unit"
	unit_properties "$2" || exit 1
	printf '%s\n' "$props"
	if [ -e "$3" ] || [ -L "$3" ]; then printf 'exists=yes\n'; fi
	if [ -n "$4" ] && [ -e "$4" ]; then printf 'pending=yes\n'; fi
	if [ -n "$cg" ] || [ "${pid:-0}" -gt 0 ]; then
		rc=0
		worker_busy || rc=$?
		case "$rc" in 0) printf 'busy=yes\n';; 1) ;; *) exit 1;; esac
	fi
	end "$1.unit"
	if [ "$5" = true ] && [ -f "$3" ] && [ -r "$3" ]; then file_section "$1.content" "$3"; fi
}
`

const probeScript = workerScript + frameScript + `
nonce=$1 sizes=$2 units=$3 pending=$4 declared=$5
shift 5
index=0
while [ "$#" -gt 0 ]; do
	runner_section "i.$index" "$2" "$3"
	unit_section "i.$index" "runpiper-$1.service" "$units/runpiper-$1.service" "$pending/$1.pending" true
	index=$((index + 1))
	shift 3
done
for file in "$units"/runpiper-*.service "$units"/actions.runner.*.service "$units"/gh-runner-*.service; do
	[ -e "$file" ] || [ -L "$file" ] || continue
	name=${file##*/}
	case "$name" in *[!a-zA-Z0-9_.@:%\\-]*) continue ;; esac
	case "$name" in
		runpiper-*)
			case "$declared" in *"|$name|"*) continue ;; esac
			unit_section "u.$name" "$name" "$file" "" true
			;;
		*) unit_section "u.$name" "$name" "$file" "" false ;;
	esac
done
begin done
end done
`

func probeNonce() string {
	var data [16]byte
	_, _ = rand.Read(data[:])
	return hex.EncodeToString(data[:])
}

func execProbe(ctx context.Context, t transport.Transport, req transport.ExecRequest) (transport.ExecResult, error) {
	result, err := t.Exec(ctx, req)
	var execErr *transport.ExecError
	if errors.As(err, &execErr) {
		// Probe frames can include private values from a legacy .env.
		diagnostic := *execErr
		diagnostic.Stdout = ""
		err = &diagnostic
	}
	return result, err
}

func parseSections(output, nonce string) (map[string]string, error) {
	prefix := "---RP-" + nonce
	sections := make(map[string]string)
	for output != "" {
		line, rest, _ := strings.Cut(output, "\n")
		tag, ok := strings.CutPrefix(line, prefix+"-BEGIN ")
		if !ok {
			output = rest
			continue
		}
		tag, ok = strings.CutSuffix(tag, "---")
		if !ok {
			return nil, fmt.Errorf("invalid probe frame")
		}
		data, rest, ok := strings.Cut(rest, "\n"+prefix+"-END "+tag+"---\n")
		if _, duplicate := sections[tag]; !ok || duplicate {
			return nil, fmt.Errorf("incomplete or duplicate probe section %q", tag)
		}
		sections[tag] = data
		output = rest
	}
	if _, ok := sections["done"]; !ok {
		return nil, fmt.Errorf("incomplete host probe")
	}
	return sections, nil
}

func properties(data string) map[string]string {
	result := make(map[string]string)
	for line := range strings.SplitSeq(data, "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			result[key] = value
		}
	}
	return result
}

func parseUnit(state map[string]string, content string) UnitState {
	pid, _ := strconv.Atoi(state["MainPID"])
	return UnitState{
		Exists: state["exists"] == "yes", ActiveState: state["ActiveState"],
		SubState: state["SubState"], UnitFileState: state["UnitFileState"],
		MainPID: pid, ControlGroup: state["ControlGroup"], NeedDaemonReload: state["NeedDaemonReload"],
		PendingRestart: state["pending"] == "yes", Content: content,
	}
}

func parseInstance(spec config.RunnerSpec, sections map[string]string, tag string) InstanceProbe {
	state := properties(sections[tag+".state"])
	unit := properties(sections[tag+".unit"])
	dotEnv, hasDotEnv := sections[tag+".dotenv"]
	dotPath, hasDotPath := sections[tag+".dotpath"]
	p := InstanceProbe{
		Spec: spec, DirExists: state["directory"] == "yes", DirReadable: state["readable"] == "yes",
		RunnerExists: state[".runner"] == "yes", CredentialsExist: state[".credentials"] == "yes",
		MetaExists: state[MetaFilename] == "yes", ListenerExists: state["bin/Runner.Listener"] == "yes",
		runnerUnreadable: state["runner_readable"] == "no", metaUnreadable: state["meta_readable"] == "no",
		RunSvcSynced: state["runsvc"] == "yes", runSvcOwner: state["runsvc_owner"], InstalledVersion: state["version"], WorkSize: state["size"],
		DotEnvOK:      hasDotEnv && state["dotenv_regular"] == "yes" && state["dotenv_readable"] == "yes",
		DotEnvContent: dotEnv, DotEnvMode: state["dotenv_mode"], DotEnvOwner: state["dotenv_owner"],
		DotPathOK:      hasDotPath && state["dotpath_regular"] == "yes" && state["dotpath_readable"] == "yes",
		DotPathContent: dotPath, DotPathMode: state["dotpath_mode"], DotPathOwner: state["dotpath_owner"],
		Unit: parseUnit(unit, sections[tag+".content"]), Busy: unit["busy"] == "yes",
	}
	if p.RunnerExists && !p.runnerUnreadable {
		p.RunnerRaw = []byte(sections[tag+".runner"])
		p.Runner, p.RunnerError = decodeRunnerJSON[DotRunner](p.RunnerRaw)
	}
	if p.MetaExists && !p.metaUnreadable {
		p.MetaRaw = []byte(sections[tag+".meta"])
		p.Meta, p.MetaError = decodeRunnerJSON[DeployMeta](p.MetaRaw)
	}
	p.State, p.Diffs = CompareConfig(spec, p)
	return p
}

type inspectedHost struct {
	HostProbe
	transport transport.Transport
}

func (m *Manager) newTransport(host config.HostSpec) (transport.Transport, error) {
	if m.TransportFactory != nil {
		return m.TransportFactory(host)
	}
	return transport.New(host)
}

func (m *Manager) inspectHosts(ctx context.Context, hosts []config.HostSpec, options ProbeOptions) []inspectedHost {
	result := make([]inspectedHost, len(hosts))
	var wg sync.WaitGroup
	for i, host := range hosts {
		wg.Go(func() {
			result[i].Host = host
			t, err := m.newTransport(host)
			if err != nil {
				result[i].Err = err
				return
			}
			result[i].transport = t
			result[i].HostProbe = inspectHost(ctx, t, host, options)
		})
	}
	wg.Wait()
	return result
}

func closeHosts(hosts []inspectedHost) {
	for _, host := range hosts {
		if host.transport != nil {
			_ = host.transport.Close()
		}
	}
}

// InspectHosts performs one read-only probe per host after preflight. Each
// result carries its own error so a failed host does not hide other hosts.
func (m *Manager) InspectHosts(ctx context.Context, hosts []config.HostSpec, options ProbeOptions) []HostProbe {
	inspected := m.inspectHosts(ctx, hosts, options)
	defer closeHosts(inspected)
	result := make([]HostProbe, len(inspected))
	for i, host := range inspected {
		result[i] = host.HostProbe
	}
	return result
}

func inspectHost(ctx context.Context, t transport.Transport, host config.HostSpec, options ProbeOptions) (p HostProbe) {
	p.Host = host
	p.Capabilities, p.Err = t.Preflight(ctx, options.RequirePrivilege)
	if p.Err != nil {
		return p
	}
	nonce := probeNonce()
	var declared strings.Builder
	declared.WriteByte('|')
	for _, spec := range host.Instances {
		declared.WriteString(spec.UnitName())
		declared.WriteByte('|')
	}
	args := []string{nonce, strconv.FormatBool(options.IncludeWorkSize), systemd.SystemdDir, systemd.PendingDir, declared.String()}
	for _, spec := range host.Instances {
		args = append(args, spec.InstanceID, spec.RunnerDir, spec.WorkFolder)
	}
	res, err := execProbe(ctx, t, transport.ExecRequest{
		Script: probeScript, Args: args, AsRoot: options.RequirePrivilege || p.Capabilities.CanSudo,
	})
	if err != nil {
		p.Err = err
		return p
	}
	sections, err := parseSections(res.Stdout, nonce)
	if err != nil {
		p.Err = err
		return p
	}
	for i, spec := range host.Instances {
		tag := "i." + strconv.Itoa(i)
		if _, ok := sections[tag+".state"]; !ok {
			p.Err = fmt.Errorf("probe omitted %s", spec.InstanceID)
			return p
		}
		if _, ok := sections[tag+".unit"]; !ok {
			p.Err = fmt.Errorf("probe omitted unit %s", spec.UnitName())
			return p
		}
		p.Instances = append(p.Instances, parseInstance(spec, sections, tag))
	}
	p.parseUnitScan(sections)
	return p
}

func (p *HostProbe) parseUnitScan(sections map[string]string) {
	for tag, data := range sections {
		name, ok := strings.CutPrefix(tag, "u.")
		if !ok {
			continue
		}
		name, ok = strings.CutSuffix(name, ".unit")
		if !ok {
			continue
		}
		state := properties(data)
		if strings.HasPrefix(name, systemd.UnitPrefix) {
			content := sections["u."+name+".content"]
			meta, managed, err := systemd.ParseManagedHeader(content)
			if !managed {
				err = fmt.Errorf("unit lacks a runpiper ownership header")
			}
			p.OrphanUnits = append(p.OrphanUnits, OrphanUnit{
				Metadata: meta, UnitName: name, ActiveState: state["ActiveState"],
				UnitFileState: state["UnitFileState"], Busy: state["busy"] == "yes", HeaderError: err, content: content,
			})
		} else {
			p.UnmanagedUnits = append(p.UnmanagedUnits, UnmanagedUnit{
				UnitName: name, ActiveState: state["ActiveState"], UnitFileState: state["UnitFileState"],
			})
		}
	}
	slices.SortFunc(p.OrphanUnits, func(a, b OrphanUnit) int { return strings.Compare(a.UnitName, b.UnitName) })
	slices.SortFunc(p.UnmanagedUnits, func(a, b UnmanagedUnit) int { return strings.Compare(a.UnitName, b.UnitName) })
}

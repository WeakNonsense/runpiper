package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/WeakNonsense/runpiper/internal/config"
)

const MetaFilename = ".runpiper-meta.json"

func BuildDeployMeta(spec config.RunnerSpec) DeployMeta {
	return DeployMeta{
		InstanceID: spec.InstanceID, TargetURL: spec.TargetURL(), Scope: spec.Scope,
		RunnerName: spec.RunnerName, RunnerGroup: spec.RunnerGroup, Labels: slices.Clone(spec.Labels),
		WorkFolder: spec.WorkFolder, Ephemeral: spec.Ephemeral, DisableUpdate: spec.DisableUpdate,
	}
}

func MarshalDeployMeta(spec config.RunnerSpec) ([]byte, error) {
	data, err := json.MarshalIndent(BuildDeployMeta(spec), "", "  ")
	return append(data, '\n'), err
}

func decodeRunnerJSON[T any](data []byte) (*T, error) {
	var value *T
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &value); err != nil {
		return nil, err
	}
	if value == nil {
		return nil, fmt.Errorf("expected a JSON object")
	}
	return value, nil
}

func CompareConfig(spec config.RunnerSpec, probe InstanceProbe) (ConfigState, []string) {
	switch {
	case probe.DirExists && !probe.DirReadable:
		return StateUnreadable, []string{"runner directory is unreadable"}
	case probe.runnerUnreadable:
		return StateUnreadable, []string{".runner is unreadable"}
	case probe.metaUnreadable:
		return StateUnreadable, []string{MetaFilename + " is unreadable"}
	case !probe.RunnerExists && !probe.CredentialsExist:
		return StateUnconfigured, nil
	case !probe.RunnerExists:
		return StateBroken, []string{".runner is missing"}
	case !probe.CredentialsExist:
		return StateBroken, []string{".credentials is missing"}
	case probe.Runner == nil || probe.RunnerError != nil:
		return StateBroken, []string{".runner is invalid"}
	}

	actual := probe.Runner
	var diffs []string
	if config.NormalizeURL(actual.GitHubURL) != spec.NormalizeURL() {
		diffs = append(diffs, fmt.Sprintf("gitHubUrl: actual %q, want %q", actual.GitHubURL, spec.TargetURL()))
	}
	if actual.AgentName != spec.RunnerName {
		diffs = append(diffs, fmt.Sprintf("agentName: actual %q, want %q", actual.AgentName, spec.RunnerName))
	}
	if len(diffs) != 0 {
		return StateConflict, diffs
	}

	groupDiffers := spec.Scope != "repo" && spec.RunnerGroup != "" && !strings.EqualFold(actual.PoolName, spec.RunnerGroup)
	if groupDiffers {
		diffs = append(diffs, fmt.Sprintf("runner_group: actual %q, want %q", actual.PoolName, spec.RunnerGroup))
	}
	if actual.WorkFolder != spec.WorkFolder {
		diffs = append(diffs, fmt.Sprintf("work_folder: actual %q, want %q", actual.WorkFolder, spec.WorkFolder))
	}
	switch {
	case !probe.MetaExists:
		diffs = append(diffs, MetaFilename+" is missing")
	case probe.Meta == nil || probe.MetaError != nil:
		diffs = append(diffs, MetaFilename+" is invalid")
	default:
		meta := probe.Meta
		if spec.Scope != "repo" && !groupDiffers && !strings.EqualFold(meta.RunnerGroup, spec.RunnerGroup) {
			diffs = append(diffs, fmt.Sprintf("runner_group: recorded %q, want %q", meta.RunnerGroup, spec.RunnerGroup))
		}
		if !slices.Equal(meta.Labels, spec.Labels) {
			diffs = append(diffs, fmt.Sprintf("labels: actual %q, want %q", meta.Labels, spec.Labels))
		}
		if meta.Ephemeral != spec.Ephemeral {
			diffs = append(diffs, fmt.Sprintf("ephemeral: actual %t, want %t", meta.Ephemeral, spec.Ephemeral))
		}
		if meta.DisableUpdate != spec.DisableUpdate {
			diffs = append(diffs, fmt.Sprintf("disable_update: actual %t, want %t", meta.DisableUpdate, spec.DisableUpdate))
		}
	}
	if len(diffs) != 0 {
		return StateDrifted, diffs
	}
	return StateMatched, nil
}

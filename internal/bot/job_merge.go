package bot

import (
	"encoding/json"
	"sort"

	"github.com/trim21/errgo"
)

func mergeRescanPayloads(existing, incoming string) (string, error) {
	var current, next Job
	if err := json.Unmarshal([]byte(existing), &current); err != nil {
		return "", errgo.Wrap(err, "decode existing job payload")
	}
	if err := json.Unmarshal([]byte(incoming), &next); err != nil {
		return "", errgo.Wrap(err, "decode incoming job payload")
	}
	merged, err := json.Marshal(mergeRescanJobs(current, next))
	if err != nil {
		return "", errgo.Wrap(err, "encode merged job payload")
	}
	return string(merged), nil
}

func mergeRescanJobs(current, next Job) Job {
	merged := current
	if next.Key != "" {
		merged.Key = next.Key
	}
	if next.Repo.FullName != "" {
		merged.Repo = next.Repo
	}
	if next.InstallationID != 0 {
		merged.InstallationID = next.InstallationID
	}
	merged.Targets = mergeJobTargets(current.Targets, next.Targets)
	merged.CommitTargets = mergeCommitTargets(current.CommitTargets, next.CommitTargets)
	merged.FullRescan = current.FullRescan || next.FullRescan
	if next.InvalidateConfig && next.PreviousDefaultBranchSHA != "" &&
		(!current.InvalidateConfig || current.PreviousDefaultBranchSHA == "") {
		merged.PreviousDefaultBranchSHA = next.PreviousDefaultBranchSHA
	}
	merged.InvalidateConfig = current.InvalidateConfig || next.InvalidateConfig
	merged.RefreshDefaultBranch = current.RefreshDefaultBranch || next.RefreshDefaultBranch
	merged.DiscoveredAt = earliestDiscoveredAt(current.DiscoveredAt, next.DiscoveredAt)
	return merged
}

func appendJobTarget(targets []JobTarget, target JobTarget) []JobTarget {
	if target.PR <= 0 {
		return targets
	}
	target.CheckNames = mergeCheckNames(nil, target.CheckNames)
	for i := range targets {
		if targets[i].PR != target.PR {
			continue
		}
		if target.DiscoveredAt != 0 && (targets[i].DiscoveredAt == 0 || target.DiscoveredAt < targets[i].DiscoveredAt) {
			targets[i].DiscoveredAt = target.DiscoveredAt
		}
		targets[i].NewCommit = targets[i].NewCommit || target.NewCommit
		targets[i].CheckNames = mergeCheckNames(targets[i].CheckNames, target.CheckNames)
		if targets[i].CheckOnly && target.CheckOnly {
			if targets[i].HeadSHA == "" {
				targets[i].HeadSHA = target.HeadSHA
			} else if target.HeadSHA == "" || targets[i].HeadSHA != target.HeadSHA {
				targets[i].HeadSHA = ""
			}
		} else {
			targets[i].CheckOnly = false
			targets[i].HeadSHA = ""
			targets[i].CheckNames = nil
		}
		return targets
	}
	return append(targets, target)
}

func appendCommitTarget(targets []CommitTarget, target CommitTarget) []CommitTarget {
	if target.SHA == "" {
		return targets
	}
	target.CheckNames = mergeCheckNames(nil, target.CheckNames)
	for i := range targets {
		if targets[i].SHA != target.SHA {
			continue
		}
		if target.DiscoveredAt != 0 && (targets[i].DiscoveredAt == 0 || target.DiscoveredAt < targets[i].DiscoveredAt) {
			targets[i].DiscoveredAt = target.DiscoveredAt
		}
		targets[i].CheckNames = mergeCheckNames(targets[i].CheckNames, target.CheckNames)
		return targets
	}
	return append(targets, target)
}

func mergeJobTargets(current, next []JobTarget) []JobTarget {
	merged := make([]JobTarget, 0, len(current)+len(next))
	for _, target := range current {
		merged = appendJobTarget(merged, target)
	}
	for _, target := range next {
		merged = appendJobTarget(merged, target)
	}
	return merged
}

func mergeCommitTargets(current, next []CommitTarget) []CommitTarget {
	merged := make([]CommitTarget, 0, len(current)+len(next))
	for _, target := range current {
		merged = appendCommitTarget(merged, target)
	}
	for _, target := range next {
		merged = appendCommitTarget(merged, target)
	}
	return merged
}

func earliestDiscoveredAt(current, next int64) int64 {
	switch {
	case current == 0:
		return next
	case next == 0:
		return current
	case next < current:
		return next
	default:
		return current
	}
}

func mergeCheckNames(current, next []string) []string {
	set := make(map[string]struct{}, len(current)+len(next))
	for _, name := range current {
		if name != "" {
			set[name] = struct{}{}
		}
	}
	for _, name := range next {
		if name != "" {
			set[name] = struct{}{}
		}
	}
	if len(set) == 0 {
		return nil
	}
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

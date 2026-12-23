package bot

import (
	"encoding/json"
	"fmt"
)

func mergeRescanPayloads(existing, incoming string) (string, error) {
	var current, next Job
	if err := json.Unmarshal([]byte(existing), &current); err != nil {
		return "", fmt.Errorf("decode existing job payload: %w", err)
	}
	if err := json.Unmarshal([]byte(incoming), &next); err != nil {
		return "", fmt.Errorf("decode incoming job payload: %w", err)
	}
	merged, err := json.Marshal(mergeRescanJobs(current, next))
	if err != nil {
		return "", fmt.Errorf("encode merged job payload: %w", err)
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
	merged.FocusPR = mergeFocusPR(current.FocusPR, next.FocusPR)
	merged.NewCommitPR = mergeNewCommitPR(current, next, merged.FocusPR)
	merged.InvalidateConfig = current.InvalidateConfig || next.InvalidateConfig
	merged.RefreshDefaultBranch = current.RefreshDefaultBranch || next.RefreshDefaultBranch
	merged.DiscoveredAt = earliestDiscoveredAt(current.DiscoveredAt, next.DiscoveredAt)
	return merged
}

func mergeFocusPR(current, next int) int {
	if current == next {
		return current
	}
	return 0
}

func mergeNewCommitPR(current, next Job, focusPR int) int {
	if focusPR == 0 {
		return 0
	}
	if current.FocusPR == focusPR && current.NewCommitPR == focusPR {
		return focusPR
	}
	if next.FocusPR == focusPR && next.NewCommitPR == focusPR {
		return focusPR
	}
	return 0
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

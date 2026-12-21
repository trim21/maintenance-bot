package rules

import "time"

type CheckState string

const (
	CheckSuccess CheckState = "success"
	CheckFailure CheckState = "failure"
	CheckNeutral CheckState = "neutral"
	CheckSkipped CheckState = "skipped"
	CheckPending CheckState = "pending"
	CheckMissing CheckState = "missing"
)

// PRState is the immutable snapshot conditions are evaluated against.
type PRState struct {
	Owner  string
	Repo   string
	Number int

	Title      string
	BaseBranch string
	HeadBranch string
	Author     string
	Labels     map[string]bool
	Draft      bool
	Merged     bool
	Closed     bool
	CreatedAt  time.Time
	Now        time.Time

	Conflict                bool
	CommitsBehind           int
	ApprovedReviews         int
	ChangesRequestedReviews int
	UnresolvedThreads       int
	Checks                  map[string]CheckState
}

func (s *PRState) checkState(name string) CheckState {
	if s.Checks == nil {
		return CheckMissing
	}
	state, ok := s.Checks[name]
	if !ok || state == "" {
		return CheckMissing
	}
	return state
}

// CollectCheckNames returns the check names referenced by a condition tree.
func CollectCheckNames(c Condition) []string {
	set := make(map[string]struct{})
	collectCheckNames(c, set)
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	return out
}

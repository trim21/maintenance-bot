package rules

import (
	"strings"
	"time"
)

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
	HeadSHA    string
	BaseBranch string
	HeadBranch string
	HeadRepo   string
	Author     string
	Labels     map[string]bool
	Draft      bool
	Merged     bool
	Closed     bool
	CreatedAt  time.Time
	Now        time.Time

	Conflict           bool
	CommitsBehind      int
	ApprovedBy         []string
	ChangesRequestedBy []string
	UnresolvedThreads  int
	ReviewDecision     string
	Checks             map[string]CheckState
	AllChecks          map[string][]CheckState
}

func (s *PRState) SameRepo() bool {
	return s.HeadRepo != "" && s.Owner != "" && s.Repo != "" &&
		strings.EqualFold(s.HeadRepo, s.Owner+"/"+s.Repo)
}

func (s *PRState) CheckStates(name string) []CheckState {
	if len(s.AllChecks[name]) > 0 {
		return s.AllChecks[name]
	}
	if s.Checks != nil {
		if state, ok := s.Checks[name]; ok && state != "" {
			return []CheckState{state}
		}
	}
	return []CheckState{CheckMissing}
}

func (s *PRState) HasCheckState(name string, want CheckState) bool {
	for _, state := range s.CheckStates(name) {
		if state == want {
			return true
		}
	}
	return false
}

func (s *PRState) checkState(name string) CheckState {
	return s.CheckStates(name)[0]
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

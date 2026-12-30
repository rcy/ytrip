// Package jobstate contains helpers for reasoning about River job states.
package jobstate

import "github.com/riverqueue/river/rivertype"

// ActiveStates returns the River states in which a job is queued or in
// progress. Jobs in these states are treated as active for uniqueness checks
// and UI polling.
func ActiveStates() []rivertype.JobState {
	return []rivertype.JobState{
		rivertype.JobStateAvailable,
		rivertype.JobStatePending,
		rivertype.JobStateRunning,
		rivertype.JobStateScheduled,
		rivertype.JobStateRetryable,
	}
}

// IsActive reports whether a River job state string (as stored in
// river_job.state) is queued or in progress.
func IsActive(state string) bool {
	switch state {
	case "available", "pending", "running", "scheduled", "retryable":
		return true
	}
	return false
}

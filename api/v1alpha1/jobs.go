package v1alpha1

import "strings"

// Reasons returned by JobsSpec.Accepts.
const (
	AcceptNoSelection = "no job selection"
	AcceptSelected    = "selected"
	AcceptNotSelected = "not selected"
	AcceptNewAuto     = "new job, spec.jobs.newJobs is auto"
	AcceptNewManual   = "new job, spec.jobs.newJobs is manual"
)

// Accepts applies the job selection to a job offered by GitHub whose key
// ("workflow.yml:job-id") is key, or "" when it could not be resolved:
//
//   - Run and Known both empty: accept (no selection was made).
//   - key in Run: accept.
//   - key in Known but not in Run: reject; the job is left for other runners.
//   - otherwise the job is new (an unresolved key counts as new): accept
//     only when NewJobs is auto (or unset).
//
// Keys compare case-insensitively, as GitHub treats job ids.
func (j JobsSpec) Accepts(key string) (accept bool, reason string) {
	if len(j.Run) == 0 && len(j.Known) == 0 {
		return true, AcceptNoSelection
	}
	if key != "" {
		if containsFold(j.Run, key) {
			return true, AcceptSelected
		}
		if containsFold(j.Known, key) {
			return false, AcceptNotSelected
		}
	}
	if j.NewJobs == NewJobsManual {
		return false, AcceptNewManual
	}
	return true, AcceptNewAuto
}

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

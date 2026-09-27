package v1alpha1

import "time"

// SetCondition adds or updates the condition of c.Type in conds, following
// metav1 semantics: LastTransitionTime only moves when Status changes. On a
// transition it takes c.LastTransitionTime, or now when that is zero. It
// reports whether anything in the list changed.
func SetCondition(conds *[]Condition, c Condition, now time.Time) (changed bool) {
	if conds == nil {
		return false
	}
	existing := FindCondition(*conds, c.Type)
	if existing == nil {
		if c.LastTransitionTime.IsZero() {
			c.LastTransitionTime = now
		}
		*conds = append(*conds, c)
		return true
	}
	if existing.Status != c.Status {
		existing.Status = c.Status
		existing.LastTransitionTime = c.LastTransitionTime
		if existing.LastTransitionTime.IsZero() {
			existing.LastTransitionTime = now
		}
		changed = true
	}
	if existing.Reason != c.Reason {
		existing.Reason = c.Reason
		changed = true
	}
	if existing.Message != c.Message {
		existing.Message = c.Message
		changed = true
	}
	if existing.ObservedGeneration != c.ObservedGeneration {
		existing.ObservedGeneration = c.ObservedGeneration
		changed = true
	}
	return changed
}

// FindCondition returns a pointer into conds for the condition of type t,
// or nil if absent.
func FindCondition(conds []Condition, t string) *Condition {
	for i := range conds {
		if conds[i].Type == t {
			return &conds[i]
		}
	}
	return nil
}

// IsTrue reports whether the condition of type t is present and True.
func IsTrue(conds []Condition, t string) bool {
	c := FindCondition(conds, t)
	return c != nil && c.Status == ConditionTrue
}

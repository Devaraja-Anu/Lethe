package engine

import (
	"time"
)

// Disposition represents the processing eligibility classification for a row.
type Disposition string

const (
	// DispositionSkip indicates the row should not be processed.
	DispositionSkip Disposition = "SKIP"
	// DispositionProcess indicates the row is expired and eligible for deletion or anonymization.
	DispositionProcess Disposition = "PROCESS"
)

// Reason indicates why a particular Disposition was reached.
type Reason string

const (
	// ReasonExpired indicates the record has passed the retention cutoff,
	// is not held by row or rule, and has not already been anonymized.
	ReasonExpired Reason = "EXPIRED"

	// ReasonHeldByRow indicates the record matches an active row-level hold in lethe_holds.
	ReasonHeldByRow Reason = "HELD_BY_ROW"

	// ReasonHeldByRule indicates the record matches a policy-level rule predicate (hold_if).
	ReasonHeldByRule Reason = "HELD_BY_RULE"

	// ReasonNullTrigger indicates the trigger column is NULL, so retention duration cannot be computed.
	ReasonNullTrigger Reason = "NULL_TRIGGER"

	// ReasonAlreadyAnonymized indicates the record's anonymized marker is already set.
	ReasonAlreadyAnonymized Reason = "ALREADY_ANONYMIZED"

	// ReasonNotYetExpired indicates the record's trigger timestamp is at or after the retention cutoff.
	ReasonNotYetExpired Reason = "NOT_YET_EXPIRED"
)

// Facts contains the attributes of a single record necessary for determining eligibility.
type Facts struct {
	// Trigger is the timestamp of the row determining expiration (e.g. last_activity_at).
	// If nil, the trigger column is NULL.
	Trigger *time.Time

	// AnonymizedAt is the timestamp marker indicating the row has already been anonymized.
	// If non-nil, the record is considered already anonymized.
	AnonymizedAt *time.Time

	// HeldByRule is true if the entity's hold_if predicate evaluates to true for this record.
	HeldByRule bool

	// HeldByRow is true if an active legal hold exists in lethe_holds for this entity and record ID.
	HeldByRow bool
}

// Classify is a pure, deterministic function that evaluates row facts against a retention cutoff.
// It returns a Disposition (PROCESS or SKIP) and an explanatory Reason code.
//
// Evaluation precedence:
// 1. NULL_TRIGGER: If Trigger is nil, the record cannot expire.
// 2. ALREADY_ANONYMIZED: If AnonymizedAt is non-nil, the record has already been redacted.
// 3. NOT_YET_EXPIRED: If Trigger >= cutoff, retention has not elapsed.
// 4. HELD_BY_RULE: If HeldByRule is true, policy predicate protects the row.
// 5. HELD_BY_ROW: If HeldByRow is true, an active legal hold protects the row.
// 6. EXPIRED: Otherwise, the record is expired and eligible for processing.
func Classify(facts Facts, cutoff time.Time) (Disposition, Reason) {
	if facts.Trigger == nil {
		return DispositionSkip, ReasonNullTrigger
	}

	if facts.AnonymizedAt != nil {
		return DispositionSkip, ReasonAlreadyAnonymized
	}

	// Trigger must be strictly before cutoff to be expired (< cutoff).
	// If Trigger is at or after cutoff, it is not yet expired.
	if !facts.Trigger.Before(cutoff) {
		return DispositionSkip, ReasonNotYetExpired
	}

	if facts.HeldByRule {
		return DispositionSkip, ReasonHeldByRule
	}

	if facts.HeldByRow {
		return DispositionSkip, ReasonHeldByRow
	}

	return DispositionProcess, ReasonExpired
}

package engine_test

import (
	"testing"
	"time"

	"github.com/devaraja-anu/lethe/engine"
)

func TestClassify(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	cutoff := now.AddDate(-3, 0, 0) // 3 years ago: 2023-11-24 12:00:00 UTC

	tPast := cutoff.Add(-24 * time.Hour) // 1 day before cutoff (expired)
	tFuture := cutoff.Add(24 * time.Hour) // 1 day after cutoff (not yet expired)
	tBoundary := cutoff                   // exactly at cutoff

	tAnon := now.AddDate(-1, 0, 0)

	tests := []struct {
		name            string
		facts           engine.Facts
		wantDisposition engine.Disposition
		wantReason      engine.Reason
	}{
		{
			name: "eligible expired record",
			facts: engine.Facts{
				Trigger:      &tPast,
				AnonymizedAt: nil,
				HeldByRule:   false,
				HeldByRow:    false,
			},
			wantDisposition: engine.DispositionProcess,
			wantReason:      engine.ReasonExpired,
		},
		{
			name: "null trigger column",
			facts: engine.Facts{
				Trigger:      nil,
				AnonymizedAt: nil,
				HeldByRule:   false,
				HeldByRow:    false,
			},
			wantDisposition: engine.DispositionSkip,
			wantReason:      engine.ReasonNullTrigger,
		},
		{
			name: "null trigger with active holds still returns NULL_TRIGGER",
			facts: engine.Facts{
				Trigger:      nil,
				AnonymizedAt: nil,
				HeldByRule:   true,
				HeldByRow:    true,
			},
			wantDisposition: engine.DispositionSkip,
			wantReason:      engine.ReasonNullTrigger,
		},
		{
			name: "already anonymized record",
			facts: engine.Facts{
				Trigger:      &tPast,
				AnonymizedAt: &tAnon,
				HeldByRule:   false,
				HeldByRow:    false,
			},
			wantDisposition: engine.DispositionSkip,
			wantReason:      engine.ReasonAlreadyAnonymized,
		},
		{
			name: "already anonymized with active hold returns ALREADY_ANONYMIZED",
			facts: engine.Facts{
				Trigger:      &tPast,
				AnonymizedAt: &tAnon,
				HeldByRule:   true,
				HeldByRow:    true,
			},
			wantDisposition: engine.DispositionSkip,
			wantReason:      engine.ReasonAlreadyAnonymized,
		},
		{
			name: "not yet expired record",
			facts: engine.Facts{
				Trigger:      &tFuture,
				AnonymizedAt: nil,
				HeldByRule:   false,
				HeldByRow:    false,
			},
			wantDisposition: engine.DispositionSkip,
			wantReason:      engine.ReasonNotYetExpired,
		},
		{
			name: "exact boundary timestamp is not yet expired",
			facts: engine.Facts{
				Trigger:      &tBoundary,
				AnonymizedAt: nil,
				HeldByRule:   false,
				HeldByRow:    false,
			},
			wantDisposition: engine.DispositionSkip,
			wantReason:      engine.ReasonNotYetExpired,
		},
		{
			name: "microsecond before cutoff is expired",
			facts: func() engine.Facts {
				ts := cutoff.Add(-1 * time.Microsecond)
				return engine.Facts{
					Trigger: &ts,
				}
			}(),
			wantDisposition: engine.DispositionProcess,
			wantReason:      engine.ReasonExpired,
		},
		{
			name: "microsecond after cutoff is not yet expired",
			facts: func() engine.Facts {
				ts := cutoff.Add(1 * time.Microsecond)
				return engine.Facts{
					Trigger: &ts,
				}
			}(),
			wantDisposition: engine.DispositionSkip,
			wantReason:      engine.ReasonNotYetExpired,
		},
		{
			name: "held by rule predicate",
			facts: engine.Facts{
				Trigger:      &tPast,
				AnonymizedAt: nil,
				HeldByRule:   true,
				HeldByRow:    false,
			},
			wantDisposition: engine.DispositionSkip,
			wantReason:      engine.ReasonHeldByRule,
		},
		{
			name: "held by row in lethe_holds",
			facts: engine.Facts{
				Trigger:      &tPast,
				AnonymizedAt: nil,
				HeldByRule:   false,
				HeldByRow:    true,
			},
			wantDisposition: engine.DispositionSkip,
			wantReason:      engine.ReasonHeldByRow,
		},
		{
			name: "held by both rule and row prioritizes rule",
			facts: engine.Facts{
				Trigger:      &tPast,
				AnonymizedAt: nil,
				HeldByRule:   true,
				HeldByRow:    true,
			},
			wantDisposition: engine.DispositionSkip,
			wantReason:      engine.ReasonHeldByRule,
		},
		{
			name: "future record with holds is NOT_YET_EXPIRED",
			facts: engine.Facts{
				Trigger:      &tFuture,
				AnonymizedAt: nil,
				HeldByRule:   true,
				HeldByRow:    true,
			},
			wantDisposition: engine.DispositionSkip,
			wantReason:      engine.ReasonNotYetExpired,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotDisposition, gotReason := engine.Classify(tt.facts, cutoff)
			if gotDisposition != tt.wantDisposition {
				t.Errorf("Classify() disposition = %v, want %v", gotDisposition, tt.wantDisposition)
			}
			if gotReason != tt.wantReason {
				t.Errorf("Classify() reason = %v, want %v", gotReason, tt.wantReason)
			}
		})
	}
}

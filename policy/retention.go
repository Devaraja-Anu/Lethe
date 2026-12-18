package policy

import (
	"errors"
	"fmt"
	"strconv"
	"time"
)

var (
	// ErrEmptyRetention is returned when an empty retention string is provided.
	ErrEmptyRetention = errors.New("retention duration cannot be empty")

	// ErrInvalidRetentionFormat is returned when the retention string does not conform to [1-9][0-9]*[dmy].
	ErrInvalidRetentionFormat = errors.New("invalid retention format; must be a positive integer followed by 'd' (days), 'm' (months), or 'y' (years) (e.g. '3y', '90d')")

	// ErrZeroRetention is returned when a retention duration is zero.
	ErrZeroRetention = errors.New("retention duration must be greater than zero")
)

// Retention represents a calendar-aware retention duration window.
// It explicitly avoids time.Duration nanosecond approximations to prevent
// calendar and leap-year drift under statutory retention requirements (ADR 2).
type Retention struct {
	Years  int
	Months int
	Days   int
}

// ParseRetention parses a declarative retention duration string (e.g. "3y", "6m", "90d").
// Accepted units:
//   - 'y': Calendar years
//   - 'm': Calendar months
//   - 'd': Days
//
// The value must be a strictly positive integer. Compound units (e.g. "1y6m") and
// non-calendar units (e.g. "h", "s", "w") are rejected.
func ParseRetention(s string) (Retention, error) {
	if s == "" {
		return Retention{}, ErrEmptyRetention
	}

	unit := s[len(s)-1]
	numStr := s[:len(s)-1]

	if numStr == "" {
		return Retention{}, ErrInvalidRetentionFormat
	}

	val, err := strconv.Atoi(numStr)
	if err != nil {
		return Retention{}, fmt.Errorf("%w: %v", ErrInvalidRetentionFormat, err)
	}

	if val <= 0 {
		return Retention{}, ErrZeroRetention
	}

	switch unit {
	case 'y':
		return Retention{Years: val}, nil
	case 'm':
		return Retention{Months: val}, nil
	case 'd':
		return Retention{Days: val}, nil
	default:
		return Retention{}, ErrInvalidRetentionFormat
	}
}

// IsZero returns true if no retention duration is specified.
func (r Retention) IsZero() bool {
	return r.Years == 0 && r.Months == 0 && r.Days == 0
}

// String returns the canonical declarative string representation of the retention duration.
func (r Retention) String() string {
	switch {
	case r.Years > 0 && r.Months == 0 && r.Days == 0:
		return fmt.Sprintf("%dy", r.Years)
	case r.Months > 0 && r.Years == 0 && r.Days == 0:
		return fmt.Sprintf("%dm", r.Months)
	case r.Days > 0 && r.Years == 0 && r.Months == 0:
		return fmt.Sprintf("%dd", r.Days)
	case r.IsZero():
		return "0d"
	default:
		// Fallback for composite/programmatic instances if ever constructed
		return fmt.Sprintf("%dy%dm%dd", r.Years, r.Months, r.Days)
	}
}

// Cutoff computes the point-in-time UTC timestamp before which database rows are expired:
//
//	cutoff = runStart - retention
//
// Years and months are subtracted with day-of-month clamping (e.g. 2028-02-29 - 1y = 2027-02-28,
// 2024-03-31 - 1m = 2024-02-29) before subtracting days, avoiding both nanosecond drift and
// time.Time.AddDate month-overflow normalization.
func Cutoff(runStart time.Time, r Retention) time.Time {
	t := runStart.UTC()
	if r.Years != 0 || r.Months != 0 {
		totalMonths := t.Year()*12 + int(t.Month()-1) - (r.Years*12 + r.Months)
		targetYear := totalMonths / 12
		remMonths := totalMonths % 12
		if remMonths < 0 {
			remMonths += 12
			targetYear--
		}
		targetMonth := time.Month(remMonths + 1)

		maxDay := daysInMonth(targetYear, targetMonth)
		day := t.Day()
		if day > maxDay {
			day = maxDay
		}
		t = time.Date(targetYear, targetMonth, day, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
	}
	if r.Days != 0 {
		t = t.AddDate(0, 0, -r.Days)
	}
	return t
}

func daysInMonth(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// Cutoff is a convenience method on Retention that calculates the retention cutoff date.
func (r Retention) Cutoff(runStart time.Time) time.Time {
	return Cutoff(runStart, r)
}

// RetentionDuration parses and returns the entity's configured calendar retention duration.
func (e *EntityPolicy) RetentionDuration() (Retention, error) {
	return ParseRetention(e.Retention)
}

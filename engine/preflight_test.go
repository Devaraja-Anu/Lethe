package engine_test

import (
	"strings"
	"testing"

	"github.com/devaraja-anu/lethe/engine"
)

func TestIssueString(t *testing.T) {
	issue := engine.Issue{
		Entity:     "users",
		Table:      "user_orders",
		Column:     "user_id",
		Constraint: "user_orders_user_id_fkey",
		Kind:       engine.IssueUncoveredForeignKey,
		Message:    "uncovered FK",
	}
	got := issue.String()
	for _, want := range []string{
		"[UNCOVERED_FOREIGN_KEY]",
		`entity "users"`,
		`table "user_orders"`,
		`column "user_id"`,
		`constraint "user_orders_user_id_fkey"`,
		"uncovered FK",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("Issue.String() = %q, expected to contain %q", got, want)
		}
	}
}

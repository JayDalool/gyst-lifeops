package services

import (
	"testing"

	"lifeops-tracker/internal/spendmeter"
)

// spendmeter cannot import services, so it keeps its own copy of the audit
// action name for a correction; the two must never drift apart.
func TestSpendCorrectionAuditActionNamesMatch(t *testing.T) {
	if spendmeter.AuditActionCorrect != AuditActionAIUsageCorrect {
		t.Fatalf("spendmeter %q != services %q", spendmeter.AuditActionCorrect, AuditActionAIUsageCorrect)
	}
}

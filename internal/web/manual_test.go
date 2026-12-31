package web

import (
	"slices"
	"strings"
	"testing"

	"familyhub/internal/domain"
)

// Nothing in the web may present a manual change as deployed.
func TestManualDeployLabel(t *testing.T) {
	got := label(stateLabels, domain.StateManualDeploy)
	if !strings.Contains(got, "NENASAZENO") || !slices.Contains(stateOrder, domain.StateManualDeploy) {
		t.Fatalf("label %q", got)
	}
}

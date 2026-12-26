//go:build !benchfaults

package mcp

import (
	"context"
	"testing"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/faults"
)

// The distributed build cannot be made to tamper or replay: Arm refuses and
// the authority client presents what it was given.
func TestDistributedAuthorityClientIgnoresFaults(t *testing.T) {
	if faults.Arm(faults.TamperToken) == nil || faults.Arm(faults.ConsumedChallenge) == nil {
		t.Fatal("arming must be refused in a distributed build")
	}
	client := &interactionAuthorityClient{}
	if _, err := client.Claim(context.Background(), "g", interactionClaimBinding{}); err == nil {
		t.Fatal("unconfigured authority must fail, faults or not")
	}
}

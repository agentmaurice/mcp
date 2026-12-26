// Package profile holds the instance-side session of a web entity: one
// isolated browser profile per person and per entity, a sealed copy of the
// session state, and a vault-resolved password login (AGENT-1971, lot A).
//
// Invariants: no secret (password, cookie, token) ever reaches a log, a tool
// result, a transcript or an error message; the model never sees a credential;
// there is no assisted login, no CAPTCHA solving and no device impersonation.
package profile

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

// Ref derives the opaque profile reference of a (person, entity) pair. Two
// distinct pairs never share a reference, so they never share a profile.
func Ref(personRef, entityRef string) (string, error) {
	person, entity := personRef, entityRef
	if person == "" || entity == "" {
		return "", shared.ErrValidation("person_ref and entity_ref are required")
	}
	// No trimming: "alice" and "alice " must not be one profile (AGENT-2146).
	if !shared.ValidIdentityRef(person) || !shared.ValidIdentityRef(entity) {
		return "", shared.ErrValidation("person_ref and entity_ref must be canonical identifiers ([A-Za-z0-9._:@-], no spaces)")
	}
	// Length-prefixed: no two distinct pairs share a preimage.
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s|%d:%s", len(person), person, len(entity), entity)))
	return shared.ProfileKeyPrefix + hex.EncodeToString(sum[:16]), nil
}

// fileID is the storage identifier of a profile reference.
func fileID(ref string) string {
	return strings.TrimPrefix(ref, shared.ProfileKeyPrefix)
}

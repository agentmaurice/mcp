package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/faults"
)

const (
	interactionAuthorityURLKey   = "BROWSER_INTERACTION_AUTHORITY_URL"
	interactionAuthorityKeyFile  = "BROWSER_INTERACTION_AUTHORITY_KEY_FILE"
	interactionAuthorityMaxBytes = 1 << 20
)

// interactionAuthority is the authenticated control-plane boundary for the
// bounded replay tool. The MCP caller never supplies its bearer key.
type interactionAuthority interface {
	Claim(context.Context, string, interactionClaimBinding) (interactionAuthorityClaim, error)
	Begin(context.Context, string, int64) (interactionAuthorityClaim, error)
	Confirm(context.Context, string, int64, interactionAuthorityObservation) (json.RawMessage, error)
	Reconcile(context.Context, string, int64, interactionAuthorityObservation) (json.RawMessage, error)
}

type interactionClaimBinding struct {
	SessionRef    string `json:"session_ref"`
	ContextRef    string `json:"context_ref"`
	OpportunityID string `json:"opportunity_id"`
	OperationID   string `json:"operation_id"`
	ExecutionRef  string `json:"execution_ref"`
	StepRef       string `json:"step_ref"`
}

type interactionAuthorityClaim struct {
	Decision       string          `json:"decision"`
	Generation     int64           `json:"generation"`
	ExpiresAt      string          `json:"expires_at"`
	SessionRef     string          `json:"session_ref"`
	ContextRef     string          `json:"context_ref"`
	OpportunityID  string          `json:"opportunity_id"`
	OperationID    string          `json:"operation_id"`
	ExecutionRef   string          `json:"execution_ref"`
	StepRef        string          `json:"step_ref"`
	ProofChallenge string          `json:"proof_challenge,omitempty"`
	Receipt        json.RawMessage `json:"receipt,omitempty"`
}

type interactionAuthorityObservation struct {
	ObservationRef string `json:"observation_ref"`
	Path           string `json:"path"`
	VisibleHeading string `json:"visible_heading"`
	ProofChallenge string `json:"proof_challenge"`
}

type interactionAuthorityClient struct {
	endpoint string
	key      string
	http     *http.Client
}

func newInteractionAuthorityFromEnv() *interactionAuthorityClient {
	c := &interactionAuthorityClient{http: &http.Client{Timeout: 10 * time.Second}}
	endpoint := strings.TrimSpace(os.Getenv(interactionAuthorityURLKey))
	keyFile := strings.TrimSpace(os.Getenv(interactionAuthorityKeyFile))
	if endpoint == "" || keyFile == "" {
		return c
	}
	parsed, err := validateInteractionAuthorityURL(endpoint)
	if err != nil {
		return &interactionAuthorityClient{endpoint: "", http: c.http}
	}
	keyBytes, err := os.ReadFile(keyFile)
	if err != nil {
		return &interactionAuthorityClient{endpoint: parsed.String(), http: c.http}
	}
	if info, statErr := os.Stat(keyFile); statErr != nil || info.Mode().Perm()&0o077 != 0 {
		return &interactionAuthorityClient{endpoint: parsed.String(), http: c.http}
	}
	key := strings.TrimSpace(string(keyBytes))
	if key == "" || strings.ContainsAny(key, "\x00\r\n") {
		return &interactionAuthorityClient{endpoint: parsed.String(), http: c.http}
	}
	c.endpoint = parsed.String()
	c.key = key
	c.http.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return c
}

func newInteractionAuthorityForTest(endpoint, key string, client *http.Client) (*interactionAuthorityClient, error) {
	parsed, err := validateInteractionAuthorityURL(endpoint)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(key) == "" {
		return nil, errors.New("interaction authority test key is empty")
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	return &interactionAuthorityClient{endpoint: parsed.String(), key: key, http: client}, nil
}

func validateInteractionAuthorityURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("interaction authority URL must be an absolute HTTPS URL or loopback HTTP URL")
	}
	if u.Scheme == "https" {
		return u, nil
	}
	if u.Scheme == "http" {
		host := strings.ToLower(u.Hostname())
		if host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return u, nil
		}
	}
	return nil, errors.New("interaction authority URL must be HTTPS, or HTTP on loopback")
}

func (c *interactionAuthorityClient) Claim(ctx context.Context, grant string, expected interactionClaimBinding) (interactionAuthorityClaim, error) {
	var claim interactionAuthorityClaim
	grant = faults.Mutate(faults.TamperToken, grant) // bench only: a no-op in the distributed build
	req := struct {
		Grant    string                  `json:"grant"`
		Phase    string                  `json:"phase"`
		Expected interactionClaimBinding `json:"expected"`
	}{grant, "claim", expected}
	if err := c.post(ctx, req, &claim); err != nil {
		return claim, err
	}
	if err := validateInteractionAuthorityClaim(claim); err != nil {
		return claim, err
	}
	return claim, nil
}

// Begin asks the authority to turn a reservation into a dispatch decision.
// The reservation is deliberately not enough to touch the browser: unlike
// Claim, this request carries only the authority generation, never a caller
// supplied expected binding that could be mistaken for a capability.
func (c *interactionAuthorityClient) Begin(ctx context.Context, grant string, generation int64) (interactionAuthorityClaim, error) {
	if generation < 1 {
		return interactionAuthorityClaim{}, errors.New("interaction authority generation must be positive")
	}
	var claim interactionAuthorityClaim
	payload := struct {
		Grant      string `json:"grant"`
		Phase      string `json:"phase"`
		Generation int64  `json:"generation"`
	}{grant, "begin", generation}
	if err := c.post(ctx, payload, &claim); err != nil {
		return claim, err
	}
	if err := validateInteractionAuthorityClaim(claim); err != nil {
		return claim, err
	}
	return claim, nil
}

func (c *interactionAuthorityClient) Confirm(ctx context.Context, grant string, generation int64, observation interactionAuthorityObservation) (json.RawMessage, error) {
	return c.finalize(ctx, grant, "confirm", generation, observation)
}

func (c *interactionAuthorityClient) Reconcile(ctx context.Context, grant string, generation int64, observation interactionAuthorityObservation) (json.RawMessage, error) {
	return c.finalize(ctx, grant, "reconcile", generation, observation)
}

func (c *interactionAuthorityClient) finalize(ctx context.Context, grant, phase string, generation int64, observation interactionAuthorityObservation) (json.RawMessage, error) {
	if generation < 1 {
		return nil, errors.New("interaction authority generation must be positive")
	}
	if !validInteractionAuthorityRef(observation.ProofChallenge) {
		return nil, errors.New("interaction authority observation is missing proof challenge")
	}
	var response struct {
		Receipt json.RawMessage `json:"receipt"`
	}
	payload := struct {
		Grant       string                          `json:"grant"`
		Phase       string                          `json:"phase"`
		Generation  int64                           `json:"generation"`
		Observation interactionAuthorityObservation `json:"observation"`
	}{grant, phase, generation, observation}
	if faults.Fire(faults.ConsumedChallenge) {
		// Bench only: the challenge is spent once before the real call, which
		// the authority must then refuse as consumed.
		var spent struct {
			Receipt json.RawMessage `json:"receipt"`
		}
		_ = c.post(ctx, payload, &spent)
	}
	if err := c.post(ctx, payload, &response); err != nil {
		return nil, err
	}
	if len(response.Receipt) == 0 || bytes.Equal(response.Receipt, []byte("null")) {
		return nil, errors.New("interaction authority returned no receipt")
	}
	return response.Receipt, nil
}

func validateInteractionAuthorityClaim(claim interactionAuthorityClaim) error {
	switch claim.Decision {
	case "reserved", "dispatch", "observe", "pending", "confirmed":
	default:
		return errors.New("interaction authority returned an invalid decision")
	}
	if claim.Generation < 1 || strings.TrimSpace(claim.ExpiresAt) == "" || !validInteractionAuthorityRef(claim.SessionRef) ||
		!validInteractionAuthorityRef(claim.ContextRef) || strings.TrimSpace(claim.OpportunityID) == "" || !validInteractionAuthorityRef(claim.OperationID) ||
		!validInteractionAuthorityRef(claim.ExecutionRef) || !validInteractionAuthorityRef(claim.StepRef) {
		return errors.New("interaction authority returned an incomplete claim")
	}
	expiresAt, err := time.Parse(time.RFC3339, claim.ExpiresAt)
	if err != nil {
		return errors.New("interaction authority returned an invalid expiry")
	}
	if !expiresAt.After(time.Now().UTC()) {
		return errors.New("interaction authority claim has expired")
	}
	needsProof := claim.Decision == "dispatch" || claim.Decision == "observe"
	if needsProof && !validInteractionAuthorityRef(claim.ProofChallenge) {
		return errors.New("interaction authority decision is missing proof challenge")
	}
	if !needsProof && strings.TrimSpace(claim.ProofChallenge) != "" {
		return errors.New("interaction authority returned an unexpected proof challenge")
	}
	return nil
}

func validInteractionAuthorityRef(value string) bool {
	value = strings.TrimSpace(value)
	return value != "" && len(value) <= 256 && !strings.ContainsAny(value, "\x00\r\n")
}

func (c *interactionAuthorityClient) post(ctx context.Context, payload any, out any) error {
	if c == nil || c.endpoint == "" || c.key == "" || c.http == nil {
		return errors.New("interaction authority is not configured")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return errors.New("interaction authority request encoding failed")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return errors.New("interaction authority request creation failed")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.http.Do(req)
	if err != nil {
		return errors.New("interaction authority request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("interaction authority rejected request with status %d", resp.StatusCode)
	}
	limited := io.LimitReader(resp.Body, interactionAuthorityMaxBytes)
	if err := json.NewDecoder(limited).Decode(out); err != nil {
		return errors.New("interaction authority response decoding failed")
	}
	return nil
}

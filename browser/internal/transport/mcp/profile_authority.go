package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

const (
	profileAuthorityURLKey      = "BROWSER_PROFILE_AUTHORITY_URL"
	profileAuthorityKeyFile     = "BROWSER_PROFILE_AUTHORITY_KEY_FILE"
	profileAuthorityMaxResponse = 1 << 16
)

// profileAuthority is the control-plane boundary of the held-session tools
// (open, status, close). A signed context says who the caller is; the
// authority says that this one operation may happen now, once, for this
// (person, entity, profile_ref), and journals it (Claim, Begin, Confirm), as
// the interaction authority does for the replay tools (AGENT-2099).
type profileAuthority interface {
	Claim(ctx context.Context, grant string, expected profileClaimBinding) (profileAuthorityDecision, error)
	Begin(ctx context.Context, grant string, generation int64, expected profileClaimBinding) (profileAuthorityDecision, error)
	Confirm(ctx context.Context, grant string, generation int64, observation profileObservation) error
}

type profileClaimBinding struct {
	Person     string `json:"person"`
	Entity     string `json:"entity"`
	ProfileRef string `json:"profile_ref"`
	Operation  string `json:"operation"`
	Tool       string `json:"tool"`
	// CapabilityRef ("id@version") and Arguments are what browser_capability_run
	// is about to execute (AGENT-2190): the authority compares them with the
	// capability and the arguments digest of the grant, at the claim and at the
	// begin. Empty for the other control tools.
	CapabilityRef string            `json:"capability_ref,omitempty"`
	Arguments     map[string]string `json:"arguments,omitempty"`
	// OpenPath is the path the run opens first, signed and compared too.
	OpenPath string `json:"open_path,omitempty"`
	// DeadlineMS is the budget the run applies when the call asked for one.
	DeadlineMS int64 `json:"deadline_ms,omitempty"`
}

type profileAuthorityDecision struct {
	Decision       string `json:"decision"`
	Generation     int64  `json:"generation"`
	ProofChallenge string `json:"proof_challenge,omitempty"`
}

type profileObservation struct {
	ProofChallenge string `json:"proof_challenge"`
	Outcome        string `json:"outcome"`
}

type profileAuthorityClient struct {
	endpoint string
	key      string
	http     *http.Client
}

func newProfileAuthorityFromEnv() profileAuthority {
	endpoint := strings.TrimSpace(os.Getenv(profileAuthorityURLKey))
	keyFile := strings.TrimSpace(os.Getenv(profileAuthorityKeyFile))
	if endpoint == "" || keyFile == "" {
		return nil
	}
	if info, err := os.Stat(keyFile); err != nil || info.Mode().Perm()&0o077 != 0 {
		return nil
	}
	raw, err := os.ReadFile(keyFile)
	if err != nil {
		return nil
	}
	key := strings.TrimSpace(string(raw))
	if len(key) < 32 || strings.ContainsAny(key, "\x00\r\n \t") {
		return nil
	}
	c, err := newProfileAuthorityClient(endpoint, key, nil)
	if err != nil {
		return nil
	}
	return c
}

func newProfileAuthorityClient(endpoint, key string, client *http.Client) (*profileAuthorityClient, error) {
	u, err := validateInteractionAuthorityURL(endpoint)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	return &profileAuthorityClient{endpoint: u.String(), key: key, http: client}, nil
}

func (c *profileAuthorityClient) Claim(ctx context.Context, grant string, expected profileClaimBinding) (profileAuthorityDecision, error) {
	var d profileAuthorityDecision
	err := c.post(ctx, map[string]any{"grant": grant, "phase": "claim", "expected": expected}, &d)
	if err == nil && (d.Decision != "reserved" || d.Generation < 1) {
		err = errors.New("profile authority returned an invalid claim")
	}
	return d, err
}

func (c *profileAuthorityClient) Begin(ctx context.Context, grant string, generation int64, expected profileClaimBinding) (profileAuthorityDecision, error) {
	var d profileAuthorityDecision
	if generation < 1 {
		return d, errors.New("profile authority generation must be positive")
	}
	// The dispatch is decided on what is about to run: the binding is presented
	// again (AGENT-2190).
	err := c.post(ctx, map[string]any{"grant": grant, "phase": "begin", "generation": generation, "expected": expected}, &d)
	if err == nil && (d.Decision != "dispatch" || d.Generation != generation || strings.TrimSpace(d.ProofChallenge) == "") {
		err = errors.New("profile authority did not dispatch")
	}
	return d, err
}

func (c *profileAuthorityClient) Confirm(ctx context.Context, grant string, generation int64, o profileObservation) error {
	if generation < 1 || strings.TrimSpace(o.ProofChallenge) == "" {
		return errors.New("profile authority confirmation is incomplete")
	}
	var out struct {
		Confirmed bool `json:"confirmed"`
	}
	if err := c.post(ctx, map[string]any{"grant": grant, "phase": "confirm", "generation": generation, "observation": o}, &out); err != nil {
		return err
	}
	if !out.Confirmed {
		return errors.New("profile authority did not confirm")
	}
	return nil
}

func (c *profileAuthorityClient) post(ctx context.Context, payload, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.http.Do(req)
	if err != nil {
		// Never echo the transport error: it can name the endpoint.
		return errors.New("profile authority unreachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, profileAuthorityMaxResponse))
		return fmt.Errorf("profile authority refused (status %d)", resp.StatusCode)
	}
	dec := json.NewDecoder(io.LimitReader(resp.Body, profileAuthorityMaxResponse))
	if err := dec.Decode(out); err != nil {
		return errors.New("profile authority returned an invalid response")
	}
	return nil
}

// controlBinding is what a control operation presents to the authority. A
// capability run also presents the capability and the arguments of its plan,
// the ones the effect executes; any other tool presents neither.
func controlBinding(trusted shared.TrustedProfile, plan *capabilityPlan) profileClaimBinding {
	b := profileClaimBinding{
		Person: trusted.Person, Entity: trusted.Entity, ProfileRef: trusted.ProfileRef,
		Operation: trusted.Operation, Tool: trusted.Tool,
	}
	if plan != nil {
		b.CapabilityRef, b.Arguments, b.OpenPath, b.DeadlineMS = plan.capabilityRef(), plan.args, plan.openPath, plan.deadlineMS
	}
	return b
}

// runControlOperation claims, begins, performs and confirms one control
// operation. The effect only runs after the authority dispatched it; the
// authority is told the outcome whether the effect worked or not, so a failed
// operation is closed and cannot be replayed with the same context. binding is
// presented at the claim and again at the begin.
func runControlOperation(ctx context.Context, auth profileAuthority, trusted shared.TrustedProfile, binding profileClaimBinding, effect func() error) error {
	if auth == nil {
		return errors.New("profile_authority_unavailable: held sessions need the control authority")
	}
	claim, err := auth.Claim(ctx, trusted.Grant, binding)
	if err != nil {
		return fmt.Errorf("profile_authority_refused: %w", err)
	}
	begun, err := auth.Begin(ctx, trusted.Grant, claim.Generation, binding)
	if err != nil {
		return fmt.Errorf("profile_authority_refused: %w", err)
	}
	effectErr := func() (err error) {
		// A panic in the effect still ends in a confirmation (failed): a
		// dispatched operation is never left open.
		defer func() {
			if r := recover(); r != nil {
				err = errors.New("internal error in the held-session operation")
			}
		}()
		return effect()
	}()
	outcome := "done"
	if effectErr != nil {
		outcome = "failed"
	}
	// The confirmation is sent on a context the caller cannot cancel away: the
	// effect already happened.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	confirmErr := auth.Confirm(cctx, trusted.Grant, begun.Generation, profileObservation{ProofChallenge: begun.ProofChallenge, Outcome: outcome})
	if effectErr != nil {
		return effectErr
	}
	if confirmErr != nil {
		return fmt.Errorf("profile_authority_unconfirmed: %w", confirmErr)
	}
	return nil
}

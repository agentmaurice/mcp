//go:build benchfaults

package mcp

// Bench-only assembly of the real MCP server (tool wrapper, signed context,
// control authority, held profile) in a test process, for the pilotage driver
// of AGENT-2144. It is compiled only with the benchfaults tag: the distributed
// binary has neither this file nor its test authority.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/business"
)

// benchAuthority is a test control authority: one dispatch per operation, a
// proof challenge that confirms once. It stands in for the calling server authority,
// which does not yet issue contexts for browser_capability_run.
type benchAuthority struct {
	mu        sync.Mutex
	claimed   map[string]bool
	begun     map[int64]bool
	consumed  map[string]bool
	nextGen   int64
	Confirmed int
	Refused   int
}

func newBenchAuthority() *benchAuthority {
	return &benchAuthority{claimed: map[string]bool{}, begun: map[int64]bool{}, consumed: map[string]bool{}}
}

func (a *benchAuthority) Claim(_ context.Context, _ string, b profileClaimBinding) (profileAuthorityDecision, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.claimed[b.Operation] {
		a.Refused++
		return profileAuthorityDecision{}, errors.New("operation already claimed")
	}
	a.claimed[b.Operation] = true
	a.nextGen++
	return profileAuthorityDecision{Decision: "reserved", Generation: a.nextGen}, nil
}

func (a *benchAuthority) Begin(_ context.Context, _ string, g int64, _ profileClaimBinding) (profileAuthorityDecision, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.begun[g] {
		a.Refused++
		return profileAuthorityDecision{}, errors.New("challenge already consumed")
	}
	a.begun[g] = true
	return profileAuthorityDecision{Decision: "dispatch", Generation: g, ProofChallenge: fmt.Sprintf("proof-%d", g)}, nil
}

func (a *benchAuthority) Confirm(_ context.Context, _ string, _ int64, o profileObservation) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.consumed[o.ProofChallenge] {
		a.Refused++
		return errors.New("challenge consumed")
	}
	a.consumed[o.ProofChallenge] = true
	a.Confirmed++
	return nil
}

// BenchRig is the in-process MCP server with the capability tool and a signed
// context issuer. Every call carries its own control context (one operation).
type BenchRig struct {
	handler http.Handler
	key     []byte
	Auth    *benchAuthority
	Origin  string
	Person  string
	Entity  string
	ops     atomic.Int64
}

const benchKeyID = "bench-k1"

// NewBenchRig serves the published profiles on the manager's held profiles.
func NewBenchRig(m *business.BrowserManager, profiles []browser.EntityProfile, origin, person, entity string) (*BenchRig, error) {
	reg, err := NewCapabilityRegistry(profiles)
	if err != nil {
		return nil, err
	}
	key := []byte("bench-context-key-0123456789-abcdef-xyz")
	auth := newBenchAuthority()
	modern := newModernMCPServer("browser-mcp", "1.0.0")
	s := &Server{browserManager: m, mcpServer: server.NewMCPServer("browser-mcp", "1.0.0", server.WithToolCapabilities(true)),
		modernServer: modern, logger: zap.NewNop(), contextKeys: keyringOf(map[string][]byte{benchKeyID: key}),
		authority: auth, capabilities: reg}
	s.registerTools()
	return &BenchRig{handler: profileContextMiddleware(s.contextKeys, modern.Handler()), key: key, Auth: auth, Origin: origin, Person: person, Entity: entity}, nil
}

// Context signs a control context for tool with a fresh operation, valid ttl.
// For browser_capability_run it is bound to capability and to the arguments,
// as the calling server binds it (AGENT-2190).
func (r *BenchRig) Context(tool string, ttl time.Duration, capability string, args map[string]string, openPath string, deadlineMS int) string {
	tok, _ := r.ContextAs(r.Person, tool, ttl, capability, args, openPath, deadlineMS)
	return tok
}

// ContextAs signs the context for another person of the same entity (two
// people, two held sessions) and returns the operation it carries: the effect
// key the caller keeps when the answer is lost.
func (r *BenchRig) ContextAs(person, tool string, ttl time.Duration, capability string, args map[string]string, openPath string, deadlineMS int) (string, string) {
	c := ProfileContextClaims{Person: person, Entity: r.Entity, Origin: r.Origin,
		Scope: profileScopeControl, Tool: tool, Operation: fmt.Sprintf("bench-op-%d-%d", time.Now().UnixNano()%100000, r.ops.Add(1)),
		KeyID: benchKeyID, Expiry: time.Now().Add(ttl)}
	if tool == capabilityRunToolName {
		if args == nil {
			args = map[string]string{}
		}
		c.Capability, c.ArgsDigest, c.OpenPath, c.DeadlineMS = capability, capabilityArgumentsDigest(args), openPath, int64(deadlineMS)
	}
	tok, err := SignProfileContext(r.key, c)
	if err != nil {
		panic(err)
	}
	return tok, c.Operation
}

// CallResult is what a tools/call answered.
type CallResult struct {
	Status  int
	IsError bool
	Text    string
}

// Call posts a tools/call with the given signed context header.
func (r *BenchRig) Call(header, tool string, args map[string]any) CallResult {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args, "_meta": benchMeta()}})
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", benchProtocolVersion)
	req.Header.Set("Mcp-Method", "tools/call")
	req.Header.Set("Mcp-Name", tool)
	if header != "" {
		req.Header.Set(profileContextHeader, header)
	}
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, req)
	out := CallResult{Status: rec.Code, Text: rec.Body.String()}
	var env struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if json.Unmarshal(rec.Body.Bytes(), &env) == nil && len(env.Result.Content) > 0 {
		out.IsError, out.Text = env.Result.IsError, strings.Join(func() []string {
			var s []string
			for _, c := range env.Result.Content {
				s = append(s, c.Text)
			}
			return s
		}(), "\n")
	}
	return out
}

// RunCapability calls browser_capability_run under a fresh control context.
// The signed context is derived from what the call sends, by a JSON round trip
// of the arguments as the wire carries them: a typed map (map[string]string)
// binds the same strings as a map[string]any, and the deadline binds whatever
// numeric type the caller used.
//
// A call the calling server cannot sign (see capabilityContext) is not sent: it
// answers an error result of its own, so no signed context is shared with
// another call.
func (r *BenchRig) RunCapability(args map[string]any) CallResult {
	header, err := r.capabilityContext(args)
	if err != nil {
		return CallResult{IsError: true, Text: err.Error()}
	}
	return r.Call(header, capabilityRunToolName, args)
}

// capabilityContext signs the control context RunCapability sends. It reads
// the call as the wire carries it (a JSON round trip, field names matched
// exactly, numbers kept exact): a typed map (map[string]string) binds the same
// strings as a map[string]any and a deadline of any integer type binds its
// exact value. The calling server signs only string arguments and an integer
// deadline, so the rig refuses anything else instead of encoding it: no
// other call can share a signed context with it. To send such a call (the tool
// refuses it) use Call with a header of your own.
func (r *BenchRig) capabilityContext(args map[string]any) (string, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return "", err
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(raw, &wire); err != nil {
		return "", err
	}
	var capability, openPath string
	_ = json.Unmarshal(wire["capability"], &capability)
	_ = json.Unmarshal(wire["open_path"], &openPath)
	bound := map[string]string{}
	var arguments map[string]json.RawMessage
	_ = json.Unmarshal(wire["arguments"], &arguments)
	for k, v := range arguments {
		var s string
		if string(v) == "null" || json.Unmarshal(v, &s) != nil {
			return "", fmt.Errorf("bench: argument %q is not a string, the calling server cannot sign it", k)
		}
		bound[k] = s
	}
	var deadline int64
	if d := string(wire["deadline_ms"]); d != "" && d != "null" {
		if deadline, err = strconv.ParseInt(d, 10, 64); err != nil {
			return "", fmt.Errorf("bench: deadline_ms %s is not an integer, the calling server cannot sign it", d)
		}
	}
	return r.Context(capabilityRunToolName, time.Minute, capability, bound, openPath, int(deadline)), nil
}

const benchProtocolVersion = "2026-07-28"

func benchMeta() map[string]any {
	return map[string]any{
		"io.modelcontextprotocol/protocolVersion":    benchProtocolVersion,
		"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "pilotage-bench", "version": "1"},
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}
}

// contextKeysForTest exposes the rig's key lookup to the rig's own tests.
func (r *BenchRig) contextKeysForTest() func(string) []byte {
	return keyringOf(map[string][]byte{benchKeyID: r.key})
}

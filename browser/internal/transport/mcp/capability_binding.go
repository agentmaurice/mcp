package mcp

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// Binding and filtering of the arguments of browser_capability_run (AGENT-2190).
//
// The arguments reach this tool only as the arguments of a tools/call, whatever
// the transport (HTTP, stdio, SSE, the sidecar's MQTT relay): the calling server
// stamps the control context and forwards them, the model chose them. They are
// checked here, in the tool, before the authority is asked anything and before
// the page is touched, so no transport has a path around the check.

const (
	maxCapabilityArguments     = 32
	maxCapabilityArgumentBytes = 4096
	// maxCapabilityArgumentsJSON bounds the whole object: it is presented to the
	// authority next to the grant, whose request is bounded by the calling server.
	maxCapabilityArgumentsJSON = 8 * 1024
)

var (
	// capabilityRefRe is the capability a call names (id, optionally @version),
	// the same grammar the calling server signs.
	capabilityRefRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}(@[A-Za-z0-9][A-Za-z0-9._+-]{0,31})?$`)
	argsDigestRe    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// capabilityArgumentKeyRe is the key grammar of the calling server digest
	// (entities.DigestProfileArguments) and of the Relay command channel.
	capabilityArgumentKeyRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

	// Replayed on the common vector pilote-maurice/contracts/capability-arguments/v1
	// (AGENT-2199), pinned in testdata. The same refusal as the Relay command channel (packages/core
	// validateCommand) and the Chrome AM extension (AGENT-2187): a key is
	// refused by word, once the words where "script" is only a substring are
	// removed; a value carries no JavaScript, no markup and no address.
	safeScriptWords     = regexp.MustCompile(`(?i)(?:description|descriptif|descriptor|prescription|subscription|transcript|manuscript|inscription)`)
	unsafeArgumentKey   = regexp.MustCompile(`(?i)url|selector|html|script|javascript`)
	unsafeArgumentValue = regexp.MustCompile(`(?i)javascript\s*:|</?[a-z]|\b(?:https?|data|file)://|[<>]`)
	// A data: URI carries a document whatever follows it; MCP Browser refuses
	// it on top of the shared rule (data:<type>/<subtype> or data:, base64).
	dataURIValue = regexp.MustCompile(`(?i)\bdata:\s*(?:[a-z0-9][a-z0-9!#$&^_.+-]*/|[;,])`)
)

var plainKeyRe = regexp.MustCompile(`^\w+$`)

var errCapabilityArguments = errors.New("capability_arguments_refused")

// checkCapabilityArguments parses and filters the arguments of a call. An
// absent object is the empty one.
func checkCapabilityArguments(raw any, present bool) (map[string]string, error) {
	out := map[string]string{}
	if !present {
		return out, nil
	}
	m, isMap := raw.(map[string]interface{})
	if !isMap || len(m) > maxCapabilityArguments {
		return nil, fmt.Errorf("%w: arguments must be an object of at most %d strings", errCapabilityArguments, maxCapabilityArguments)
	}
	for k, v := range m {
		s, isStr := v.(string)
		if !capabilityArgumentKeyRe.MatchString(k) || !isStr || len(s) > maxCapabilityArgumentBytes ||
			!utf8.ValidString(s) || strings.ContainsRune(s, utf8.RuneError) {
			return nil, fmt.Errorf("%w: arguments.%s must be a string (4096 bytes at most) under a lower-case key", errCapabilityArguments, safeKey(k))
		}
		if unsafeArgumentKey.MatchString(safeScriptWords.ReplaceAllString(k, "")) {
			return nil, fmt.Errorf("%w: arguments.%s is not accepted", errCapabilityArguments, safeKey(k))
		}
		if unsafeArgumentValue.MatchString(s) || dataURIValue.MatchString(s) {
			return nil, fmt.Errorf("%w: arguments.%s carries an unsafe value", errCapabilityArguments, safeKey(k))
		}
		out[k] = s
	}
	if raw, err := json.Marshal(out); err != nil || len(raw) > maxCapabilityArgumentsJSON {
		return nil, fmt.Errorf("%w: arguments exceed %d bytes", errCapabilityArguments, maxCapabilityArgumentsJSON)
	}
	return out, nil
}

// safeKey keeps an error message free of what the model wrote beyond a short,
// plain key.
func safeKey(k string) string {
	if len(k) > 64 || !plainKeyRe.MatchString(k) {
		return "<key>"
	}
	return k
}

// capabilityArgumentsDigest is the calling server's entities.DigestProfileArguments
// for an object of strings: a length-prefixed encoding over sorted keys. A test
// pins the same vector on both sides.
func capabilityArgumentsDigest(args map[string]string) string {
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("agentmaurice.profile_arguments/v1;")
	for _, k := range keys {
		fmt.Fprintf(&b, "%d:%s;s%d:%s;", len(k), k, len(args[k]), args[k])
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// boundArguments reports whether the arguments are the ones the context was
// signed for.
func boundArguments(digest string, args map[string]string) bool {
	return subtle.ConstantTimeCompare([]byte(digest), []byte(capabilityArgumentsDigest(args))) == 1
}

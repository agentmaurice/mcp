package browserauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
)

const hostedCredentialPayloadLimit = 16 << 10

var (
	errHostedCredentialConsumed  = errors.New("browserauth: hosted credential already consumed")
	errHostedCredentialMalformed = errors.New("browserauth: hosted credential malformed")
)

// NewHostedCredentialResolver adapts one trusted native delivery closure to
// the resolver signature accepted by Session.Login. The closure is expected
// to be bound by the native controller to an approved HostedConsumer.Use call;
// no route, MCP tool, or model-provided identifier is accepted here.
//
// The delivery is invoked at most once, including when it returns an error or
// malformed JSON. Returned bytes are cleared before this function returns;
// the Credentials buffers are owned by the caller and are cleared by Manager
// after the browser form operation.
func NewHostedCredentialResolver(delivery func(context.Context) ([]byte, error)) func(context.Context) (Credential, error) {
	resolver := &hostedCredentialResolver{delivery: delivery}
	return resolver.resolve
}

type hostedCredentialResolver struct {
	delivery func(context.Context) ([]byte, error)

	mu   sync.Mutex
	used bool
}

func (r *hostedCredentialResolver) resolve(ctx context.Context) (Credential, error) {
	if r == nil {
		return Credential{}, ErrCredentialUnavailable
	}
	r.mu.Lock()
	if r.used {
		r.mu.Unlock()
		return Credential{}, errHostedCredentialConsumed
	}
	r.used = true
	delivery := r.delivery
	r.mu.Unlock()
	if delivery == nil {
		return Credential{}, ErrCredentialUnavailable
	}

	raw, err := delivery(ctx)
	if raw != nil {
		defer clearBytes(raw)
	}
	if err != nil {
		return Credential{}, ErrCredentialUnavailable
	}
	credentials, err := decodeHostedCredentials(raw)
	if err != nil {
		credentials.clear()
		return Credential{}, ErrCredentialUnavailable
	}
	return credentials, nil
}

func decodeHostedCredentials(raw []byte) (Credentials, error) {
	if len(raw) == 0 || len(raw) > hostedCredentialPayloadLimit {
		return Credentials{}, errHostedCredentialMalformed
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	var credentials Credentials
	seenEmail, seenPassword := false, false
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return Credentials{}, errHostedCredentialMalformed
	}
	for decoder.More() {
		keyToken, err := decoder.Token()
		key, ok := keyToken.(string)
		if err != nil || !ok {
			credentials.clear()
			return Credentials{}, errHostedCredentialMalformed
		}
		switch key {
		case "email":
			if seenEmail {
				credentials.clear()
				return Credentials{}, errHostedCredentialMalformed
			}
			seenEmail = true
			if err := decoder.Decode((*stringBytes)(&credentials.Email)); err != nil || len(credentials.Email) == 0 {
				credentials.clear()
				return Credentials{}, errHostedCredentialMalformed
			}
		case "password":
			if seenPassword {
				credentials.clear()
				return Credentials{}, errHostedCredentialMalformed
			}
			seenPassword = true
			if err := decoder.Decode((*stringBytes)(&credentials.Password)); err != nil || len(credentials.Password) == 0 {
				credentials.clear()
				return Credentials{}, errHostedCredentialMalformed
			}
		default:
			credentials.clear()
			return Credentials{}, errHostedCredentialMalformed
		}
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') || !seenEmail || !seenPassword {
		credentials.clear()
		return Credentials{}, errHostedCredentialMalformed
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		credentials.clear()
		return Credentials{}, errHostedCredentialMalformed
	}
	return credentials, nil
}

// stringBytes prevents a successful JSON string from escaping as a second
// caller-visible string. encoding/json still validates the JSON string, while
// the resolver keeps only the byte buffers consumed by browserauth.
type stringBytes []byte

func (s *stringBytes) UnmarshalJSON(raw []byte) error {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	*s = stringBytes([]byte(value))
	return nil
}

func clearBytes(raw []byte) {
	for i := range raw {
		raw[i] = 0
	}
}

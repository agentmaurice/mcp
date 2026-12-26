package profile

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

// ErrNotFound means nothing is stored under the reference.
var ErrNotFound = errors.New("profile: not found")

// ErrUnavailable means the sealed store is not configured: there is never a
// clear-text fallback.
var ErrUnavailable = errors.New("profile: sealed store unavailable")

// CheckSpec says how to tell that the session is connected. Non secret.
type CheckSpec struct {
	URL              string `json:"url"`
	LoggedInSelector string `json:"logged_in_selector"`
}

// LoginSpec describes a password form. Selectors only, never values.
type LoginSpec struct {
	URL              string `json:"url"`
	UsernameSelector string `json:"username_selector"`
	// NextSelector is the button of a two-step form: clicked after the
	// username, before the password field appears (optional).
	NextSelector     string `json:"next_selector,omitempty"`
	PasswordSelector string `json:"password_selector"`
	SubmitSelector   string `json:"submit_selector"`
}

// Spec is the non secret recipe kept with the state so that an evicted or
// restarted profile can be restored without the caller (HOME-SI-09).
type Spec struct {
	Check         CheckSpec  `json:"check"`
	Login         *LoginSpec `json:"login,omitempty"`
	CredentialRef string     `json:"credential_ref,omitempty"`
	// AllowedOrigins are the identity-provider origins, besides the origin of
	// the check URL, that a navigation of this profile may reach. The origin of
	// the entity itself is the one of Check.URL, sealed with the recipe.
	AllowedOrigins []string `json:"allowed_origins,omitempty"`
}

// State is the sealed session state of one profile.
type State struct {
	Version int `json:"version"`
	// Reconnect is set when the session was lost: no cookie is kept, only the
	// fact (and the reason) that a new proof is needed (HOME-SI-07).
	Reconnect string `json:"reconnect,omitempty"`
	// Attempts are the times of the automatic logins inside the rate window,
	// sealed with the profile so a restart never resets the rest window.
	Attempts  []time.Time            `json:"attempts,omitempty"`
	Cookies   []shared.SessionCookie `json:"cookies"`
	Spec      Spec                   `json:"spec"`
	SavedAt   time.Time              `json:"saved_at"`
	ExpiresAt time.Time              `json:"expires_at"`
}

// Credentials are a username and a password resolved from the vault.
type Credentials struct {
	Username string
	Password string
	// Origin (scheme://host[:port]) is the only site the credential may be
	// typed on. A login or check URL elsewhere is refused.
	Origin string
	// Owner is the profile reference (person and entity) the credential was
	// sealed for. Another profile never gets it, even if its configuration
	// names the reference.
	Owner string
}

// String never prints the secret.
func (Credentials) String() string { return "credentials{REDACTED}" }

// GoString never prints the secret.
func (Credentials) GoString() string { return "credentials{REDACTED}" }

// Store seals and restores profile state and resolves credentials. A vault
// backed provider implements the same interface; SealedStore is the
// encrypted-at-rest implementation used when no vault is wired.
type Store interface {
	LoadState(ref string) (*State, error)
	SaveState(ref string, st *State) error
	DeleteState(ref string) error
	ListStates() ([]string, error)
	ResolveCredentials(credentialRef string) (Credentials, error)
}

var credRefPattern = regexp.MustCompile(`^[A-Za-z0-9._:/@-]{1,200}$`)

// SealedStore keeps AES-256-GCM sealed files, mode 0600, in a 0700 directory.
// The key never leaves memory and is never logged.
type SealedStore struct {
	dir  string
	aead cipher.AEAD
	mu   sync.Mutex
}

// NewSealedStore opens a store. key must be 32 bytes.
func NewSealedStore(dir string, key []byte) (*SealedStore, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, ErrUnavailable
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("profile: sealing key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	for _, sub := range []string{"", "state", "cred"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			return nil, err
		}
	}
	return &SealedStore{dir: dir, aead: aead}, nil
}

// NewSealedStoreFromKeyFile reads a base64 or hex or raw 32-byte key file.
func NewSealedStoreFromKeyFile(dir, keyFile string) (*SealedStore, error) {
	if strings.TrimSpace(keyFile) == "" {
		return nil, ErrUnavailable
	}
	raw, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, ErrUnavailable
	}
	return NewSealedStore(dir, decodeKey(raw))
}

func decodeKey(raw []byte) []byte {
	trimmed := strings.TrimSpace(string(raw))
	if b, err := hex.DecodeString(trimmed); err == nil && len(b) == 32 {
		return b
	}
	if b, err := base64.StdEncoding.DecodeString(trimmed); err == nil && len(b) == 32 {
		return b
	}
	return raw
}

func (s *SealedStore) seal(aad string, plain []byte) ([]byte, error) {
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return append(nonce, s.aead.Seal(nil, nonce, plain, []byte(aad))...), nil
}

func (s *SealedStore) open(aad string, sealed []byte) ([]byte, error) {
	n := s.aead.NonceSize()
	if len(sealed) < n {
		return nil, fmt.Errorf("profile: sealed record too short")
	}
	return s.aead.Open(nil, sealed[:n], sealed[n:], []byte(aad))
}

func (s *SealedStore) statePath(ref string) string {
	return filepath.Join(s.dir, "state", fileID(ref)+".sealed")
}

func (s *SealedStore) credPath(credRef string) string {
	return filepath.Join(s.dir, "cred", hex.EncodeToString([]byte(credRef))+".sealed")
}

func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// SaveState seals a state under the profile reference. The reference is bound
// as additional authenticated data: a file moved to another profile fails to
// open.
func (s *SealedStore) SaveState(ref string, st *State) error {
	plain, err := json.Marshal(st)
	if err != nil {
		return err
	}
	sealed, err := s.seal("state:"+ref, plain)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return writeAtomic(s.statePath(ref), sealed)
}

// LoadState restores a state; an unreadable or tampered record is an error
// that never echoes content.
func (s *SealedStore) LoadState(ref string) (*State, error) {
	s.mu.Lock()
	sealed, err := os.ReadFile(s.statePath(ref))
	s.mu.Unlock()
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("profile: read state failed")
	}
	plain, err := s.open("state:"+ref, sealed)
	if err != nil {
		return nil, fmt.Errorf("profile: state unreadable")
	}
	var st State
	if err := json.Unmarshal(plain, &st); err != nil {
		return nil, fmt.Errorf("profile: state unreadable")
	}
	return &st, nil
}

// DeleteState purges the state; it is idempotent.
func (s *SealedStore) DeleteState(ref string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := os.Remove(s.statePath(ref))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// PutCredentials seals credentials under an opaque reference. It is the
// provisioning side of the sealed-input rail; the browser tools never call it.
func (s *SealedStore) PutCredentials(credentialRef string, c Credentials) error {
	if !credRefPattern.MatchString(credentialRef) {
		return shared.ErrValidation("invalid credential_ref")
	}
	if originOf(c.Origin) == "" || originOf(c.Origin) != c.Origin {
		return shared.ErrValidation("credential origin must be scheme://host[:port]")
	}
	if !strings.HasPrefix(c.Owner, shared.ProfileKeyPrefix) || len(c.Owner) <= len(shared.ProfileKeyPrefix) {
		return shared.ErrValidation("credential owner must be a profile reference")
	}
	plain, err := json.Marshal(map[string]string{"u": c.Username, "p": c.Password, "o": c.Origin, "w": c.Owner})
	if err != nil {
		return err
	}
	sealed, err := s.seal("cred:"+credentialRef, plain)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return writeAtomic(s.credPath(credentialRef), sealed)
}

// ResolveCredentials reads credentials; only the profile service calls it.
func (s *SealedStore) ResolveCredentials(credentialRef string) (Credentials, error) {
	if !credRefPattern.MatchString(credentialRef) {
		return Credentials{}, ErrNotFound
	}
	s.mu.Lock()
	sealed, err := os.ReadFile(s.credPath(credentialRef))
	s.mu.Unlock()
	if errors.Is(err, os.ErrNotExist) {
		return Credentials{}, ErrNotFound
	}
	if err != nil {
		return Credentials{}, fmt.Errorf("profile: read credentials failed")
	}
	plain, err := s.open("cred:"+credentialRef, sealed)
	if err != nil {
		return Credentials{}, fmt.Errorf("profile: credentials unreadable")
	}
	var m map[string]string
	if err := json.Unmarshal(plain, &m); err != nil {
		return Credentials{}, fmt.Errorf("profile: credentials unreadable")
	}
	return Credentials{Username: m["u"], Password: m["p"], Origin: m["o"], Owner: m["w"]}, nil
}

// originOf returns scheme://host[:port] of a URL, or "" when it has none.
// OriginOf is the scheme://host[:port] origin of an absolute URL, lower-cased,
// or "" when raw is not one.
func OriginOf(raw string) string { return originOf(raw) }

func originOf(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

// ListStates returns the profile references that have a sealed state.
func (s *SealedStore) ListStates() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(filepath.Join(s.dir, "state"))
	if err != nil {
		return nil, err
	}
	var refs []string
	for _, e := range entries {
		if name := e.Name(); strings.HasSuffix(name, ".sealed") {
			refs = append(refs, shared.ProfileKeyPrefix+strings.TrimSuffix(name, ".sealed"))
		}
	}
	return refs, nil
}

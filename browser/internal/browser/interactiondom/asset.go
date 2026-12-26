// Package interactiondom embeds the browser-safe PC1 DOM asset produced by CI.
// It has no authority of its own and is not a CDP action implementation.
package interactiondom

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
)

//go:embed interaction-dom.js interaction-dom.manifest.json source.lock.json
var embedded embed.FS

// Manifest describes the asset that a consumer is about to load.
type Manifest struct {
	Name           string `json:"name"`
	Version        string `json:"version"`
	ContractCommit string `json:"contract_commit"`
	Asset          string `json:"asset"`
	SHA256         string `json:"sha256"`
}

// SourceLock records the immutable CI provenance that produced the asset.
type SourceLock struct {
	Project        string `json:"project"`
	JobID          int64  `json:"job_id"`
	SourceCommit   string `json:"source_commit"`
	Name           string `json:"name"`
	Version        string `json:"version"`
	ContractCommit string `json:"contract_commit"`
	Asset          string `json:"asset"`
	SHA256         string `json:"sha256"`
}

const (
	expectedProject        = "mcpchatui/agent-maurice-relay"
	expectedContractCommit = "35f82d59d39a790fddc3f4f217bb947632d3cfcb"
	semverPattern          = `^(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)(?:-(?:0|[1-9A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9A-Za-z-][0-9A-Za-z-]*))*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`
)

var (
	hex40Pattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	hex64Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	semver       = regexp.MustCompile(semverPattern)
)

// Load returns the exact CI asset after validating its manifest and lock.
func Load() ([]byte, Manifest, error) {
	asset, err := embedded.ReadFile("interaction-dom.js")
	if err != nil {
		return nil, Manifest{}, fmt.Errorf("read embedded interaction DOM asset: %w", err)
	}
	manifestBytes, err := embedded.ReadFile("interaction-dom.manifest.json")
	if err != nil {
		return nil, Manifest{}, fmt.Errorf("read embedded interaction DOM manifest: %w", err)
	}
	lockBytes, err := embedded.ReadFile("source.lock.json")
	if err != nil {
		return nil, Manifest{}, fmt.Errorf("read interaction DOM source lock: %w", err)
	}
	var manifest Manifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return nil, Manifest{}, fmt.Errorf("decode embedded interaction DOM manifest: %w", err)
	}
	var source SourceLock
	if err := json.Unmarshal(lockBytes, &source); err != nil {
		return nil, Manifest{}, fmt.Errorf("decode interaction DOM source lock: %w", err)
	}
	if err := validate(asset, manifest, source); err != nil {
		return nil, Manifest{}, err
	}
	return asset, manifest, nil
}

// Check validates the embedded asset without exposing its bytes to a caller.
// The browser process uses it as a fail-fast packaging check at startup.
func Check() error {
	_, _, err := Load()
	return err
}

func validate(asset []byte, manifest Manifest, source SourceLock) error {
	if source.Project != expectedProject || source.JobID <= 0 || !hex40Pattern.MatchString(source.SourceCommit) {
		return fmt.Errorf("invalid interaction DOM source provenance")
	}
	if !semver.MatchString(source.Version) || source.ContractCommit != expectedContractCommit ||
		source.Asset != "interaction-dom.js" || !hex64Pattern.MatchString(source.SHA256) {
		return fmt.Errorf("invalid interaction DOM source metadata")
	}
	if manifest.Name != source.Name || manifest.Version != source.Version ||
		manifest.ContractCommit != source.ContractCommit || manifest.Asset != source.Asset ||
		manifest.SHA256 != source.SHA256 {
		return fmt.Errorf("interaction DOM manifest differs from source lock")
	}
	if manifest.Name != "@agent-maurice/interaction-dom" || manifest.Asset != "interaction-dom.js" ||
		!semver.MatchString(manifest.Version) || manifest.ContractCommit != expectedContractCommit {
		return fmt.Errorf("unexpected interaction DOM asset identity")
	}
	digest := sha256.Sum256(asset)
	if got := hex.EncodeToString(digest[:]); got != manifest.SHA256 {
		return fmt.Errorf("interaction DOM asset SHA-256 mismatch: got %s, want %s", got, manifest.SHA256)
	}
	return nil
}

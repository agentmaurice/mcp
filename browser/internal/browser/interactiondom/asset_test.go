package interactiondom

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestLoadValidatesEmbeddedCIAsset(t *testing.T) {
	asset, manifest, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(asset) == 0 || !semver.MatchString(manifest.Version) {
		t.Fatalf("unexpected embedded asset: %d bytes, version %s", len(asset), manifest.Version)
	}
}

func sourceLockForTest(t *testing.T) SourceLock {
	t.Helper()
	raw, err := embedded.ReadFile("source.lock.json")
	if err != nil {
		t.Fatal(err)
	}
	var lock SourceLock
	if err := json.Unmarshal(raw, &lock); err != nil {
		t.Fatal(err)
	}
	return lock
}

func TestValidateRejectsInvalidSourceMetadata(t *testing.T) {
	asset, manifest, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	base := sourceLockForTest(t)
	cases := []struct {
		name string
		edit func(*SourceLock)
	}{
		{name: "missing project", edit: func(lock *SourceLock) { lock.Project = "" }},
		{name: "zero job", edit: func(lock *SourceLock) { lock.JobID = 0 }},
		{name: "invalid source commit", edit: func(lock *SourceLock) { lock.SourceCommit = "not-a-sha" }},
		{name: "invalid version", edit: func(lock *SourceLock) { lock.Version = "0.1" }},
		{name: "version leading zero", edit: func(lock *SourceLock) { lock.Version = "01.2.3" }},
		{name: "wrong contract commit", edit: func(lock *SourceLock) { lock.ContractCommit = "0000000000000000000000000000000000000000" }},
		{name: "invalid asset hash", edit: func(lock *SourceLock) { lock.SHA256 = "not-a-hash" }},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			candidate := base
			testCase.edit(&candidate)
			if err := validate(asset, manifest, candidate); err == nil {
				t.Fatal("invalid provenance was accepted")
			}
		})
	}
}

func TestValidateRejectsCorruptAsset(t *testing.T) {
	asset, manifest, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	corrupt := append([]byte(nil), asset...)
	corrupt[len(corrupt)-1] ^= 1
	if bytes.Equal(corrupt, asset) {
		t.Fatal("test corruption did not change bytes")
	}
	source := sourceLockForTest(t)
	if err := validate(corrupt, manifest, source); err == nil {
		t.Fatal("corrupt asset was accepted")
	}
}

func TestValidateRejectsManifestDrift(t *testing.T) {
	asset, manifest, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	drifted := manifest
	drifted.ContractCommit = "0000000000000000000000000000000000000000"
	source := sourceLockForTest(t)
	if err := validate(asset, drifted, source); err == nil || !strings.Contains(err.Error(), "manifest differs from source lock") {
		t.Fatalf("expected manifest/lock mismatch, got %v", err)
	}
}

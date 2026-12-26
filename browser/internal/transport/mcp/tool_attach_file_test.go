package mcp

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser"
)

func attachArgs() map[string]interface{} {
	sum := sha256.Sum256([]byte("hello"))
	return map[string]interface{}{
		"ref": "@e3",
		"file": map[string]interface{}{
			"file_ref":    "file_1",
			"file_name":   "a.txt",
			"media_type":  "text/plain",
			"byte_length": float64(5),
			"sha256":      hex.EncodeToString(sum[:]),
			"delivery":    "gateway_inline",
		},
		"source":  map[string]interface{}{"kind": "inline_base64", "data": "aGVsbG8="},
		"timeout": float64(1000),
	}
}

func TestAttachFileDefinition(t *testing.T) {
	def := NewAttachFileTool(nil, zap.NewNop()).Definition()
	if def.Name != "browser_attach_file" {
		t.Fatalf("name = %s", def.Name)
	}
	for _, forbidden := range attachFileForbiddenPathArgs {
		if _, ok := def.InputSchema.Properties[forbidden]; ok {
			t.Fatalf("schema exposes %s", forbidden)
		}
	}
}

func TestAttachFileRequestFromArgs(t *testing.T) {
	req, ref, err := attachFileRequestFromArgs(attachArgs())
	if err != nil {
		t.Fatal(err)
	}
	if ref != "@e3" || req.File.ByteLength != 5 || req.File.FileName != "a.txt" || req.Source.Kind != "inline_base64" || req.Timeout != 1000 {
		t.Fatalf("unexpected %+v %s", req, ref)
	}
	if err := browser.ValidateAttachFile(withPlaceholderSelector(req)); err != nil {
		t.Fatal(err)
	}
}

func TestAttachFileRefusesLocalPaths(t *testing.T) {
	for _, key := range attachFileForbiddenPathArgs {
		args := attachArgs()
		args[key] = "/etc/passwd"
		_, _, err := attachFileRequestFromArgs(args)
		if err == nil || !strings.HasPrefix(err.Error(), browser.AttachErrPathRefused) {
			t.Fatalf("%s: got %v", key, err)
		}
	}
	args := attachArgs()
	args["file"].(map[string]interface{})["path"] = "/tmp/x"
	if _, _, err := attachFileRequestFromArgs(args); err == nil || !strings.HasPrefix(err.Error(), browser.AttachErrPathRefused) {
		t.Fatalf("nested path: got %v", err)
	}
}

func TestAttachFileRejectsMalformedArgs(t *testing.T) {
	args := attachArgs()
	delete(args, "ref")
	if _, _, err := attachFileRequestFromArgs(args); err == nil {
		t.Fatal("missing ref accepted")
	}
	args = attachArgs()
	args["file"].(map[string]interface{})["byte_length"] = 1.5
	if _, _, err := attachFileRequestFromArgs(args); err == nil {
		t.Fatal("fractional byte_length accepted")
	}
	args = attachArgs()
	args["file"].(map[string]interface{})["extra"] = "x"
	if _, _, err := attachFileRequestFromArgs(args); err == nil {
		t.Fatal("unknown property accepted")
	}
	args = attachArgs()
	args["source"] = "inline"
	if _, _, err := attachFileRequestFromArgs(args); err == nil {
		t.Fatal("non-object source accepted")
	}
}

func TestAttachFileRefusesSourceKeysOutOfKind(t *testing.T) {
	cases := map[string]map[string]interface{}{
		"inline with url false":  {"kind": "inline_base64", "data": "aGVsbG8=", "url": false},
		"inline with url string": {"kind": "inline_base64", "data": "aGVsbG8=", "url": "https://x.test/a"},
		"storage with data":      {"kind": "storage_url", "url": "https://x.test/a", "data": "aGVsbG8="},
		"storage with data null": {"kind": "storage_url", "url": "https://x.test/a", "data": nil},
		"unknown key":            {"kind": "inline_base64", "data": "aGVsbG8=", "extra": 1},
		"unknown kind":           {"kind": "buffer_ref", "data": "x"},
		"data not string":        {"kind": "inline_base64", "data": 12},
	}
	for name, source := range cases {
		t.Run(name, func(t *testing.T) {
			args := attachArgs()
			args["source"] = source
			_, _, err := attachFileRequestFromArgs(args)
			if err == nil || !strings.HasPrefix(err.Error(), browser.AttachErrSourceInvalid) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestAttachFileValidatesArgumentTypes(t *testing.T) {
	cases := map[string]func(map[string]interface{}){
		"timeout false":    func(a map[string]interface{}) { a["timeout"] = false },
		"timeout string":   func(a map[string]interface{}) { a["timeout"] = "5" },
		"timeout negative": func(a map[string]interface{}) { a["timeout"] = float64(-1) },
		"timeout fraction": func(a map[string]interface{}) { a["timeout"] = 1.5 },
		"timeout huge":     func(a map[string]interface{}) { a["timeout"] = float64(10000000) },
		"timeout null":     func(a map[string]interface{}) { a["timeout"] = nil },
		"ref number":       func(a map[string]interface{}) { a["ref"] = 3 },
		"session_key bool": func(a map[string]interface{}) { a["session_key"] = true },
		"unknown arg":      func(a map[string]interface{}) { a["selector"] = "#x" },
		"file_name number": func(a map[string]interface{}) { a["file"].(map[string]interface{})["file_name"] = 7 },
		"delivery bool":    func(a map[string]interface{}) { a["file"].(map[string]interface{})["delivery"] = false },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			args := attachArgs()
			mutate(args)
			if _, _, err := attachFileRequestFromArgs(args); err == nil {
				t.Fatal("expected refusal")
			}
		})
	}
	args := attachArgs()
	args["timeout"] = false
	_, _, err := attachFileRequestFromArgs(args)
	if err == nil || !strings.HasPrefix(err.Error(), "invalid_argument") {
		t.Fatalf("got %v", err)
	}
	args = attachArgs()
	args["session_key"] = "s1"
	if _, _, err := attachFileRequestFromArgs(args); err != nil {
		t.Fatalf("valid session_key refused: %v", err)
	}
}

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"math"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/business"
)

// attachFileForbiddenPathArgs are refused: the server never reads a local path
// chosen by the caller.
var attachFileForbiddenPathArgs = []string{"path", "paths", "file_path", "filepath", "local_path", "files", "file_paths"}

// AttachFileTool handles browser_attach_file.
type AttachFileTool struct {
	browserManager *business.BrowserManager
	logger         *zap.Logger
}

// NewAttachFileTool creates the attach file tool.
func NewAttachFileTool(browserManager *business.BrowserManager, logger *zap.Logger) *AttachFileTool {
	return &AttachFileTool{browserManager: browserManager, logger: logger.Named("tool-attach-file")}
}

// Definition returns the tool definition.
func (t *AttachFileTool) Definition() mcp.Tool {
	return mcp.Tool{
		Name:        "browser_attach_file",
		Description: "Attach a file to an <input type=file> designated by a snapshot ref (e.g. '@e3') in the current isolated session. The file is described by a descriptor and delivered either inline (base64, up to 5 MiB) or fetched by this server from storage (direct_storage, required above 5 MiB). Size and sha256 are verified and input.files is read back. Local paths are never accepted.",
		InputSchema: mcp.ToolInputSchema{
			Type: "object",
			Properties: map[string]interface{}{
				"ref": map[string]interface{}{
					"type":        "string",
					"description": "Element reference from browser_snapshot (e.g., '@e1') of the input type=file or of a visible label bound to it.",
				},
				"file": map[string]interface{}{
					"type":                 "object",
					"description":          "File descriptor (file_ref contract).",
					"additionalProperties": false,
					"required":             []string{"file_ref", "file_name", "media_type", "byte_length", "sha256", "delivery"},
					"properties": map[string]interface{}{
						"file_ref":    map[string]interface{}{"type": "string"},
						"file_name":   map[string]interface{}{"type": "string", "minLength": 1, "maxLength": 255},
						"media_type":  map[string]interface{}{"type": "string"},
						"byte_length": map[string]interface{}{"type": "integer", "minimum": 1, "maximum": 1073741824},
						"sha256":      map[string]interface{}{"type": "string", "description": "Lowercase hex, 64 characters."},
						"delivery":    map[string]interface{}{"type": "string", "enum": []string{"gateway_inline", "direct_storage"}},
					},
				},
				"source": map[string]interface{}{
					"type":        "object",
					"description": "Where the bytes come from: {kind:'inline_base64',data} for gateway_inline, {kind:'storage_url',url} for direct_storage.",
					"properties": map[string]interface{}{
						"kind": map[string]interface{}{"type": "string", "enum": []string{"inline_base64", "storage_url"}},
						"data": map[string]interface{}{"type": "string"},
						"url":  map[string]interface{}{"type": "string"},
					},
					"required": []string{"kind"},
				},
				"timeout": map[string]interface{}{
					"type":        "integer",
					"description": "Timeout in milliseconds for the browser action (default: 30000)",
				},
			},
			Required: []string{"ref", "file", "source"},
		},
	}
}

// Handler returns the tool handler function.
func (t *AttachFileTool) Handler() server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, err := getArgsMap(request.Params.Arguments)
		if err != nil {
			return createErrorResult(err), nil
		}
		req, ref, err := attachFileRequestFromArgs(args)
		if err != nil {
			return createErrorResult(err), nil
		}
		if err := browser.ValidateAttachFile(withPlaceholderSelector(req)); err != nil {
			return createErrorResult(err), nil
		}

		// Never log the source (inline bytes or signed URL).
		t.logger.Debug("executing attach file",
			zap.String("ref", ref),
			zap.String("file_ref", req.File.FileRef),
			zap.Int64("byte_length", req.File.ByteLength),
			zap.String("delivery", req.File.Delivery))

		result, err := t.browserManager.AttachFile(ctx, ref, "", req)
		if err != nil {
			t.logger.Error("attach file failed", zap.Error(err))
			return createErrorResult(err), nil
		}
		return createTextResult(result)
	}
}

func withPlaceholderSelector(req browser.AttachFileRequest) browser.AttachFileRequest {
	req.Selector = "@pending"
	return req
}

func attachFileRequestFromArgs(args map[string]interface{}) (browser.AttachFileRequest, string, error) {
	var req browser.AttachFileRequest
	for _, key := range attachFileForbiddenPathArgs {
		if _, present := args[key]; present {
			return req, "", fmt.Errorf("%s: local paths are never accepted, send a file descriptor and a source", browser.AttachErrPathRefused)
		}
	}
	// Strict typing against the schema: no silent coercion, no unknown argument.
	for key := range args {
		switch key {
		case "ref", "file", "source", "timeout", "session_key":
		default:
			return req, "", fmt.Errorf("invalid_argument: unknown argument %q", key)
		}
	}
	if v, present := args["session_key"]; present {
		if _, ok := v.(string); !ok {
			return req, "", fmt.Errorf("invalid_argument: session_key must be a string")
		}
	}
	ref, err := getStringArg(args, "ref", true)
	if err != nil {
		return req, "", fmt.Errorf("invalid_argument: %v", err)
	}
	if v, present := args["timeout"]; present {
		n, err := attachInt64(v)
		if err != nil || n < 0 || n > 600000 {
			return req, "", fmt.Errorf("invalid_argument: timeout must be an integer between 0 and 600000 milliseconds")
		}
		req.Timeout = int(n)
	}
	fileMap, ok := args["file"].(map[string]interface{})
	if !ok {
		return req, "", fmt.Errorf("%s: file must be an object", browser.AttachErrDescriptorInvalid)
	}
	sourceMap, ok := args["source"].(map[string]interface{})
	if !ok {
		return req, "", fmt.Errorf("%s: source must be an object", browser.AttachErrSourceInvalid)
	}
	for _, key := range attachFileForbiddenPathArgs {
		if _, present := fileMap[key]; present {
			return req, "", fmt.Errorf("%s: local paths are never accepted", browser.AttachErrPathRefused)
		}
		if _, present := sourceMap[key]; present {
			return req, "", fmt.Errorf("%s: local paths are never accepted", browser.AttachErrPathRefused)
		}
	}
	if err := rejectUnknownKeys(fileMap, browser.AttachErrDescriptorInvalid, "file_ref", "file_name", "media_type", "byte_length", "sha256", "delivery"); err != nil {
		return req, "", err
	}
	// Each source kind accepts only its own keys: {"kind":"inline_base64",
	// "data":"..","url":false} is out of schema even though "url" is known.
	switch kind, _ := sourceMap["kind"].(string); kind {
	case browser.SourceInlineBase64:
		if err := rejectUnknownKeys(sourceMap, browser.AttachErrSourceInvalid, "kind", "data"); err != nil {
			return req, "", err
		}
	case browser.SourceStorageURL:
		if err := rejectUnknownKeys(sourceMap, browser.AttachErrSourceInvalid, "kind", "url"); err != nil {
			return req, "", err
		}
	default:
		return req, "", fmt.Errorf("%s: source.kind must be inline_base64 or storage_url", browser.AttachErrSourceInvalid)
	}
	for _, key := range []string{"data", "url"} {
		if v, present := sourceMap[key]; present {
			if _, isString := v.(string); !isString {
				return req, "", fmt.Errorf("%s: source.%s must be a string", browser.AttachErrSourceInvalid, key)
			}
		}
	}

	for _, key := range []string{"file_ref", "file_name", "media_type", "sha256", "delivery"} {
		if v, present := fileMap[key]; present {
			if _, ok := v.(string); !ok {
				return req, "", fmt.Errorf("%s: file.%s must be a string", browser.AttachErrDescriptorInvalid, key)
			}
		}
	}
	length, err := attachInt64(fileMap["byte_length"])
	if err != nil {
		return req, "", fmt.Errorf("%s: byte_length must be an integer", browser.AttachErrDescriptorInvalid)
	}
	req.File = browser.FileDescriptor{
		FileRef:    attachString(fileMap["file_ref"]),
		FileName:   attachString(fileMap["file_name"]),
		MediaType:  attachString(fileMap["media_type"]),
		ByteLength: length,
		SHA256:     attachString(fileMap["sha256"]),
		Delivery:   attachString(fileMap["delivery"]),
	}
	req.Source = browser.FileSource{
		Kind: attachString(sourceMap["kind"]),
		Data: attachString(sourceMap["data"]),
		URL:  attachString(sourceMap["url"]),
	}
	return req, ref, nil
}

func rejectUnknownKeys(m map[string]interface{}, code string, allowed ...string) error {
	set := make(map[string]struct{}, len(allowed))
	for _, k := range allowed {
		set[k] = struct{}{}
	}
	for k := range m {
		if _, ok := set[k]; !ok {
			return fmt.Errorf("%s: unknown property %q", code, k)
		}
	}
	return nil
}

func attachString(v interface{}) string {
	s, _ := v.(string)
	return s
}

func attachInt64(v interface{}) (int64, error) {
	switch n := v.(type) {
	case float64:
		if n != math.Trunc(n) || n > math.MaxInt64/2 || n < 0 {
			return 0, fmt.Errorf("not an integer")
		}
		return int64(n), nil
	case int:
		return int64(n), nil
	case int64:
		return n, nil
	case json.Number:
		return n.Int64()
	}
	return 0, fmt.Errorf("not an integer")
}

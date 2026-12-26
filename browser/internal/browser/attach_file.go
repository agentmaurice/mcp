// browser_attach_file : choix de conception (relecture adverse, points refutes).
//
//   - Autorisation de file_ref : elle releve de l'admission AgentMaurice en
//     amont. Cet outil n'accepte jamais de chemin local, exige des octets
//     (inline_base64) ou une URL de stockage, et verifie taille et sha256
//     contre le descripteur avant tout effet.
//   - Evenement change : DOM.setFileInputFiles declenche nativement les
//     evenements input et change ; aucun evenement n'est emule.
//   - Ref d'un label : une ref designe toujours l'input type=file ; un label
//     visible lie sert seulement de preuve de visibilite quand l'input est
//     masque (opacite 0, etc.).
package browser

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"go.uber.org/zap"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

// MaxInlineFileBytes is the 5 Mio ceiling: above it, bytes never travel in an
// MCP call (and therefore never through the gateways).
const MaxInlineFileBytes = 5 * 1024 * 1024

const (
	maxAttachFileBytes     = 1 << 30
	defaultDownloadTimeout = 2 * time.Minute

	DeliveryGatewayInline = "gateway_inline"
	DeliveryDirectStorage = "direct_storage"

	SourceInlineBase64 = "inline_base64"
	SourceStorageURL   = "storage_url"
)

// Stable error codes returned by browser_attach_file. The code is always the
// prefix of the error message, followed by ": ".
const (
	AttachErrDescriptorInvalid   = "file_descriptor_invalid"
	AttachErrNameInvalid         = "file_name_invalid"
	AttachErrDeliveryNotAllowed  = "delivery_requires_direct_storage"
	AttachErrSourceInvalid       = "file_source_invalid"
	AttachErrSourceRefused       = "file_source_refused"
	AttachErrDownloadFailed      = "file_download_failed"
	AttachErrSizeMismatch        = "file_size_mismatch"
	AttachErrHashMismatch        = "file_hash_mismatch"
	AttachErrPathRefused         = "path_selection_refused"
	AttachErrTargetNotFileInput  = "target_not_file_input"
	AttachErrTargetNotVisible    = "target_not_visible"
	AttachErrObservationMismatch = "attach_observation_mismatch"
	AttachErrAttachFailed        = "attach_failed"
	AttachErrHandoffRequired     = "handoff_required"
)

// AttachError is a validation or effect error carrying a stable code.
type AttachError struct {
	Code    string
	Message string
}

func (e *AttachError) Error() string { return e.Code + ": " + e.Message }

func attachErr(code, format string, args ...any) *AttachError {
	return &AttachError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// FileDescriptor mirrors $defs.file_ref of the entity-interaction contract.
type FileDescriptor struct {
	FileRef    string `json:"file_ref"`
	FileName   string `json:"file_name"`
	MediaType  string `json:"media_type"`
	ByteLength int64  `json:"byte_length"`
	SHA256     string `json:"sha256"`
	Delivery   string `json:"delivery"`
}

// FileSource says where the bytes come from.
type FileSource struct {
	Kind string `json:"kind"`
	Data string `json:"data,omitempty"` // inline_base64
	URL  string `json:"url,omitempty"`  // storage_url
}

// AttachFileRequest is the request for Client.AttachFile. Selector is already
// resolved from the snapshot ref by the manager.
type AttachFileRequest struct {
	Selector string
	File     FileDescriptor
	Source   FileSource
	Timeout  int // milliseconds
}

// AttachFileResult is the result of a verified attach.
type AttachFileResult struct {
	Attached   bool   `json:"attached"`
	FileName   string `json:"file_name"`
	ByteLength int64  `json:"byte_length"`
	Observed   string `json:"observed"`
	Transfer   bool   `json:"transfer"`
	// AlreadyAttached is true when input.files already held exactly this file
	// (name, size, sha256): no transfer was redone.
	AlreadyAttached bool `json:"already_attached,omitempty"`
}

var (
	attachSHA256Pattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	attachMediaTypePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9!#$&^_.+-]*/[a-z0-9][a-z0-9!#$&^_.+-]*$`)
	attachRefPattern       = regexp.MustCompile(`^[A-Za-z0-9._:~-]{1,256}$`)
)

// ValidateAttachFile applies every rule that must hold before any effect.
func ValidateAttachFile(req AttachFileRequest) error {
	f := req.File
	if strings.TrimSpace(req.Selector) == "" {
		return attachErr(AttachErrDescriptorInvalid, "target selector is required")
	}
	if !attachRefPattern.MatchString(f.FileRef) {
		return attachErr(AttachErrDescriptorInvalid, "file_ref is missing or malformed")
	}
	if err := validateAttachFileName(f.FileName); err != nil {
		return err
	}
	if len(f.MediaType) < 3 || len(f.MediaType) > 127 || !attachMediaTypePattern.MatchString(f.MediaType) {
		return attachErr(AttachErrDescriptorInvalid, "media_type is missing or malformed")
	}
	if f.ByteLength < 1 || f.ByteLength > maxAttachFileBytes {
		return attachErr(AttachErrDescriptorInvalid, "byte_length must be between 1 and %d", maxAttachFileBytes)
	}
	if !attachSHA256Pattern.MatchString(f.SHA256) {
		return attachErr(AttachErrDescriptorInvalid, "sha256 must be 64 lowercase hex characters")
	}
	if f.Delivery != DeliveryGatewayInline && f.Delivery != DeliveryDirectStorage {
		return attachErr(AttachErrDescriptorInvalid, "delivery must be gateway_inline or direct_storage")
	}
	// Rule 1: above 5 Mio, never any bytes in the MCP call.
	if f.ByteLength > MaxInlineFileBytes && f.Delivery != DeliveryDirectStorage {
		return attachErr(AttachErrDeliveryNotAllowed, "files above %d bytes must use delivery direct_storage", MaxInlineFileBytes)
	}
	// Rule 2: delivery and source kind must agree.
	switch f.Delivery {
	case DeliveryGatewayInline:
		if req.Source.Kind != SourceInlineBase64 {
			return attachErr(AttachErrSourceInvalid, "gateway_inline requires source kind inline_base64")
		}
		if req.Source.Data == "" || req.Source.URL != "" {
			return attachErr(AttachErrSourceInvalid, "inline_base64 source requires data and no url")
		}
		if len(req.Source.Data) > base64.StdEncoding.EncodedLen(MaxInlineFileBytes)+4 {
			return attachErr(AttachErrSizeMismatch, "inline data exceeds %d bytes", MaxInlineFileBytes)
		}
	case DeliveryDirectStorage:
		if req.Source.Kind != SourceStorageURL {
			return attachErr(AttachErrSourceInvalid, "direct_storage requires source kind storage_url")
		}
		if req.Source.URL == "" || req.Source.Data != "" {
			return attachErr(AttachErrSourceInvalid, "storage_url source requires url and no data")
		}
		if err := validateStorageURL(req.Source.URL); err != nil {
			return err
		}
	}
	return nil
}

func validateAttachFileName(name string) error {
	if name == "" || utf8.RuneCountInString(name) > 255 || len(name) > 255 || !utf8.ValidString(name) {
		return attachErr(AttachErrNameInvalid, "file_name must be 1 to 255 characters and at most 255 bytes")
	}
	if name == "." || name == ".." {
		return attachErr(AttachErrNameInvalid, "file_name is not allowed")
	}
	for _, r := range name {
		if r == '/' || r == '\\' || r == ':' || r < 0x20 || r == 0x7f {
			return attachErr(AttachErrNameInvalid, "file_name must not contain path separators or control characters")
		}
	}
	return nil
}

// validateStorageURL accepts https only, plus http on loopback for tests.
// Messages never include the URL: it may carry a signature.
func validateStorageURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return attachErr(AttachErrSourceRefused, "storage url is malformed")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
	}
	return attachErr(AttachErrSourceRefused, "storage url must use https")
}

// loadAttachBytes obtains the bytes and verifies size then sha256 against the
// descriptor. The request must already have passed ValidateAttachFile.
func loadAttachBytes(ctx context.Context, req AttachFileRequest, httpClient *http.Client) ([]byte, error) {
	var data []byte
	switch req.File.Delivery {
	case DeliveryGatewayInline:
		decoded, err := base64.StdEncoding.DecodeString(req.Source.Data)
		if err != nil {
			return nil, attachErr(AttachErrSourceInvalid, "inline data is not valid base64")
		}
		data = decoded
	default:
		fetched, err := downloadStorage(ctx, req.Source.URL, req.File.ByteLength, httpClient)
		if err != nil {
			return nil, err
		}
		data = fetched
	}
	if int64(len(data)) != req.File.ByteLength {
		return nil, attachErr(AttachErrSizeMismatch, "received %d bytes, descriptor announces %d", len(data), req.File.ByteLength)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != req.File.SHA256 {
		return nil, attachErr(AttachErrHashMismatch, "sha256 does not match the descriptor")
	}
	return data, nil
}

func downloadStorage(ctx context.Context, rawURL string, expected int64, httpClient *http.Client) ([]byte, error) {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultDownloadTimeout}
	}
	// Never follow redirects: a redirect could leave the validated scheme/host.
	cl := *httpClient
	cl.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if cl.Timeout == 0 {
		cl.Timeout = defaultDownloadTimeout
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, attachErr(AttachErrSourceRefused, "storage url is malformed")
	}
	resp, err := cl.Do(httpReq)
	if err != nil {
		// url.Error embeds the full URL: do not propagate it.
		return nil, attachErr(AttachErrDownloadFailed, "storage request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, attachErr(AttachErrDownloadFailed, "storage answered HTTP %d", resp.StatusCode)
	}
	// Cut the stream one byte past the announced length.
	data, err := io.ReadAll(io.LimitReader(resp.Body, expected+1))
	if err != nil {
		return nil, attachErr(AttachErrDownloadFailed, "storage stream interrupted")
	}
	if int64(len(data)) > expected {
		return nil, attachErr(AttachErrSizeMismatch, "storage stream exceeds the announced %d bytes", expected)
	}
	return data, nil
}

// ObservedFile is one entry of input.files read back from the page.
type ObservedFile struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// fileInputDriver is the CDP surface used by the attach effect; faked in tests.
type fileInputDriver interface {
	// Inspect returns "ok", "missing", "not_file_input", "disabled" or "not_visible".
	Inspect(ctx context.Context) (string, error)
	SetFiles(ctx context.Context, path string) error
	// Observe reads input.files with the sha256 of each file computed in the page.
	Observe(ctx context.Context) ([]ObservedFile, error)
}

func observedString(files []ObservedFile) string {
	parts := make([]string, len(files))
	for i, f := range files {
		parts[i] = fmt.Sprintf("%s:%d", f.Name, f.Size)
	}
	return strings.Join(parts, ",")
}

func exactlyThisFile(files []ObservedFile, f FileDescriptor) bool {
	return len(files) == 1 && files[0].Name == f.FileName && files[0].Size == f.ByteLength && files[0].SHA256 == f.SHA256
}

// attachWithDriver writes the bytes to a private temp dir, sets them on the
// input and checks the postcondition (name, size and sha256). The temp file is
// kept until PurgeAttachFiles (retention) so that the form can still read it. If input.files already holds exactly this file, nothing is
// redone (idempotent resume).
func attachWithDriver(ctx context.Context, driver fileInputDriver, f FileDescriptor, data []byte) (*AttachFileResult, error) {
	return attachWithLoader(ctx, driver, f, func() ([]byte, error) { return data, nil })
}

// attachWithLoader is attachWithDriver with lazy bytes: load runs only after
// the target was inspected and found not to hold the file already, so a resume
// never touches the network (an expired storage link is then harmless).
func attachWithLoader(ctx context.Context, driver fileInputDriver, f FileDescriptor, load func() ([]byte, error)) (*AttachFileResult, error) {
	state, err := driver.Inspect(ctx)
	if err != nil {
		return nil, attachErr(AttachErrAttachFailed, "target inspection failed")
	}
	switch state {
	case "ok":
	case "not_visible":
		return nil, attachErr(AttachErrTargetNotVisible, "target file input and its labels are not visible")
	case "missing":
		return nil, attachErr(AttachErrTargetNotFileInput, "target element not found")
	default:
		return nil, attachErr(AttachErrHandoffRequired, "target is not a usable input type=file (%s): attach the file by hand", state)
	}

	if before, err := driver.Observe(ctx); err == nil && exactlyThisFile(before, f) {
		return &AttachFileResult{
			Attached: true, FileName: f.FileName, ByteLength: f.ByteLength,
			Observed: observedString(before), Transfer: false, AlreadyAttached: true,
		}, nil
	}

	data, err := load()
	if err != nil {
		return nil, err
	}

	dir, err := os.MkdirTemp("", "attach-")
	if err != nil {
		return nil, attachErr(AttachErrAttachFailed, "cannot create temporary directory")
	}
	// Chrome reads the chosen file lazily, at form submission: the file must outlive this call.
	// It is kept for attachRetention, then purged; a failure removes it at once.
	kept := false
	defer func() {
		if kept {
			retainAttachDir(dir)
		} else {
			os.RemoveAll(dir)
		}
	}()
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, attachErr(AttachErrAttachFailed, "cannot secure temporary directory")
	}
	path := filepath.Join(dir, f.FileName)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return nil, attachErr(AttachErrAttachFailed, "cannot write temporary file")
	}

	if err := driver.SetFiles(ctx, path); err != nil {
		// The environment refused the command: the user can still attach by hand.
		return nil, attachErr(AttachErrHandoffRequired, "DOM.setFileInputFiles was refused: attach the file by hand")
	}
	after, err := driver.Observe(ctx)
	if err != nil {
		return nil, attachErr(AttachErrObservationMismatch, "cannot read input.files back")
	}
	if !exactlyThisFile(after, f) {
		return nil, attachErr(AttachErrObservationMismatch, "input.files holds %q, expected %q with the announced sha256",
			observedString(after), fmt.Sprintf("%s:%d", f.FileName, f.ByteLength))
	}
	kept = true
	return &AttachFileResult{
		Attached:   true,
		FileName:   f.FileName,
		ByteLength: f.ByteLength,
		Observed:   observedString(after),
		Transfer:   true,
	}, nil
}

// attachRetention is how long a staged file stays readable after a successful attach.
const attachRetention = 30 * time.Minute

var attachKept = struct {
	sync.Mutex
	dirs map[string]time.Time
}{dirs: map[string]time.Time{}}

func retainAttachDir(dir string) {
	attachKept.Lock()
	defer attachKept.Unlock()
	attachKept.dirs[dir] = time.Now()
	purgeAttachDirsLocked(false)
}

// PurgeAttachFiles removes staged files: all of them (force) or only the expired ones.
func PurgeAttachFiles(force bool) {
	attachKept.Lock()
	defer attachKept.Unlock()
	purgeAttachDirsLocked(force)
}

func purgeAttachDirsLocked(force bool) {
	for dir, at := range attachKept.dirs {
		if force || time.Since(at) > attachRetention {
			os.RemoveAll(dir)
			delete(attachKept.dirs, dir)
		}
	}
}

// cdpFileInput implements fileInputDriver with chromedp.
type cdpFileInput struct{ selector string }

func quoteJS(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func (d cdpFileInput) Inspect(ctx context.Context) (string, error) {
	script := `(function(sel){
var el=document.querySelector(sel);
if(!el)return "missing";
if(el instanceof HTMLLabelElement&&el.control)el=el.control;
if(!(el instanceof HTMLInputElement)||el.type!=="file")return "not_file_input";
if(el.matches(':disabled'))return "disabled";
function vis(n){var s=getComputedStyle(n);
if(s.display==="none"||s.visibility==="hidden"||s.visibility==="collapse"||parseFloat(s.opacity)===0)return false;
var r=n.getBoundingClientRect();return r.width>0&&r.height>0;}
if(vis(el))return "ok";
var ls=el.labels?Array.from(el.labels):[];
for(var i=0;i<ls.length;i++){if(vis(ls[i]))return "ok";}
return "not_visible";})(` + quoteJS(d.selector) + `)`
	var out string
	if err := chromedp.Run(ctx, chromedp.Evaluate(script, &out)); err != nil {
		return "", err
	}
	return out, nil
}

func (d cdpFileInput) SetFiles(ctx context.Context, path string) error {
	// Resolve the control (a label ref designates its input) and set the files
	// on that exact node with DOM.setFileInputFiles.
	script := `(function(sel){var el=document.querySelector(sel);
if(el instanceof HTMLLabelElement&&el.control)el=el.control;return el;})(` + quoteJS(d.selector) + `)`
	return chromedp.Run(ctx, chromedp.ActionFunc(func(ctx context.Context) error {
		obj, exc, err := runtime.Evaluate(script).Do(ctx)
		if err != nil {
			return err
		}
		if exc != nil || obj == nil || obj.ObjectID == "" {
			return fmt.Errorf("target element not resolvable")
		}
		return dom.SetFileInputFiles([]string{path}).WithObjectID(obj.ObjectID).Do(ctx)
	}))
}

// maxObserveFallbackBytes bounds the base64 round trip used when
// crypto.subtle is unavailable (non-secure context).
const maxObserveFallbackBytes = 64 << 20

func (d cdpFileInput) Observe(ctx context.Context) ([]ObservedFile, error) {
	script := `(async function(sel,limit){
var el=document.querySelector(sel);
if(el instanceof HTMLLabelElement&&el.control)el=el.control;
if(!el||!el.files)return "[]";
var out=[];
for(var i=0;i<el.files.length;i++){
 var f=el.files[i];var item={name:f.name,size:f.size,sha256:""};
 try{
 if(globalThis.crypto&&crypto.subtle){
  var h=await crypto.subtle.digest("SHA-256",await f.arrayBuffer());
  item.sha256=Array.from(new Uint8Array(h)).map(function(b){return b.toString(16).padStart(2,"0");}).join("");
 }else if(f.size<=limit){
  var u=new Uint8Array(await f.arrayBuffer());var s="";
  for(var k=0;k<u.length;k+=32768){s+=String.fromCharCode.apply(null,u.subarray(k,k+32768));}
  item.b64=btoa(s);
 }
 }catch(e){item.sha256="";item.b64="";} // backing file gone or unreadable: unverifiable
 out.push(item);
}
return JSON.stringify(out);})(` + quoteJS(d.selector) + `,` + fmt.Sprint(maxObserveFallbackBytes) + `)`
	var raw string
	if err := chromedp.Run(ctx, chromedp.Evaluate(script, &raw, func(p *runtime.EvaluateParams) *runtime.EvaluateParams {
		return p.WithAwaitPromise(true)
	})); err != nil {
		return nil, err
	}
	var items []struct {
		ObservedFile
		B64 string `json:"b64"`
	}
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return nil, err
	}
	files := make([]ObservedFile, len(items))
	for i, it := range items {
		files[i] = it.ObservedFile
		if it.B64 != "" {
			b, err := base64.StdEncoding.DecodeString(it.B64)
			if err != nil {
				return nil, err
			}
			sum := sha256.Sum256(b)
			files[i].SHA256 = hex.EncodeToString(sum[:])
		}
	}
	return files, nil
}

// AttachFile attaches the described file to the input file designated by
// req.Selector in the current isolated session.
func (c *Client) AttachFile(ctx context.Context, req AttachFileRequest) (*AttachFileResult, error) {
	if err := ValidateAttachFile(req); err != nil {
		return nil, err
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := c.requireSessionLocked(); err != nil {
		return nil, err
	}
	timeout := c.config.DefaultTimeout
	if req.Timeout > 0 {
		timeout = time.Duration(req.Timeout) * time.Millisecond
	}
	opCtx, cancel := c.actionContext(ctx, timeout)
	defer cancel()

	// Bytes are fetched lazily, after the "already attached" check (no network on resume).
	res, err := attachWithLoader(opCtx, cdpFileInput{selector: req.Selector}, req.File, func() ([]byte, error) {
		return loadAttachBytes(opCtx, req, nil)
	})
	if err != nil {
		var ae *AttachError
		if errors.As(err, &ae) {
			c.logger.Warn("attach file refused", zap.String("code", ae.Code))
			return nil, err
		}
		return nil, shared.ErrBrowserAction("attach_file", err)
	}
	return res, nil
}

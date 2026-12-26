package browser

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func attachFixture(content []byte) AttachFileRequest {
	sum := sha256.Sum256(content)
	return AttachFileRequest{
		Selector: "#upload",
		File: FileDescriptor{
			FileRef:    "file_1",
			FileName:   "devis.pdf",
			MediaType:  "application/pdf",
			ByteLength: int64(len(content)),
			SHA256:     hex.EncodeToString(sum[:]),
			Delivery:   DeliveryGatewayInline,
		},
		Source: FileSource{Kind: SourceInlineBase64, Data: base64.StdEncoding.EncodeToString(content)},
	}
}

func attachCode(t *testing.T, err error) string {
	t.Helper()
	var ae *AttachError
	if !errors.As(err, &ae) {
		t.Fatalf("expected AttachError, got %v", err)
	}
	return ae.Code
}

func TestValidateAttachFileAcceptsInline(t *testing.T) {
	if err := ValidateAttachFile(attachFixture([]byte("hello"))); err != nil {
		t.Fatal(err)
	}
}

func TestValidateAttachFileRules(t *testing.T) {
	big := attachFixture([]byte("x"))
	big.File.ByteLength = MaxInlineFileBytes + 1

	storage := attachFixture([]byte("x"))
	storage.File.Delivery = DeliveryDirectStorage
	storage.Source = FileSource{Kind: SourceStorageURL, URL: "https://files.example.test/a?sig=secret"}

	cases := []struct {
		name   string
		mutate func(*AttachFileRequest)
		base   AttachFileRequest
		code   string
	}{
		{"inline above 5 MiB", func(*AttachFileRequest) {}, big, AttachErrDeliveryNotAllowed},
		{"name with slash", func(r *AttachFileRequest) { r.File.FileName = "a/b.pdf" }, attachFixture([]byte("x")), AttachErrNameInvalid},
		{"name with backslash", func(r *AttachFileRequest) { r.File.FileName = `a\b.pdf` }, attachFixture([]byte("x")), AttachErrNameInvalid},
		{"name with control", func(r *AttachFileRequest) { r.File.FileName = "a\x01b" }, attachFixture([]byte("x")), AttachErrNameInvalid},
		{"name dotdot", func(r *AttachFileRequest) { r.File.FileName = ".." }, attachFixture([]byte("x")), AttachErrNameInvalid},
		{"bad sha", func(r *AttachFileRequest) { r.File.SHA256 = "ABC" }, attachFixture([]byte("x")), AttachErrDescriptorInvalid},
		{"bad delivery", func(r *AttachFileRequest) { r.File.Delivery = "buffer" }, attachFixture([]byte("x")), AttachErrDescriptorInvalid},
		{"zero length", func(r *AttachFileRequest) { r.File.ByteLength = 0 }, attachFixture([]byte("x")), AttachErrDescriptorInvalid},
		{"inline with url kind", func(r *AttachFileRequest) { r.Source = FileSource{Kind: SourceStorageURL, URL: "https://x.test/a"} }, attachFixture([]byte("x")), AttachErrSourceInvalid},
		{"storage with inline kind", func(r *AttachFileRequest) { r.Source = FileSource{Kind: SourceInlineBase64, Data: "eA=="} }, storage, AttachErrSourceInvalid},
		{"storage http remote", func(r *AttachFileRequest) { r.Source.URL = "http://files.example.test/a" }, storage, AttachErrSourceRefused},
		{"storage file scheme", func(r *AttachFileRequest) { r.Source.URL = "file:///etc/passwd" }, storage, AttachErrSourceRefused},
		{"storage userinfo", func(r *AttachFileRequest) { r.Source.URL = "https://u:p@x.test/a" }, storage, AttachErrSourceRefused},
		{"no selector", func(r *AttachFileRequest) { r.Selector = "" }, attachFixture([]byte("x")), AttachErrDescriptorInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.base
			tc.mutate(&req)
			err := ValidateAttachFile(req)
			if err == nil {
				t.Fatal("expected refusal")
			}
			if got := attachCode(t, err); got != tc.code {
				t.Fatalf("code = %s, want %s", got, tc.code)
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "example.test") {
				t.Fatalf("error leaks URL: %v", err)
			}
		})
	}
}

func TestValidateAttachFileLargeDirectStorageAllowed(t *testing.T) {
	req := attachFixture([]byte("x"))
	req.File.ByteLength = MaxInlineFileBytes + 1
	req.File.Delivery = DeliveryDirectStorage
	req.Source = FileSource{Kind: SourceStorageURL, URL: "https://files.example.test/a"}
	if err := ValidateAttachFile(req); err != nil {
		t.Fatal(err)
	}
}

func TestLoadAttachBytesInlineMismatches(t *testing.T) {
	req := attachFixture([]byte("hello"))
	if _, err := loadAttachBytes(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}

	size := attachFixture([]byte("hello"))
	size.File.ByteLength = 4
	_, err := loadAttachBytes(context.Background(), size, nil)
	if attachCode(t, err) != AttachErrSizeMismatch {
		t.Fatalf("got %v", err)
	}

	hash := attachFixture([]byte("hello"))
	hash.File.SHA256 = strings.Repeat("0", 64)
	_, err = loadAttachBytes(context.Background(), hash, nil)
	if attachCode(t, err) != AttachErrHashMismatch {
		t.Fatalf("got %v", err)
	}
}

func storageRequest(content []byte, url string) AttachFileRequest {
	req := attachFixture(content)
	req.File.Delivery = DeliveryDirectStorage
	req.Source = FileSource{Kind: SourceStorageURL, URL: url}
	return req
}

func TestLoadAttachBytesFromStorage(t *testing.T) {
	content := []byte("contenu stocke")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(content) }))
	defer srv.Close()

	req := storageRequest(content, srv.URL+"/f?sig=topsecret")
	if err := ValidateAttachFile(req); err != nil {
		t.Fatal(err)
	}
	got, err := loadAttachBytes(context.Background(), req, nil)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestLoadAttachBytesStorageStreamCut(t *testing.T) {
	content := []byte("0123456789")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(bytes.Repeat([]byte("a"), 1<<20)) // far more than announced
	}))
	defer srv.Close()
	req := storageRequest(content, srv.URL+"/f")
	_, err := loadAttachBytes(context.Background(), req, nil)
	if attachCode(t, err) != AttachErrSizeMismatch {
		t.Fatalf("got %v", err)
	}
}

func TestLoadAttachBytesStorageErrorsDoNotLeakURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://elsewhere.test/x", http.StatusFound)
	}))
	url := srv.URL + "/f?sig=topsecret"
	req := storageRequest([]byte("x"), url)
	_, err := loadAttachBytes(context.Background(), req, nil)
	if attachCode(t, err) != AttachErrDownloadFailed || strings.Contains(err.Error(), "topsecret") {
		t.Fatalf("got %v", err)
	}
	srv.Close()
	_, err = loadAttachBytes(context.Background(), req, nil)
	if attachCode(t, err) != AttachErrDownloadFailed || strings.Contains(err.Error(), "topsecret") || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("got %v", err)
	}
}

type fakeDriver struct {
	inspect    string
	setErr     error
	before     []ObservedFile
	after      []ObservedFile
	observes   int
	setCalls   int
	setPath    string
	setContent []byte
	setDirMode os.FileMode
}

func (f *fakeDriver) Inspect(context.Context) (string, error) { return f.inspect, nil }
func (f *fakeDriver) SetFiles(_ context.Context, path string) error {
	f.setCalls++
	f.setPath = path
	f.setContent, _ = os.ReadFile(path)
	if st, err := os.Stat(path[:strings.LastIndex(path, "/")]); err == nil {
		f.setDirMode = st.Mode().Perm()
	}
	return f.setErr
}
func (f *fakeDriver) Observe(context.Context) ([]ObservedFile, error) {
	f.observes++
	if f.observes == 1 {
		return f.before, nil
	}
	return f.after, nil
}

func goodObserved(req AttachFileRequest) []ObservedFile {
	return []ObservedFile{{Name: req.File.FileName, Size: req.File.ByteLength, SHA256: req.File.SHA256}}
}

func TestAttachWithDriverSuccessAndCleanup(t *testing.T) {
	content := []byte("hello")
	req := attachFixture(content)
	d := &fakeDriver{inspect: "ok", after: goodObserved(req)}
	res, err := attachWithDriver(context.Background(), d, req.File, content)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Attached || !res.Transfer || res.AlreadyAttached || res.Observed != "devis.pdf:5" || res.FileName != "devis.pdf" || res.ByteLength != 5 {
		t.Fatalf("unexpected result %+v", res)
	}
	if !bytes.Equal(d.setContent, content) || !strings.HasSuffix(d.setPath, "/devis.pdf") {
		t.Fatalf("file not written under requested name: %s", d.setPath)
	}
	if d.setDirMode != 0o700 {
		t.Fatalf("temp dir mode = %o", d.setDirMode)
	}
	// kept for the form submission, purged on demand
	if _, err := os.Stat(d.setPath); err != nil {
		t.Fatalf("staged file must outlive the attach: %v", err)
	}
	PurgeAttachFiles(true)
	if _, err := os.Stat(d.setPath); !os.IsNotExist(err) {
		t.Fatalf("staged file still present after purge: %v", err)
	}
}

func TestAttachWithDriverAlreadyAttachedSkipsEffect(t *testing.T) {
	content := []byte("hello")
	req := attachFixture(content)
	d := &fakeDriver{inspect: "ok", before: goodObserved(req)}
	res, err := attachWithDriver(context.Background(), d, req.File, content)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Attached || !res.AlreadyAttached || res.Transfer || d.setCalls != 0 {
		t.Fatalf("unexpected %+v setCalls=%d", res, d.setCalls)
	}
}

func TestAttachWithDriverSameNameSizeOtherContentIsMismatch(t *testing.T) {
	content := []byte("hello")
	req := attachFixture(content)
	other := []ObservedFile{{Name: "devis.pdf", Size: 5, SHA256: strings.Repeat("a", 64)}}

	// Pre-existing different content: not "already attached", the effect runs,
	// and the postcondition then catches the wrong content.
	d := &fakeDriver{inspect: "ok", before: other, after: other}
	_, err := attachWithDriver(context.Background(), d, req.File, content)
	if attachCode(t, err) != AttachErrObservationMismatch || d.setCalls != 1 {
		t.Fatalf("got %v setCalls=%d", err, d.setCalls)
	}

	// Two files, one of them right: still a mismatch.
	d = &fakeDriver{inspect: "ok", after: append(goodObserved(req), other[0])}
	_, err = attachWithDriver(context.Background(), d, req.File, content)
	if attachCode(t, err) != AttachErrObservationMismatch {
		t.Fatalf("got %v", err)
	}
}

func TestAttachWithDriverFailuresCleanUp(t *testing.T) {
	content := []byte("hello")
	req := attachFixture(content)

	d := &fakeDriver{inspect: "ok", after: []ObservedFile{{Name: "devis.pdf", Size: 4, SHA256: req.File.SHA256}}}
	_, err := attachWithDriver(context.Background(), d, req.File, content)
	if attachCode(t, err) != AttachErrObservationMismatch {
		t.Fatalf("got %v", err)
	}
	if _, statErr := os.Stat(d.setPath); !os.IsNotExist(statErr) {
		t.Fatal("temp file leaked after mismatch")
	}

	d = &fakeDriver{inspect: "ok", setErr: errors.New("boom")}
	_, err = attachWithDriver(context.Background(), d, req.File, content)
	if attachCode(t, err) != AttachErrHandoffRequired {
		t.Fatalf("got %v", err)
	}
	if _, statErr := os.Stat(d.setPath); !os.IsNotExist(statErr) {
		t.Fatal("temp file leaked after set error")
	}
}

func TestAttachWithDriverRefusesBadTargets(t *testing.T) {
	content := []byte("hello")
	req := attachFixture(content)
	for state, want := range map[string]string{
		"not_visible":    AttachErrTargetNotVisible,
		"not_file_input": AttachErrHandoffRequired,
		"disabled":       AttachErrHandoffRequired,
		"missing":        AttachErrTargetNotFileInput,
	} {
		d := &fakeDriver{inspect: state}
		_, err := attachWithDriver(context.Background(), d, req.File, content)
		if attachCode(t, err) != want {
			t.Fatalf("%s: got %v", state, err)
		}
		if d.setPath != "" || d.observes != 0 {
			t.Fatalf("%s: effect performed before refusal", state)
		}
	}
}

func TestAttachWithLoaderResumeNeverLoads(t *testing.T) {
	content := []byte("hello")
	req := attachFixture(content)
	calls := 0
	// An expired storage link: loading would fail with a 403-like error.
	load := func() ([]byte, error) {
		calls++
		return nil, attachErr(AttachErrDownloadFailed, "storage answered HTTP 403")
	}

	d := &fakeDriver{inspect: "ok", before: goodObserved(req)}
	res, err := attachWithLoader(context.Background(), d, req.File, load)
	if err != nil || !res.AlreadyAttached || calls != 0 || d.setCalls != 0 {
		t.Fatalf("resume: %+v %v calls=%d", res, err, calls)
	}

	// Not attached yet: the source is needed, and its failure is reported.
	d = &fakeDriver{inspect: "ok"}
	_, err = attachWithLoader(context.Background(), d, req.File, load)
	if attachCode(t, err) != AttachErrDownloadFailed || calls != 1 || d.setCalls != 0 {
		t.Fatalf("got %v calls=%d", err, calls)
	}

	// Bad target: refused before any load.
	d = &fakeDriver{inspect: "not_visible"}
	_, err = attachWithLoader(context.Background(), d, req.File, load)
	if attachCode(t, err) != AttachErrTargetNotVisible || calls != 1 {
		t.Fatalf("got %v calls=%d", err, calls)
	}
}

func TestValidateAttachFileNameLimits(t *testing.T) {
	for _, name := range []string{".", "..", strings.Repeat("é", 128), "a/b", "a\\b", "C:secret.pdf"} {
		if err := validateAttachFileName(name); err == nil {
			t.Fatalf("%q must be refused", name)
		}
	}
	if err := validateAttachFileName(".env.pdf"); err != nil {
		t.Fatalf("a dotfile name is valid: %v", err)
	}
}

package browser

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

func findChrome() string {
	for _, p := range []string{
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
	} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	for _, n := range []string{"google-chrome", "chromium", "chromium-browser", "chrome"} {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	return ""
}

// TestAttachFileHeadlessChrome exercises the real CDP path; skipped without Chrome.
func TestAttachFileHeadlessChrome(t *testing.T) {
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome available")
	}
	alloc, cancelAlloc := chromedp.NewExecAllocator(context.Background(),
		append(chromedp.DefaultExecAllocatorOptions[:], chromedp.ExecPath(chrome), chromedp.Headless, chromedp.NoSandbox)...)
	defer cancelAlloc()
	ctx, cancel := chromedp.NewContext(alloc)
	defer cancel()
	ctx, cancelT := context.WithTimeout(ctx, 60*time.Second)
	defer cancelT()

	page := `<html><body>
<input type=file id=plain>
<input type=file id=again>
<input type=file id=resume>
<input type=file id=upload style="opacity:0;position:absolute;width:1px;height:1px"><label id=lbl for=upload>Joindre</label>
<label id=orphan>Sans controle</label>
<input type=file id=hidden style="display:none">
<input type=file id=viaLabel style="opacity:0;position:absolute;width:1px;height:1px"><label for=viaLabel>Choisir</label>
<input type=text id=txt>
</body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, page)
	}))
	defer srv.Close()

	// 127.0.0.1 is a secure context (crypto.subtle); data: URLs are not (base64 fallback).
	pages := map[string]string{
		"secure_context":     srv.URL,
		"non_secure_context": "data:text/html," + urlEscape(page),
	}
	for name, target := range pages {
		t.Run(name, func(t *testing.T) {
			if err := chromedp.Run(ctx, chromedp.Navigate(target), chromedp.WaitVisible("#plain", chromedp.ByQuery)); err != nil {
				t.Skipf("Chrome cannot navigate: %v", err)
			}
			runAttachScenario(t, ctx)
		})
	}
}

func runAttachScenario(t *testing.T, ctx context.Context) {
	content := []byte("hello")
	req := attachFixture(content)
	for _, sel := range []string{"#plain", "#viaLabel"} {
		d := cdpFileInput{selector: sel}
		res, err := attachWithDriver(ctx, d, req.File, content)
		if err != nil {
			t.Fatalf("%s: %v", sel, err)
		}
		if res.Observed != "devis.pdf:5" || !res.Transfer || res.AlreadyAttached {
			t.Fatalf("%s: unexpected %+v", sel, res)
		}
	}

	// The staged file is kept after the attach (Chrome reads it at form submission),
	// so a resume recognises the same name, size and sha256 and transfers nothing.
	res, err := attachWithDriver(ctx, cdpFileInput{selector: "#plain"}, req.File, content)
	if err != nil || !res.Attached || res.Transfer || !res.AlreadyAttached {
		t.Fatalf("resume after attach: %+v %v", res, err)
	}

	// Resume while the backing file still exists: same name, size and sha256
	// already in input.files, no new transfer.
	keep := filepath.Join(t.TempDir(), "devis.pdf")
	if err := os.WriteFile(keep, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := chromedp.Run(ctx, chromedp.SetUploadFiles("#resume", []string{keep}, chromedp.ByQuery)); err != nil {
		t.Fatal(err)
	}
	res, err = attachWithDriver(ctx, cdpFileInput{selector: "#resume"}, req.File, content)
	if err != nil || !res.AlreadyAttached || res.Transfer || !res.Attached {
		t.Fatalf("resume: %+v %v", res, err)
	}

	// A ref designating the <label> resolves to its input (label.control).
	res, err = attachWithDriver(ctx, cdpFileInput{selector: "#lbl"}, req.File, content)
	if err != nil || !res.Attached || !res.Transfer {
		t.Fatalf("label ref: %+v %v", res, err)
	}
	files, err := cdpFileInput{selector: "#upload"}.Observe(ctx)
	if err != nil || len(files) != 1 || files[0].Name != "devis.pdf" || files[0].Size != 5 {
		t.Fatalf("input behind the label holds %+v %v", files, err)
	}
	// A label without control is not a file input.
	_, err = attachWithDriver(ctx, cdpFileInput{selector: "#orphan"}, req.File, content)
	if attachCode(t, err) != AttachErrHandoffRequired {
		t.Fatalf("orphan label: got %v", err)
	}

	// Same name and size, different bytes than announced: postcondition fails.
	wrong := []byte("world")
	_, err = attachWithDriver(ctx, cdpFileInput{selector: "#again"}, req.File, wrong)
	if attachCode(t, err) != AttachErrObservationMismatch {
		t.Fatalf("content swap: got %v", err)
	}

	for sel, want := range map[string]string{
		"#hidden": AttachErrTargetNotVisible,
		"#txt":    AttachErrHandoffRequired,
		"#nope":   AttachErrTargetNotFileInput,
	} {
		_, err := attachWithDriver(ctx, cdpFileInput{selector: sel}, req.File, content)
		if attachCode(t, err) != want {
			t.Fatalf("%s: got %v", sel, err)
		}
	}
}

func urlEscape(s string) string {
	const hexd = "0123456789ABCDEF"
	out := make([]byte, 0, len(s)*3)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			out = append(out, c)
		} else {
			out = append(out, '%', hexd[c>>4], hexd[c&15])
		}
	}
	return string(out)
}

package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"go.uber.org/zap"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/config"
)

func chromeBinary() string {
	for _, p := range []string{os.Getenv("CHROME_BIN"), "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"} {
		if p != "" {
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	for _, n := range []string{"google-chrome", "chromium", "chromium-browser", "chrome"} {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	return ""
}

// realClient connects a Client to a headless Chrome of its own.
func realClient(t *testing.T) *Client {
	t.Helper()
	bin := chromeBinary()
	if bin == "" {
		t.Skip("no Chrome available")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	cmd := exec.Command(bin, "--headless=new", "--no-sandbox", "--disable-gpu", fmt.Sprintf("--remote-debugging-port=%d", port),
		"--user-data-dir="+t.TempDir(), "about:blank")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	endpoint := fmt.Sprintf("http://127.0.0.1:%d", port)
	for i := 0; i < 100; i++ {
		if resp, err := http.Get(endpoint + "/json/version"); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	c := NewIsolatedClient(&config.BrowserConfig{CDPEndpoint: endpoint, DefaultTimeout: 15 * time.Second, WindowWidth: 1200, WindowHeight: 800}, zap.NewNop())
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Disconnect() })
	return c
}

func serve(t *testing.T, body string) *httptest.Server {
	t.Helper()
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><body>"+body+"</body></html>")
	}))
	// All interfaces: reachable as 127.0.0.1 and as localhost (two origins).
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	s.Listener = ln
	s.Start()
	s.URL = strings.Replace(s.URL, "[::]", "127.0.0.1", 1)
	t.Cleanup(s.Close)
	return s
}

// The whole page is read by the real client: past the 50th element, in
// attributes, form values, shadow roots, next to other text, and in frames of
// another origin.
func TestPageHoldsSecretReadsTheWholePageInARealBrowser(t *testing.T) {
	c := realClient(t)
	secret := strings.Join([]string{"abcdef", "0123456789", "abcdef01"}, "")
	bearer := "Bearer " + secret
	many := "<ul>" + strings.Repeat("<li>ordinaire</li>", 300) + "</ul>"
	other := serve(t, "<p>"+bearer+"</p>")
	otherURL := strings.Replace(other.URL, "127.0.0.1", "localhost", 1) // another origin
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"clean", many, false},
		{"after the 50th element", many + "<button>Copier token=" + secret + "</button>", true},
		{"hidden attribute", many + "<div hidden aria-label='token=" + secret + "'></div>", true},
		{"input value", "<input><script>document.querySelector('input').value='token=" + secret + "'</script>", true},
		{"open shadow root", "<div id=h></div><script>document.getElementById('h').attachShadow({mode:'open'}).innerHTML='<p>token=" + secret + "</p>'</script>", true},
		{"glued to a neighbour", "<div>Préfixe</div><button>" + bearer + "</button>", true},
		{"glued inline", "<span>Préfixe</span><b>" + bearer + "</b>", true},
		{"cross-origin frame", "<button>Ok</button><iframe src='" + otherURL + "'></iframe>", false}, // unreadable: refused, see below
		{"same-origin frame", "<iframe srcdoc='<p>" + bearer + "</p>'></iframe>", true},
		{"closed shadow root", "<div id=h></div><script>document.getElementById('h').attachShadow({mode:'closed'}).innerHTML='<p>token=" + secret + "</p>'</script>", true},
		{"two clean attributes side by side", "<div data-label='Bearer' data-id='ordinary123'></div>", false},
		{"plain word token", "<p>Le token de ce jeton est un mot</p>", false},
	}
	for _, tc := range cases {
		s := serve(t, tc.body)
		if err := chromedp.Run(c.ctx, chromedp.Navigate(s.URL), chromedp.Sleep(400*time.Millisecond)); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		got, err := c.PageHoldsSecret(context.Background())
		if tc.name == "cross-origin frame" {
			if !errors.Is(err, ErrPageUnreadable) {
				t.Errorf("a frame of another origin must refuse the page, got %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: secret=%v want %v", tc.name, got, tc.want)
		}
	}
}

// Same verdicts as JavaScript on the extension's sources, over text built to
// split the two engines (unicode spaces, vertical tab, case folding).
func TestSecretRuleMatchesJavaScriptOnTheExtensionSources(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	secret := strings.Join([]string{"abcdef", "0123456789"}, "")
	var samples []string
	for _, sp := range []string{" ", "\t", "\u000b", "\u000c", "\u00a0", "\u1680", "\u2003", "\u2028", "\u202f", "\u3000", "\ufeff", "\u0085", "\u200b"} {
		for _, key := range []string{"Bearer", "bearer", "password", "SECRET", "api_key", "token", "\uff22\uff25\uff21\uff32\uff25\uff32", "\u212aey"} {
			samples = append(samples, key+sp+secret, key+sp+":"+sp+secret, key+":"+sp+secret, key+"="+secret)
		}
	}
	samples = append(samples, "\u212aBearer "+secret+"abcdefgh", "\u017fbearer "+secret+"abcdefgh", "xBearer "+secret+"abcdefgh", "-Bearer "+secret+"abcdefgh", "Bearer"+"\n"+secret, "xsk_"+secret, "sk-"+secret, "AKIA"+"ABCDEFGHIJKLMNOP", "ghp_short", "eyJabcdefgh.eyJabcdefgh.abcd")
	in, _ := json.Marshal(samples)
	var srcs []map[string]any
	for _, p := range append(append([]jsPattern{}, extensionPatterns...), additionalPatterns...) {
		srcs = append(srcs, map[string]any{"src": p.src, "i": p.ignoreCase})
	}
	pj, _ := json.Marshal(srcs)
	script := `const s=JSON.parse(process.argv[1]),p=JSON.parse(process.argv[2]).map(x=>new RegExp(x.src,x.i?'iu':'u'));
console.log(JSON.stringify(s.map(t=>p.some(r=>r.test(t)))))`
	out, err := exec.Command(node, "-e", script, string(in), string(pj)).Output()
	if err != nil {
		t.Fatal(err)
	}
	var js []bool
	if err := json.Unmarshal(out, &js); err != nil || len(js) != len(samples) {
		t.Fatalf("node answer: %v %s", err, out)
	}
	for i, smp := range samples {
		if got := ContainsSecret(smp); got != js[i] {
			t.Errorf("verdict differs on %q: go=%v js=%v", smp, got, js[i])
		}
	}
}

// A page that changes after the whole-page read and before the click is
// refused by the interaction script itself, in the evaluation that clicks: the
// gate of the session is blinded here on purpose.
type blindGate struct{ *Client }

func (blindGate) PageHoldsSecret(context.Context) (bool, error) { return false, nil }

func TestClickIsRefusedInTheSameEvaluationWhenThePageGrewASecret(t *testing.T) {
	c := realClient(t)
	secret := strings.Join([]string{"abcdef", "123456"}, "")
	// The button grows a secret into the page when it is found (hover/focus
	// handlers do the same in the wild), then must not be clicked.
	body := `<button id=b onclick="document.title='CLICKED'">Enregistrer</button>
<script>new MutationObserver(()=>{}).observe(document,{subtree:true,childList:true});
setTimeout(()=>{var p=document.createElement('p');p.textContent='password=` + secret + `';document.body.appendChild(p)},600)</script>`
	s := serve(t, body)
	if err := chromedp.Run(c.ctx, chromedp.Navigate(s.URL), chromedp.Sleep(1200*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	p, err := ParseEntityProfile([]byte(strings.Replace(testProfile, "http://127.0.0.1:1", "http://127.0.0.1", 1)))
	if err != nil {
		t.Fatal(err)
	}
	capability, _ := p.Capability("item.save", "1.0.0")
	sess := NewCapabilitySession(blindGate{c}, "session/t", "scope/t", "route-t", p, InteractionBudget{})
	res, err := sess.Run(context.Background(), capability, map[string]string{"name": "x"})
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Code != "secret_filtered" || res.EffectDispatched {
		t.Fatalf("the click must be refused before any effect: %+v", res)
	}
	var title string
	if err := chromedp.Run(c.ctx, chromedp.Title(&title)); err != nil {
		t.Fatal(err)
	}
	if title == "CLICKED" {
		t.Fatal("the button was clicked")
	}
}

// A page whose weight sits in an inert template is bounded by the script scan,
// before the DOM tree is brought back over CDP: it is refused, not read.
func TestHugeTemplateIsRefusedBeforeTheTreeIsRead(t *testing.T) {
	c := realClient(t)
	s := serve(t, "<p>visible</p><template>"+strings.Repeat("a", maxPageScanBytes+1024)+"</template>")
	if err := chromedp.Run(c.ctx, chromedp.Navigate(s.URL), chromedp.Sleep(800*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PageHoldsSecret(context.Background()); !errors.Is(err, ErrPageUnreadable) {
		t.Fatalf("a page over the bound must be refused, got %v", err)
	}
}

func TestSecretInsideATemplateIsRead(t *testing.T) {
	c := realClient(t)
	secret := strings.Join([]string{"abcdef", "123456"}, "")
	s := serve(t, "<p>visible</p><template><p>password="+secret+"</p></template>")
	if err := chromedp.Run(c.ctx, chromedp.Navigate(s.URL), chromedp.Sleep(500*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if got, err := c.PageHoldsSecret(context.Background()); err != nil || !got {
		t.Fatalf("got=%v err=%v", got, err)
	}
}

// The script scan itself, not only the CDP read, counts the template weight:
// evaluated alone on a page of an inert template over the bound, it reports it.
func TestScriptScanCountsTheTemplateWeight(t *testing.T) {
	c := realClient(t)
	s := serve(t, "<p>visible</p><template>"+strings.Repeat("a", maxPageScanBytes+1024)+"</template>")
	if err := chromedp.Run(c.ctx, chromedp.Navigate(s.URL), chromedp.Sleep(800*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var over bool
	if err := chromedp.Run(c.ctx, chromedp.Evaluate("("+pageScanFn+")("+fmt.Sprint(maxPageScanBytes)+").over", &over)); err != nil {
		t.Fatal(err)
	}
	if !over {
		t.Fatal("the script scan did not count the template content")
	}
	// An XHTML page names its elements in lower case: the template is found too.
	x := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xhtml+xml")
		_, _ = io.WriteString(w, `<html xmlns="http://www.w3.org/1999/xhtml"><body><p>ok</p><template><p>password=`+strings.Join([]string{"abcdef", "123456"}, "")+`</p></template></body></html>`)
	}))
	defer x.Close()
	if err := chromedp.Run(c.ctx, chromedp.Navigate(x.URL), chromedp.Sleep(500*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if got, err := c.PageHoldsSecret(context.Background()); err != nil || !got {
		t.Fatalf("xhtml template: got=%v err=%v", got, err)
	}
}

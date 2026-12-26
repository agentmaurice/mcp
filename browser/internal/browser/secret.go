package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
)

// ErrSecretFiltered is the typed refusal of a step whose page (or answer)
// carries a value recognised as a secret. It is raised before any effect.
var ErrSecretFiltered = errors.New("secret_filtered: the page carries a secret")

// ErrPageUnreadable is raised when the page cannot be read whole: the scan
// refuses it rather than let a part go unread.
var ErrPageUnreadable = errors.New("the page cannot be read whole")

// maxPageScanBytes bounds the text read back from the page for the scan. A page
// larger than this is refused (fail closed): a partial scan is false assurance.
const maxPageScanBytes = 8 << 20

// extensionPatterns are the JavaScript sources of the detection rule of the
// Chrome extension, byte for byte (SECRET_PATTERNS in src/tools/profile-capability.ts
// of the frere-maurice repository), with their flags. A change is made in both
// places; secret_parity_test.go compares them with the extension source and
// proves the same verdict on shared vectors.
var extensionPatterns = []jsPattern{
	{`\bbearer\s+[A-Za-z0-9._~+/=-]{8,}`, true},
	{`eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{4,}`, false},
	{`\b(?:sk|pk|glpat|ghp|xox[bp])[-_][A-Za-z0-9_-]{12,}`, false},
	{`AKIA[0-9A-Z]{16}`, false},
	{`-----BEGIN [A-Z ]*PRIVATE KEY-----`, false},
	{`(?:password|passwd|secret|api[_-]?key)\s*[:=]\s*[^\s"'<>]{6,}`, true},
}

// additionalPatterns go beyond the extension: the key word "token", which the
// bench injects (token=<hex>) and which the extension's own redaction already
// treats as a secret key. To be taken up by the extension rule.
var additionalPatterns = []jsPattern{
	{`\btoken\s*[:=]\s*[^\s"'<>]{6,}`, true},
}

type jsPattern struct {
	src        string
	ignoreCase bool
}

// compile translates a JavaScript pattern for RE2: \s covers there what it
// covers in JavaScript (Unicode spaces and the byte-order mark).
func (p jsPattern) compile() *regexp.Regexp {
	var b strings.Builder
	inClass := false
	for i := 0; i < len(p.src); i++ {
		switch c := p.src[i]; {
		case c == '\\' && i+1 < len(p.src):
			if p.src[i+1] == 's' {
				if inClass {
					b.WriteString(`\s\x{0B}\p{Z}\x{feff}`)
				} else {
					b.WriteString(`[\s\x{0B}\p{Z}\x{feff}]`)
				}
			} else {
				b.WriteByte(c)
				b.WriteByte(p.src[i+1])
			}
			i++
		case c == '[' && !inClass:
			inClass = true
			b.WriteByte(c)
		case c == ']' && inClass:
			inClass = false
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	src := b.String()
	if p.ignoreCase {
		// With the i and u flags JavaScript counts U+212A and U+017F as word
		// characters; RE2's \b does not. The leading boundary is spelled out.
		src = strings.ReplaceAll(src, `\b`, `(?:^|[^\w\x{212A}\x{017F}])`)
		src = "(?i)" + src
	}
	return regexp.MustCompile(src)
}

var secretPatterns = func() []*regexp.Regexp {
	var out []*regexp.Regexp
	for _, p := range append(append([]jsPattern{}, extensionPatterns...), additionalPatterns...) {
		out = append(out, p.compile())
	}
	return out
}()

// ContainsSecret reports whether text holds a value the rule recognises.
func ContainsSecret(text string) bool {
	for _, re := range secretPatterns {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}

// ContainsSecretJSON scans every string of the decoded form of v (keys and
// values, so an escaped line break is a real one, never the two characters of
// its encoding). A value that cannot be encoded is treated as a secret (fail
// closed).
func ContainsSecretJSON(v any) bool {
	raw, err := json.Marshal(v)
	if err != nil {
		return true
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return true
	}
	return stringsHoldSecret(generic)
}

func stringsHoldSecret(v any) bool {
	switch x := v.(type) {
	case string:
		return ContainsSecret(x)
	case []any:
		for _, e := range x {
			if stringsHoldSecret(e) {
				return true
			}
		}
	case map[string]any:
		for k, e := range x {
			if ContainsSecret(k) || stringsHoldSecret(e) {
				return true
			}
		}
	}
	return false
}

// pageScanFn reads the whole document and returns {over, blind, items}: every
// string on its own (a neighbour never glues itself to a value), namely each
// text node, each attribute value, form values, the visible text of the body
// (which joins inline neighbours), open shadow roots and same-origin frames.
// over: the page exceeds the bound. blind: a frame cannot be read (another
// origin, sandboxed), so the page is not readable as a whole.
const pageScanFn = `function(limit){
  var out=[], size=0, over=false, blind=false;
  function add(s){ if(!s||over) return; size+=s.length+1; if(size>limit){over=true;return;} out.push(s); }
  function walk(root){
    var doc=root.ownerDocument||root;
    var tw=doc.createTreeWalker(root,NodeFilter.SHOW_TEXT);
    for(var n=tw.nextNode();n&&!over;n=tw.nextNode()){ add(n.data); }
    var all=root.querySelectorAll('*');
    for(var i=0;i<all.length&&!over;i++){
      var el=all[i];
      for(var j=0;j<el.attributes.length;j++){ add(el.attributes[j].value); }
      if('value' in el && typeof el.value==='string') add(el.value);
      if(el.shadowRoot) walk(el.shadowRoot);
      if(el.localName==='template'&&el.content) walk(el.content);
      if(el.localName==='iframe'||el.localName==='frame'){ var d=null; try{ d=el.contentDocument; }catch(e){} if(d) walk(d); else blind=true; }
    }
    if(root.nodeType===9&&root.body) add(root.body.innerText);
  }
  add(document.title);
  walk(document);
  return {over:over,blind:blind,items:out};
}`

func pageScanExpression() string {
	return fmt.Sprintf("(%s)(%d)", pageScanFn, maxPageScanBytes)
}

// jsSecretCheck is the expression the interaction script evaluates right
// before a click: the same scan, the same rule (the JavaScript sources), in the
// same evaluation as the effect, so the page cannot change in between. It is
// true when the page holds a secret or cannot be read whole.
func jsSecretCheck() string {
	var res []string
	for _, p := range append(append([]jsPattern{}, extensionPatterns...), additionalPatterns...) {
		src, _ := json.Marshal(p.src)
		flags := "u"
		if p.ignoreCase {
			flags = "iu"
		}
		res = append(res, fmt.Sprintf("new RegExp(%s,%q)", src, flags))
	}
	return fmt.Sprintf("(()=>{const r=[%s];const s=(%s)(%d);return s.over||s.blind||s.items.some(t=>r.some(x=>x.test(t)));})()",
		strings.Join(res, ","), pageScanFn, maxPageScanBytes)
}

type pageScan struct {
	Over  bool     `json:"over"`
	Blind bool     `json:"blind"`
	Items []string `json:"items"`
}

// PageHoldsSecret reads the entire page of the bound tab, whatever the
// observation cap of the kernel, and reports whether it holds a secret. It
// reads every frame the tab walks, and the DOM tree pierced through closed
// shadow roots; a frame that cannot be read (another origin lives in a process
// of its own) refuses the page (fail closed), under ErrPageUnreadable. The
// text never leaves this function.
func (c *Client) PageHoldsSecret(ctx context.Context) (bool, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := c.requireSessionLocked(); err != nil {
		return false, err
	}
	opCtx, cancel := c.actionContextBound(ctx, c.config.DefaultTimeout+5*time.Second)
	defer cancel()
	expr := pageScanExpression()
	found := false
	err := chromedp.Run(opCtx, chromedp.ActionFunc(func(actionCtx context.Context) error {
		tree, err := page.GetFrameTree().Do(actionCtx)
		if err != nil {
			return fmt.Errorf("frame tree: %w", err)
		}
		var scan func(node *page.FrameTree) error
		scan = func(node *page.FrameTree) error {
			world, err := page.CreateIsolatedWorld(node.Frame.ID).WithWorldName("secret-scan").Do(actionCtx)
			if err != nil {
				return fmt.Errorf("frame %s unreadable: %w", node.Frame.ID, err)
			}
			res, exc, err := runtime.Evaluate(expr).WithContextID(world).WithReturnByValue(true).Do(actionCtx)
			if err != nil || exc != nil || res == nil {
				return fmt.Errorf("frame %s unreadable", node.Frame.ID)
			}
			var ps pageScan
			if json.Unmarshal(res.Value, &ps) != nil {
				return fmt.Errorf("frame %s: unexpected scan result", node.Frame.ID)
			}
			switch {
			case ps.Over:
				return fmt.Errorf("page exceeds %d bytes", maxPageScanBytes)
			case ps.Blind:
				return errors.New("a frame of another origin cannot be read")
			}
			for _, it := range ps.Items {
				if ContainsSecret(it) {
					found = true
				}
			}
			for _, child := range node.ChildFrames {
				if err := scan(child); err != nil {
					return err
				}
			}
			return nil
		}
		if err := scan(tree); err != nil {
			return err
		}
		// The pierced DOM tree reaches closed shadow roots, which no script of the
		// page world can reach; each text node and attribute is read on its own.
		root, err := dom.GetDocument().WithDepth(-1).WithPierce(true).Do(actionCtx)
		if err != nil {
			return fmt.Errorf("document: %w", err)
		}
		var visit func(n *cdp.Node)
		size, cdpOver := 0, false
		visit = func(n *cdp.Node) {
			if n == nil || cdpOver {
				return
			}
			size += len(n.NodeValue)
			for i := 1; i < len(n.Attributes); i += 2 {
				size += len(n.Attributes[i])
			}
			if size > maxPageScanBytes {
				cdpOver = true
				return
			}
			if ContainsSecret(n.NodeValue) {
				found = true
			}
			for i := 1; i < len(n.Attributes); i += 2 {
				if ContainsSecret(n.Attributes[i]) {
					found = true
				}
			}
			for _, ch := range n.Children {
				visit(ch)
			}
			for _, sr := range n.ShadowRoots {
				visit(sr)
			}
			visit(n.ContentDocument)
			visit(n.TemplateContent)
			for _, pe := range n.PseudoElements {
				visit(pe)
			}
		}
		visit(root)
		if cdpOver {
			return fmt.Errorf("page exceeds %d bytes", maxPageScanBytes)
		}
		return nil
	}))
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrPageUnreadable, err)
	}
	return found, nil
}

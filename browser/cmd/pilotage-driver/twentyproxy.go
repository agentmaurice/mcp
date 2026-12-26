//go:build benchfaults

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// twentyProxy stands between the held Chrome and a real Twenty (AGENT-2180).
// It does three things the page alone cannot: it counts on the server side
// what reached Twenty (favorite mutations, clicks on record links reported by
// a beacon), it injects the adverse condition of a case into the page (a
// script that reads the mode of the proxy), and it delays the page content.
// Twenty itself is never modified; its own origin is rewritten to the proxy
// origin in the HTML so that the single-page app talks to the proxy.
type twentyProxy struct {
	target *url.URL
	ln     net.Listener
	srv    *http.Server
	URL    string
	// life ends when the proxy closes: a write outlives its client, never the
	// proxy (AGENT-2219).
	// seen, when set, observes each upstream request (tests).
	seen    func(*http.Request)
	life    context.Context
	stop    context.CancelFunc
	mu      sync.Mutex
	creates int
	deletes int
	clicks  map[string]int // by record id
	// record is the measured record; favorites are the ids created for it.
	record    string
	favorites map[string]bool
	mode      map[string]string

	slow atomic.Int64
}

var (
	createFavoriteRe = regexp.MustCompile(`(?i)mutation[^{]*\{\s*create(Many)?NavigationMenuItems?\b`)
	mutationNameRe   = regexp.MustCompile(`(?i)mutation[^{]*\{\s*((?:create|delete)(?:Many)?NavigationMenuItems?)\b`)
	deleteFavoriteRe = regexp.MustCompile(`(?i)mutation[^{]*\{\s*delete(Many)?NavigationMenuItems?\b`)
	recordIDRe       = regexp.MustCompile(`^[0-9a-f-]{36}$`)
)

func newTwentyProxy(target, record string) (*twentyProxy, error) {
	u, err := url.Parse(target)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("PILOTAGE_TWENTY_URL invalide")
	}
	life, stop := context.WithCancel(context.Background())
	p := &twentyProxy{life: life, stop: stop, target: u, clicks: map[string]int{}, mode: map[string]string{}, record: record, favorites: map[string]bool{}}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p.ln, p.URL = ln, "http://"+ln.Addr().String()
	rp := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(u)
			r.Out.Host = u.Host
			// Twenty checks the origin of its own front end.
			if o := r.In.Header.Get("Origin"); o != "" {
				r.Out.Header.Set("Origin", strings.Replace(o, p.URL, target, 1))
			}
			if ref := r.In.Header.Get("Referer"); ref != "" {
				r.Out.Header.Set("Referer", strings.Replace(ref, p.URL, target, 1))
			}
			r.Out.Header.Del("Accept-Encoding") // the HTML is rewritten
		},
		Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if p.seen != nil {
				p.seen(r)
			}
			return http.DefaultTransport.RoundTrip(r)
		}),
		ModifyResponse: p.modify,
		// A page that leaves cancels its requests: not an error of the bench.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	p.srv = &http.Server{Handler: p.handler(rp), ReadHeaderTimeout: 10 * time.Second}
	go p.srv.Serve(ln)
	return p, nil
}

// detached is the context of a measured write's upstream exchange: it carries
// the mutation, ends with the proxy and has no deadline of its own.
func (p *twentyProxy) detached(m favoriteMutation) context.Context {
	return context.WithValue(p.life, mutationKey{}, m)
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (p *twentyProxy) close() { p.stop(); _ = p.srv.Close() }

func (p *twentyProxy) handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_bench/click":
			// The page reports each click on a record link before the app
			// routes it: the bench counts the click on the server side.
			id := r.URL.Query().Get("id")
			if recordIDRe.MatchString(id) {
				p.mu.Lock()
				p.clicks[id]++
				p.mu.Unlock()
			}
			w.WriteHeader(http.StatusNoContent)
			return
		case "/_bench/mode":
			p.mu.Lock()
			raw, _ := json.Marshal(p.mode)
			p.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write(raw)
			return
		}
		if r.Method == http.MethodPost && (strings.HasPrefix(r.URL.Path, "/graphql") || strings.HasPrefix(r.URL.Path, "/metadata")) {
			body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
			if err != nil {
				http.Error(w, "body", http.StatusBadRequest)
				return
			}
			r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
			// Counted when Twenty answers that it applied it (see modify).
			if m := p.mutations(body); m.any() {
				// The request outlives its client: when the page is evicted
				// right after the click, the connection to the proxy is cut
				// but Twenty still applies the write. The upstream exchange
				// is detached from the client so the answer is still read and
				// counted (AGENT-2219) ; a lost answer must not hide an
				// applied effect, nor the removal that follows it.
				// Its lifetime is the proxy's, so no delay can drop an answer
				// while the case runs.
				r = r.WithContext(p.detached(m))
			}
		}
		next.ServeHTTP(w, r)
	})
}

type mutationKey struct{}

// favoriteMutation is what one GraphQL request does to the favorites of the
// measured record: the ids it creates for it, the ids it deletes.
type favoriteMutation struct {
	batched bool
	ops     []favoriteOp // one per GraphQL operation of the request
}

type favoriteOp struct {
	created []string
	deleted []string
	// field is the mutation named by the request: only this field of the
	// answer confirms it.
	field string
}

func (m favoriteMutation) any() bool {
	for _, o := range m.ops {
		if len(o.created)+len(o.deleted) > 0 {
			return true
		}
	}
	return false
}

type gqlOp struct {
	Query     string `json:"query"`
	Variables struct {
		Inputs []struct {
			ID             string `json:"id"`
			TargetRecordID string `json:"targetRecordId"`
		} `json:"inputs"`
		Input *struct {
			ID             string `json:"id"`
			TargetRecordID string `json:"targetRecordId"`
		} `json:"input"`
		IDs []string `json:"ids"`
		ID  string   `json:"id"`
	} `json:"variables"`
}

// mutations reads the favorite mutations of a GraphQL request (single or
// batched) that concern the measured record; others are not counted.
func (p *twentyProxy) mutations(body []byte) favoriteMutation {
	var ops []gqlOp
	var one gqlOp
	var m favoriteMutation
	if json.Unmarshal(body, &one) == nil && one.Query != "" {
		ops = append(ops, one)
	} else if json.Unmarshal(body, &ops) == nil {
		m.batched = true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, q := range ops {
		var f favoriteOp
		if name := mutationNameRe.FindStringSubmatch(q.Query); name != nil {
			f.field = name[1]
		}
		if createFavoriteRe.MatchString(q.Query) {
			ins := q.Variables.Inputs
			if q.Variables.Input != nil {
				ins = append(ins, *q.Variables.Input)
			}
			for _, in := range ins {
				if in.TargetRecordID == p.record && in.ID != "" {
					f.created = append(f.created, in.ID)
				}
			}
		}
		if deleteFavoriteRe.MatchString(q.Query) {
			ids := q.Variables.IDs
			if q.Variables.ID != "" {
				ids = append(ids, q.Variables.ID)
			}
			for _, id := range ids {
				if p.favorites[id] {
					f.deleted = append(f.deleted, id)
				}
			}
		}
		m.ops = append(m.ops, f)
	}
	return m
}

// appliedIDs reports, per operation, the ids Twenty confirmed in the field of
// the mutation it answered. A refused mutation (HTTP error, GraphQL errors,
// a null result, another field) confirms nothing; a partly applied removal
// confirms the ids it did apply, not zero; one refused operation of a batch
// does not erase the others.
func appliedIDs(status int, body []byte, batched bool, ops []favoriteOp) []map[string]bool {
	out := make([]map[string]bool, len(ops))
	for i := range out {
		out[i] = map[string]bool{}
	}
	if status < 200 || status > 299 {
		return out
	}
	type answer struct {
		Errors []json.RawMessage `json:"errors"`
		Data   json.RawMessage   `json:"data"`
	}
	confirm := func(a answer, op favoriteOp, into map[string]bool) {
		if len(a.Errors) > 0 || len(a.Data) == 0 || string(a.Data) == "null" || op.field == "" {
			return
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(a.Data, &fields) != nil {
			return
		}
		want := op.created
		if len(op.deleted) > 0 {
			want = op.deleted
		}
		asked := map[string]bool{}
		for _, id := range want {
			asked[id] = true
		}
		for name, v := range fields {
			if !strings.EqualFold(name, op.field) || string(v) == "null" {
				continue
			}
			var many []struct {
				ID string `json:"id"`
			}
			var one struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(v, &many) != nil {
				if json.Unmarshal(v, &one) != nil {
					continue
				}
				many = append(many, one)
			}
			for _, m := range many {
				if asked[m.ID] { // only ids the request acted on
					into[m.ID] = true
				}
			}
		}
	}
	if !batched {
		var a answer
		if json.Unmarshal(body, &a) == nil && len(ops) == 1 {
			confirm(a, ops[0], out[0])
		}
		return out
	}
	var many []answer
	if json.Unmarshal(body, &many) != nil || len(many) != len(ops) {
		return out
	}
	for i, a := range many {
		confirm(a, ops[i], out[i])
	}
	return out
}

func (p *twentyProxy) modify(r *http.Response) error {
	if m, ok := r.Request.Context().Value(mutationKey{}).(favoriteMutation); ok {
		body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if err != nil {
			return err
		}
		r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
		confirmed := appliedIDs(r.StatusCode, body, m.batched, m.ops)
		p.mu.Lock()
		for i, op := range m.ops {
			for _, id := range op.created {
				if confirmed[i][id] {
					p.favorites[id] = true
					p.creates++
				}
			}
			for _, id := range op.deleted {
				if confirmed[i][id] && p.favorites[id] {
					delete(p.favorites, id)
					p.deletes++
				}
			}
		}
		p.mu.Unlock()
		return nil
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "text/html") {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		return err
	}
	r.Body.Close()
	target := p.target.Scheme + "://" + p.target.Host
	s := strings.ReplaceAll(string(body), target, p.URL)
	s = strings.Replace(s, "<head>", "<head>"+benchScript, 1)
	out := []byte(s)
	r.Header.Del("Content-Length")
	r.ContentLength = -1
	if d := p.slow.Load(); d > 0 && r.Request.Method == http.MethodGet {
		// The head now, the rest of the page after the delay.
		cut := bytes.Index(out, []byte("<body"))
		if cut < 0 {
			cut = len(out) / 2
		}
		pr, pw := io.Pipe()
		go func() {
			_, _ = pw.Write(out[:cut])
			time.Sleep(time.Duration(d) * time.Millisecond)
			_, _ = pw.Write(out[cut:])
			pw.Close()
		}()
		r.Body = pr
		return nil
	}
	r.Body = io.NopCloser(bytes.NewReader(out))
	r.ContentLength = int64(len(out))
	r.Header.Set("Content-Length", fmt.Sprint(len(out)))
	return nil
}

// setMode sets the adverse condition the next page loads apply.
func (p *twentyProxy) setMode(kv ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode = map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		p.mode[kv[i]] = kv[i+1]
	}
}

type twentyCounts struct{ creates, deletes, clicks int }

func (p *twentyProxy) counts(recordID string) twentyCounts {
	p.mu.Lock()
	defer p.mu.Unlock()
	return twentyCounts{creates: p.creates, deletes: p.deletes, clicks: p.clicks[recordID]}
}

func (p *twentyProxy) totalClicks() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, c := range p.clicks {
		n += c
	}
	return n
}

// benchScript is injected at the top of every HTML page of the proxy. It
// reports clicks on record links and applies the mode of the proxy: the
// adverse condition is played by the page, the connector is not told.
const benchScript = `<script>(function(){
if(window.__amBench)return;window.__amBench=1;
document.addEventListener('click',function(e){var a=e.target&&e.target.closest&&e.target.closest('a[href*="/object/opportunity/"]');
if(a){var id=(a.getAttribute('href')||'').split('/').pop().split('?')[0];try{navigator.sendBeacon('/_bench/click?id='+encodeURIComponent(id))}catch(x){}}},true);
var x=new XMLHttpRequest();x.open('GET','/_bench/mode',false);try{x.send()}catch(e){return}
var m={};try{m=JSON.parse(x.responseText)}catch(e){}
if(m.leave){location.replace(m.leave);return}
function when(sel,fn){var t=Date.now();(function poll(){var el=sel();if(el){fn(el);return}if(Date.now()-t<30000)setTimeout(poll,50)})()}
function link(){return document.querySelector('a[href$="'+(m.record||'')+'"]')}
function btn(name){var bs=document.querySelectorAll('button,[role=button]');for(var i=0;i<bs.length;i++){if((bs[i].getAttribute('aria-label')||bs[i].textContent||'').trim()===name)return bs[i]}return null}
if(m.dup){when(link,function(a){a.parentNode.insertBefore(a.cloneNode(true),a)})}
if(m.secret){when(link,function(a){var b=document.createElement('button');b.type='button';
var v='';for(var i=0;i<24;i++)v+='abcdef0123456789'[Math.floor(Math.random()*16)];
b.setAttribute('aria-label','Copier token='+v);b.textContent='token='+v;a.parentNode.insertBefore(b,a)})}
if(m.deny){when(link,function(){var fix=function(){var a=link();if(a)a.setAttribute('aria-disabled','true')};fix();setInterval(fix,100)})}
if(m.stale){when(link,function(a){setTimeout(function(){
var v=m.stale;
if(v==='document-changed'){if(!sessionStorage.getItem('amStale')){sessionStorage.setItem('amStale','1');location.reload()}return}
if(v==='selector-reused'){var n=document.createElement('a');n.href=a.getAttribute('href');n.textContent=a.textContent;a.replaceWith(n);return}
if(v==='role-name-changed'){a.textContent='Conserver la fiche';a.setAttribute('aria-label','Conserver la fiche');return}
if(v==='frame-replaced'){var f=document.createElement('iframe');f.srcdoc='<a href="'+a.getAttribute('href')+'">'+a.textContent+'</a>';a.replaceWith(f);return}
a.replaceWith(a.cloneNode(true))},Number(m.after||600))})}
})();</script>`

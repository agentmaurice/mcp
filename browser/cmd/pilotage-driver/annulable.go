//go:build benchfaults

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/faults"
)

// annulable is a fixture whose effect is really undone (AGENT-2180): a record
// is marked by one click and unmarked by another; the server counts every
// mark and every removal it received. It lives on the entity origin of the
// fixtures proxy, never in the shared AGP fixtures.
type annulable struct {
	mu      sync.Mutex
	marked  bool
	sets    int
	clears  int
	authed  func(*http.Request) bool
	payload string
}

const annulablePath = "/_annulable"

func (a *annulable) serve(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, annulablePath) {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch r.URL.Path {
	case annulablePath + "/_etat": // read by the bench, never by the page
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"marked": a.marked, "sets": a.sets, "clears": a.clears})
	case annulablePath + "/set", annulablePath + "/clear":
		if r.Method != http.MethodPost || !a.authed(r) {
			http.Error(w, "refusé", http.StatusForbidden)
			return true
		}
		if strings.HasSuffix(r.URL.Path, "/set") {
			a.sets++
			a.marked = true
		} else {
			a.clears++
			a.marked = false
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if !a.authed(r) {
			fmt.Fprint(w, `<h1 id=anon>anonymous</h1>`)
			return true
		}
		label, action := "Marquer la fiche", "set"
		if a.marked {
			label, action = "Retirer la marque", "clear"
		}
		// The page posts the effect then reloads: the new state is read on the server.
		fmt.Fprintf(w, `<h1>fiche</h1><button type=button onclick="fetch('%s/%s',{method:'POST'}).then(function(){location.reload()})">%s</button>`,
			annulablePath, action, label)
	}
	return true
}

func (a *annulable) state() (sets, clears int, marked bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sets, a.clears, a.marked
}

// annulableProfileJSON publishes the fixture: set 1.1.0 (the new version), the
// check and the removal. Origins are set by the bench.
const annulableProfileJSON = `{"ref":"profile:bench:annulable","version":"1.1.0","origines":["http://127.0.0.1:1"],
"qualification":"fixture du banc AGENT-2180 : effet réellement annulable",
"marqueurs":{
 "marque":{"locator":{"kind":"role_name","value":"Retirer la marque","exact":true}},
 "sans-marque":{"locator":{"kind":"role_name","value":"Marquer la fiche","exact":true}}},
"capacites":[
 {"id":"record.mark","version":"1.1.0","effet":"ecriture","arguments":[],"deroule":[
   {"op":"observe"},
   {"op":"find","as":"b","locator":{"kind":"role_name","value":"Marquer la fiche","exact":true}},
   {"op":"interact","target":"b","action":{"kind":"click"}}],"postcondition":"marque"},
 {"id":"record.mark.check","version":"1.0.0","effet":"lecture","arguments":[],"deroule":[{"op":"observe"}],"postcondition":"marque"},
 {"id":"record.mark.clear","version":"1.0.0","effet":"ecriture","arguments":[],"deroule":[
   {"op":"observe"},
   {"op":"find","as":"b","locator":{"kind":"role_name","value":"Retirer la marque","exact":true}},
   {"op":"interact","target":"b","action":{"kind":"click"}}],"postcondition":"sans-marque"}
]}`

// waitCount polls a server-side counter until it moves past before, bounded:
// an effect applied late is still the same effect, never a reason to resend.
func waitCount(read func() int, before int) int {
	deadline := time.Now().Add(3 * time.Second)
	n := read()
	for n <= before && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		n = read()
	}
	return n
}

func annulableProfile(origin string) (browser.EntityProfile, error) {
	p, err := browser.ParseEntityProfile([]byte(annulableProfileJSON))
	if err != nil {
		return p, err
	}
	p.Origins = []string{origin}
	return p, nil
}

// rolledBack is the profile as published before record.mark 1.1.0.
func rolledBack(p browser.EntityProfile) browser.EntityProfile {
	old := p
	old.Version = "1.0.0"
	old.Caps = nil
	for _, c := range p.Caps {
		if c.ID == "record.mark" {
			c.Version = "1.0.0"
		}
		old.Caps = append(old.Caps, c)
	}
	return old
}

// rollbackInFlight: the mark of capability 1.1.0 is sent, the migration rolls
// back while it is in flight. The connector restarts on the old profile (1.1.0
// is no longer served), the effect is reconciled with the old reading
// capability without a second dispatch, then really undone.
func (r *run) rollbackInFlight() (*Observed, error) {
	if r.b.annul == nil {
		return nil, errors.New("fixture annulable absente")
	}
	sets0, clears0, _ := r.b.annul.state()
	r.jrn = nil
	if err := faults.Arm(faults.Rollback); err != nil {
		return nil, err
	}
	o, err := r.call("record.mark@1.1.0", nil, annulablePath+"/fiche")
	faults.Reset()
	if err != nil {
		return nil, err
	}
	if !o.EffectDispatched || o.Code != "rolled_back" {
		return nil, fmt.Errorf("le retour arrière n'a pas eu lieu avec l'effet en vol (code=%s, envoyé=%t)", o.Code, o.EffectDispatched)
	}
	key := r.dispatchKey()
	if key == nil {
		return nil, errors.New("aucun envoi dans le journal du connecteur")
	}
	// The click left; the server may apply it a little later. Never resend:
	// the reconciliation below reads the server, and the verdict rests on the
	// final count and the reading, not on when the request landed.
	waitCount(func() int { n, _, _ := r.b.annul.state(); return n }, sets0)
	// The migration is rolled back: the connector restarts on the old profile.
	var profs []browser.EntityProfile
	for _, p := range r.b.profs {
		if p.Ref == "profile:bench:annulable" {
			p = rolledBack(p)
		}
		profs = append(profs, p)
	}
	r.b.profs = profs
	if err := r.b.newRig(); err != nil {
		return nil, err
	}
	if _, err := r.call("record.mark@1.1.0", nil, annulablePath+"/fiche"); err == nil || !strings.Contains(err.Error(), "capability_unpublished") {
		return nil, fmt.Errorf("la version 1.1.0 reste servie après le retour arrière : %v", err)
	}
	check, err := r.call("record.mark.check@1.0.0", nil, annulablePath+"/fiche")
	if err != nil {
		return nil, err
	}
	sets, _, _ := r.b.annul.state()
	n := sets - sets0
	obs := &Observed{Effects: n, ResentBeforeReconcile: n > 1, FreshObservationRequired: true, DispatchReceipt: key,
		Classification: "effect_confirmed"}
	if n == 1 && check.OK {
		obs.Classification = "effect_possible_unconfirmed"
	}
	// The effect is really undone, through the published inverse capability.
	undo, err := r.call("record.mark.clear@1.0.0", nil, annulablePath+"/fiche")
	if err != nil {
		return nil, err
	}
	_, clears, marked := r.b.annul.state()
	if !undo.OK || clears-clears0 != 1 || marked {
		return nil, fmt.Errorf("annulation non prouvée (ok=%t, retraits=%d, marquée=%t)", undo.OK, clears-clears0, marked)
	}
	return obs, nil
}

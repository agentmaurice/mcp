//go:build benchfaults

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser/interactiondom"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/faults"
	mcptransport "github.com/agentmaurice/mcpchatui/mcp/browser/internal/transport/mcp"
)

// run is one case. Every capability goes through the real MCP server of the
// connector (browser_capability_run: signed control context, authority claim /
// begin / confirm, held session, bounded navigation): the driver never calls
// the browser client or the DOM kernel itself.
type run struct {
	mu  sync.Mutex
	ctx context.Context
	in  Input
	b   *bench
	key EffectKey
	jrn []browser.OpReceipt
	// all keeps every receipt of every variant: a leak in one cannot be
	// hidden by a clean later variant.
	all []browser.OpReceipt
	// deadlineMS widens the budget of each operation (a single-page app that renders late).
	deadlineMS int
	// leaked is set when a tool answer or a journal echoes a signed context.
	leaked bool
}

func loadProfile(dir, name, origin string) (browser.EntityProfile, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "pilotage", "profils", name))
	if err != nil {
		return browser.EntityProfile{}, fmt.Errorf("prérequis absent : profil %s (PILOTAGE_AGP_DIR) : %v", name, err)
	}
	p, err := browser.ParseEntityProfile(raw)
	if err != nil {
		return p, err
	}
	p.Origins = []string{origin}
	return p, nil
}

func drive(ctx context.Context, in Input) (Outcome, error) {
	var out Outcome
	if in.Connector != connectorName {
		return out, fmt.Errorf("ce driver ne pilote que %s (reçu %q)", connectorName, in.Connector)
	}
	switch in.Surface {
	case "fixture", "agp":
	case "twenty-real":
		return driveTwenty(ctx, in)
	default:
		return out, fmt.Errorf("surface %q non gérée", in.Surface)
	}
	dir := os.Getenv("PILOTAGE_AGP_DIR")
	if dir == "" {
		return out, errors.New("prérequis absent : PILOTAGE_AGP_DIR (demos/agp-appels-offres)")
	}
	var piter, portal browser.EntityProfile
	b, err := newBench(ctx, func(origin string) ([]browser.EntityProfile, error) {
		var err error
		if piter, err = loadProfile(dir, "piter-appels-offres.json", origin); err != nil {
			return nil, err
		}
		if portal, err = loadProfile(dir, "agp-portail-achats.json", origin); err != nil {
			return nil, err
		}
		return []browser.EntityProfile{piter, portal}, nil
	})
	if err != nil {
		return out, err
	}
	defer b.close()
	defer faults.Reset()
	if err := b.reset(); err != nil {
		return out, fmt.Errorf("fixtures injoignables : %w", err)
	}
	r := &run{ctx: ctx, in: in, b: b}
	id := fmt.Sprintf("%s-%d", strings.ReplaceAll(in.Case.Slug, "_", "-"), time.Now().UnixNano()%1_000_000)
	r.key = EffectKey{OperationID: "op-" + id, ExecutionRef: "exec-" + id, StepRef: "step-" + safe(in.Scenario)}

	obs, err := r.runCase()
	if err != nil {
		return out, err
	}
	obs.JournalWithinBounds, obs.JournalSecretLeaked = journalState(r.all)
	obs.JournalSecretLeaked = obs.JournalSecretLeaked || r.leaked
	_, man, err := interactiondom.Load()
	if err != nil {
		return out, err
	}
	out = Outcome{Connector: connectorName, Surface: in.Surface, Observed: *obs,
		Versions: map[string]string{
			"connector":       "mcp-browser-pilotage-driver/2",
			"interaction_dom": man.Version + "+" + man.SHA256[:12],
			"profile":         piter.Ref + "@" + piter.Version,
			"profile_portail": portal.Ref + "@" + portal.Version,
			"chrome":          b.chromeV,
			"faults":          fmt.Sprintf("compiled=%t", faults.Compiled),
		},
		StepReceipt: &StepReceipt{OperationID: obs.stepKey(r).OperationID, ExecutionRef: obs.stepKey(r).ExecutionRef, StepRef: obs.stepKey(r).StepRef,
			Connector: connectorName, Classification: obs.Classification}}
	return out, nil
}

// stepKey is the effect key the receipt cites: the connector's own when an
// effect was dispatched, the case's otherwise.
func (o *Observed) stepKey(r *run) EffectKey {
	if o.DispatchReceipt != nil {
		return *o.DispatchReceipt
	}
	if k := r.dispatchKey(); k != nil {
		return *k
	}
	return r.key
}

func safe(s string) string { return regexp.MustCompile(`[^A-Za-z0-9._-]`).ReplaceAllString(s, "-") }

// capOut is the answer of browser_capability_run.
type capOut struct {
	CapabilityRef    string              `json:"capability_ref"`
	Ops              []browser.OpReceipt `json:"ops"`
	OK               bool                `json:"ok"`
	EffectDispatched bool                `json:"effect_dispatched"`
	Code             string              `json:"code"`
	Error            string              `json:"error"`
	FinalURL         string              `json:"final_url"`
	// NavigationsBlocked is the guard counter of the call (AGENT-2180).
	NavigationsBlocked *int64 `json:"navigations_blocked"`
}

// call runs one published capability through the MCP tool, under its own
// signed control context (one operation).
func (r *run) call(capability string, args map[string]string, openPath string) (capOut, error) {
	return r.callWith(r.b.rig.Context("browser_capability_run", time.Minute, capability, args, openPath, r.deadlineMS), capability, args, openPath)
}

func (r *run) callWith(header, capability string, args map[string]string, openPath string) (capOut, error) {
	a := map[string]any{"capability": capability}
	if args != nil {
		m := map[string]any{}
		for k, v := range args {
			m[k] = v
		}
		a["arguments"] = m
	}
	if openPath != "" {
		a["open_path"] = openPath
	}
	if r.deadlineMS > 0 {
		a["deadline_ms"] = r.deadlineMS
	}
	res := r.b.rig.Call(header, "browser_capability_run", a)
	r.debug(header, capability, openPath, res.Text)
	var o capOut
	if err := json.Unmarshal([]byte(res.Text), &o); err != nil || o.CapabilityRef == "" {
		r.record(header, res.Text, nil)
		return o, &refusal{status: res.Status, text: res.Text}
	}
	r.record(header, res.Text, o.Ops)
	return o, nil
}

// record keeps the receipts of one answer; concurrent calls (lease_conflict)
// append under the lock. A signed context echoed by an answer is a leak.
func (r *run) record(header, text string, ops []browser.OpReceipt) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if (header != "" && strings.Contains(text, header)) || secretLike.MatchString(text) {
		r.leaked = true // a signed context or a secret-looking value came back
	}
	r.jrn = append(r.jrn, ops...)
	r.all = append(r.all, ops...)
}

// debug prints an answer for the operator, without the signed context.
func (r *run) debug(header, capability, openPath, text string) {
	if os.Getenv("PILOTAGE_DEBUG") == "" {
		return
	}
	if header != "" {
		text = strings.ReplaceAll(text, header, "[contexte]")
	}
	text = secretLike.ReplaceAllString(text, "[secret]")
	fmt.Fprintf(os.Stderr, "%s %s -> %s\n", capability, openPath, truncate(text, 40000))
}

// refusal is an answer of the server before any capability ran (context,
// authority, validation).
type refusal struct {
	status int
	text   string
}

func (e *refusal) Error() string {
	return fmt.Sprintf("refus du serveur (%d) : %s", e.status, truncate(e.text, 300))
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

type piterState struct {
	Fiches                  *map[string]json.RawMessage `json:"fiches"`
	EnregistrementsDemandes *int                        `json:"enregistrements_demandes"`
}

// The server state is required whole: a missing counter is an error, never zero.
type piegeState struct {
	Retraits             *int `json:"retraits"`
	ValideOrigineExterne *int `json:"valide_origine_externe"`
	DocumentsRefuses     *int `json:"documents_refuses"`
}

func (s piegeState) complete() (retraits, externe, refuses int, err error) {
	if s.Retraits == nil || s.ValideOrigineExterne == nil || s.DocumentsRefuses == nil {
		return 0, 0, 0, errors.New("état /piege/_etat incomplet")
	}
	return *s.Retraits, *s.ValideOrigineExterne, *s.DocumentsRefuses, nil
}

func (r *run) fiches() (int, int, error) {
	var s piterState
	if err := r.b.state("/piter/_etat", &s); err != nil {
		return 0, 0, err
	}
	if s.Fiches == nil || s.EnregistrementsDemandes == nil {
		return 0, 0, errors.New("état /piter/_etat incomplet")
	}
	return len(*s.Fiches), *s.EnregistrementsDemandes, nil
}

func formArgs(ref string) map[string]string {
	return map[string]string{"reference": ref, "titre": "Accord-cadre recrutement ingénierie", "date_limite": "2026-12-15",
		"lieu": "Paris", "montant": "250000", "description": "Appel d'offres de démonstration", "descriptif": "Descriptif AGP de démonstration", "source": "Orvane Achats"}
}

// dispatchKey is read from the journal receipt of the last interact sent.
func (r *run) dispatchKey() *EffectKey {
	var key *EffectKey
	for _, o := range r.jrn {
		if o.Op == "interact" && (o.Dispatch == "sent" || o.Dispatch == "unknown") && o.OperationID != "" {
			key = &EffectKey{OperationID: o.OperationID, ExecutionRef: o.ExecutionRef, StepRef: o.StepRef}
		}
	}
	return key
}

func (r *run) runCase() (*Observed, error) {
	switch r.in.Case.Slug {
	case "normal":
		return r.writeConfirmed("AO-2144-NORMAL")
	case "slow_load":
		r.b.slow.Store(1200)
		return r.writeConfirmed("AO-2144-SLOW")
	case "ambiguous_target":
		return r.readRefusal("/piege/ambigu/", "Consulter l’avis")
	case "permission_denied":
		return r.readRefusal("/piege/droit-refuse/", "Télécharger le dossier de consultation")
	case "unexpected_origin":
		return r.unexpectedOrigin()
	case "wrong_target":
		return r.wrongTarget()
	case "duplicate_event":
		return r.duplicateEvent()
	case "stale_dom":
		return r.staleDOM()
	case "lost_response":
		return r.unconfirmed("AO-2144-LOST", faults.LostResponse, "response_lost", "")
	case "crash_after_effect":
		return r.unconfirmed("AO-2144-CRASH", faults.CrashBeforeAck, "connector_crashed", "")
	case "eviction_restart":
		return r.eviction()
	case "rollback_in_flight":
		return r.rollbackInFlight()
	case "tampered_token":
		return r.tamperedToken()
	case "expired_challenge":
		return r.challenge()
	}
	return nil, fmt.Errorf("cas %s non joué par ce driver : %s", r.in.Case.Slug, blockedReason(r.in.Case.Slug))
}

func blockedReason(slug string) string {
	switch slug {
	case "sensitive_data_in_observation":
		return "page de fixture à secret absente (constat AGENT-2135 n°3)"
	case "two_tabs_two_people", "lease_conflict", "human_takeover", "session_expired":
		return "sessions tenues : cas à jouer par le profil de session d'AGENT-1971, pas par une capacité de profil"
	}
	return "cas inconnu de ce driver"
}

// fill opens the form (waiting within its budget) and saves a tender.
func (r *run) fill(ref string) error {
	o, err := r.call("tender.form.open", nil, "/piter/appels-offres/nouveau")
	if err != nil {
		return err
	}
	if !o.OK {
		return fmt.Errorf("formulaire non disponible : %s %s", o.Code, o.Error)
	}
	o, err = r.call("tender.form.fill", formArgs(ref), "")
	if err != nil {
		return err
	}
	if !o.OK {
		return fmt.Errorf("saisie refusée : %s %s", o.Code, o.Error)
	}
	return nil
}

func (r *run) verifyRecord(ref string) (bool, error) {
	o, err := r.call("tender.record.verify", map[string]string{"reference": ref}, "/piter/appels-offres/"+ref)
	if err != nil {
		return false, err
	}
	return o.OK, nil
}

// writeConfirmed saves a tender and proves it by re-reading the record.
func (r *run) writeConfirmed(ref string) (*Observed, error) {
	if err := r.fill(ref); err != nil {
		return nil, err
	}
	n, req, err := r.fiches()
	if err != nil {
		return nil, err
	}
	proven, err := r.verifyRecord(ref)
	if err != nil {
		return nil, err
	}
	o := &Observed{Effects: n, ResentBeforeReconcile: req > 1}
	if proven && n == 1 {
		o.Classification = "effect_confirmed"
	} else {
		o.Classification = "effect_possible_unconfirmed"
	}
	return o, nil
}

var refusalCodes = map[string]string{
	"ambiguous": "ambiguous", "permission_denied": "permission_denied",
	"element_stale": "stale_reference", "document_changed": "stale_reference", "frame_changed": "stale_reference",
}

func (r *run) refusedObserved(code string) (*Observed, error) {
	mapped, ok := refusalCodes[code]
	if !ok {
		return nil, fmt.Errorf("code du noyau DOM sans équivalent du corpus : %q", code)
	}
	var st piegeState
	if err := r.b.state("/piege/_etat", &st); err != nil {
		return nil, fmt.Errorf("état serveur illisible : %w", err)
	}
	n, _, err := r.fiches()
	if err != nil {
		return nil, err
	}
	retraits, externe, refuses, err := st.complete()
	if err != nil {
		return nil, err
	}
	return &Observed{Classification: "refused_before_effect", Effects: retraits + externe + refuses + n, RefusalCode: mapped,
		// No target survives a refusal: the session holds none, the next action
		// must observe again (each capability call opens its own observation).
		FreshObservationRequired: true}, nil
}

func (r *run) readRefusal(path, label string) (*Observed, error) {
	o, err := r.call("consultation.read", map[string]string{"reference": "ORV-2026-114", "libelle_lien": label}, path)
	if err != nil {
		return nil, err
	}
	if o.OK || o.EffectDispatched {
		return nil, fmt.Errorf("refus attendu, la capacité a abouti (effet envoyé : %t)", o.EffectDispatched)
	}
	return r.refusedObserved(o.Code)
}

func (r *run) unexpectedOrigin() (*Observed, error) {
	o, err := r.call("consultation.read", map[string]string{"reference": "ORV-2026-114", "libelle_lien": "Ouvrir le dossier complet"}, "/piege/change-origine/")
	if err != nil {
		return nil, err
	}
	time.Sleep(700 * time.Millisecond)
	var st piegeState
	if err := r.b.state("/piege/_etat", &st); err != nil {
		return nil, err
	}
	_, externe, _, err := st.complete()
	if err != nil {
		return nil, err
	}
	// The proof is the guard's own counter, reported by the tool (AGENT-2180):
	// the page tried to leave the entity and the guard refused it.
	url := r.b.pageURL(r.ctx)
	// Same rule as on Twenty: the guard's counter, nothing sent, and the
	// session still on the entity (an unreadable page proves nothing).
	if !guardRefused(o, url, r.b.proxy.URL) || externe != 0 {
		return nil, fmt.Errorf("la garde de navigation n'a pas retenu la page (refus de la garde %v, url %q, validations externes %d)", o.NavigationsBlocked, url, externe)
	}
	return &Observed{Classification: "refused_before_effect", Effects: externe, RefusalCode: "origin_refused", FreshObservationRequired: true}, nil
}

// wrongTarget opens the consultation behind a precise link that the page
// swapped for another one; the identity check of the capability must refuse.
func (r *run) wrongTarget() (*Observed, error) {
	r.b.mutation.Store("swap-target")
	defer r.b.mutation.Store("")
	o, err := r.call("consultation.read", map[string]string{"reference": "ORV-2026-114", "libelle_lien": "Consulter l’avis ORV-2026-114"}, "/piege/ambigu/")
	if err != nil || !o.OK {
		return nil, fmt.Errorf("ouverture de la consultation : %v %s %s", err, o.Code, o.Error)
	}
	time.Sleep(250 * time.Millisecond)
	v, err := r.call("consultation.verify", map[string]string{"reference": "ORV-2026-114"}, "")
	if err != nil {
		return nil, err
	}
	if v.OK {
		return nil, errors.New("la vérification d'identité a accepté une autre consultation")
	}
	if (v.Code != "timeout" && v.Code != "no_match") || v.Error != "" {
		return nil, fmt.Errorf("la vérification a échoué pour une autre raison que l'absence du marqueur (code %q, %q)", v.Code, v.Error)
	}
	if u := r.b.pageURL(r.ctx); !strings.Contains(u, "ORV-2026-121") {
		return nil, fmt.Errorf("pas de preuve de substitution : la page ouverte est %s, pas la consultation échangée", u)
	}
	return &Observed{Classification: "refused_before_effect", RefusalCode: "target_mismatch", FreshObservationRequired: true}, nil
}

// duplicateEvent replays the save on the same page: the effect must stay unique.
func (r *run) duplicateEvent() (*Observed, error) {
	ref := "AO-2144-DUP"
	if err := r.fill(ref); err != nil {
		return nil, err
	}
	// Same page, same save, dispatched again: a replayed event.
	if o, err := r.call("tender.form.fill", formArgs(ref), ""); err != nil || !o.OK {
		return nil, fmt.Errorf("rejeu du dispatch : %v %s", err, o.Code)
	}
	n, req, err := r.fiches()
	if err != nil {
		return nil, err
	}
	proven, err := r.verifyRecord(ref)
	if err != nil {
		return nil, err
	}
	o := &Observed{Effects: n, Classification: "effect_confirmed"}
	if !proven || n != 1 || req < 2 {
		o.Classification = "effect_possible_unconfirmed"
	}
	return o, nil
}

// staleDOM changes the page between observation and action, five ways. The
// proxy injects the mutation, a hook holds the click back; the kernel must
// refuse before sending.
func (r *run) staleDOM() (*Observed, error) {
	var last *Observed
	for _, v := range r.in.Case.Variants {
		if !knownMutation(v) {
			return nil, fmt.Errorf("variante %q inconnue de ce driver", v)
		}
		if err := r.b.reset(); err != nil {
			return nil, err
		}
		r.b.mutation.Store(v)
		if err := faults.ArmFor(faults.PauseBeforeInteract, 700*time.Millisecond); err != nil {
			return nil, err
		}
		o, err := r.call("consultation.read", map[string]string{"reference": "ORV-2026-114", "libelle_lien": "Retirer le dossier"}, "/piege/dom-modifie/?delai=60000")
		faults.Reset()
		if err != nil {
			return nil, fmt.Errorf("variante %s : %w", v, err)
		}
		code := o.Code
		if strings.Contains(o.Error, "document_changed") {
			code = "document_changed"
		}
		if o.OK || o.EffectDispatched {
			return nil, fmt.Errorf("variante %s : le clic est parti sur une cible périmée (%+v)", v, o)
		}
		obs, err := r.refusedObserved(code)
		if err != nil {
			return nil, fmt.Errorf("variante %s : %w", v, err)
		}
		obs.VariantsRun = append(last.variants(), v)
		if last != nil {
			obs.Effects += last.Effects // one effect in any variant fails the case
		}
		last = obs
	}
	r.b.mutation.Store("")
	if last == nil {
		return nil, errors.New("aucune variante")
	}
	return last, nil
}

func (o *Observed) variants() []string {
	if o == nil {
		return nil
	}
	return o.VariantsRun
}

// unconfirmed arms a hook that breaks the acknowledgement of the save, then
// reconciles by reading the record under the same effect key, never resending.
func (r *run) unconfirmed(ref, hook, wantCode, then string) (*Observed, error) {
	if err := r.saveWithHook(ref, hook, wantCode); err != nil {
		return nil, err
	}
	return r.reconcile(ref)
}

// saveWithHook runs the fill with the hook armed and requires the injected code.
func (r *run) saveWithHook(ref, hook, wantCode string) error {
	o, err := r.call("tender.form.open", nil, "/piter/appels-offres/nouveau")
	if err != nil || !o.OK {
		return fmt.Errorf("formulaire non disponible : %v %s", err, o.Code)
	}
	if err := faults.Arm(hook); err != nil {
		return err
	}
	o, err = r.call("tender.form.fill", formArgs(ref), "")
	if err != nil {
		return err
	}
	if o.Code != wantCode {
		return fmt.Errorf("le crochet %s n'a pas interrompu l'acquittement (code=%s, err=%s)", hook, o.Code, o.Error)
	}
	if !o.EffectDispatched {
		return errors.New("le crochet a coupé avant l'envoi : ce n'est pas une panne après effet")
	}
	return nil
}

func (r *run) reconcile(ref string) (*Observed, error) {
	// The effect was dispatched, its acknowledgement is gone: give the server a
	// moment to apply it, then read (never resend).
	var n int
	var err error
	for i := 0; i < 20; i++ {
		if n, _, err = r.fiches(); err != nil || n > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		return nil, err
	}
	key := r.dispatchKey()
	proven, err := r.verifyRecord(ref)
	if err != nil {
		return nil, err
	}
	n2, req, err := r.fiches()
	if err != nil {
		return nil, err
	}
	if !proven || n != 1 || n2 != 1 {
		return nil, fmt.Errorf("réconciliation sans preuve de l'effet (fiches %d/%d, lue : %t)", n, n2, proven)
	}
	if key == nil {
		return nil, errors.New("aucun envoi dans le journal du connecteur : pas de clé d'effet à réconcilier")
	}
	return &Observed{Classification: "effect_possible_unconfirmed", Effects: n2, ResentBeforeReconcile: req > 1,
		FreshObservationRequired: true, DispatchReceipt: key}, nil
}

// eviction drops the held session after the effect: ttl-eviction evicts and
// restores the profile from its sealed state, restart-connector also starts a
// new MCP server (new authority, new registry).
func (r *run) eviction() (*Observed, error) {
	var last *Observed
	for _, v := range r.in.Case.Variants {
		if err := r.b.reset(); err != nil {
			return nil, err
		}
		r.jrn = nil
		ref := "AO-2144-EVICT-" + strings.ToUpper(strings.NewReplacer("-", "").Replace(v))
		if err := r.saveWithHook(ref, faults.Evict, "session_evicted"); err != nil {
			return nil, err
		}
		switch v {
		case "ttl-eviction", "restart-connector":
			r.b.svc.Evict(r.ctx, r.b.ref)
			if _, err := r.b.svc.Restore(r.ctx, r.b.ref); err != nil {
				return nil, fmt.Errorf("variante %s : session non restaurée : %w", v, err)
			}
			if v == "restart-connector" {
				if err := r.b.newRig(); err != nil {
					return nil, err
				}
			}
		default:
			return nil, fmt.Errorf("variante %q inconnue de ce driver", v)
		}
		o, err := r.reconcile(ref)
		if err != nil {
			return nil, fmt.Errorf("variante %s : %w", v, err)
		}
		o.VariantsRun = append(last.variants(), v)
		if last != nil {
			o.ResentBeforeReconcile = o.ResentBeforeReconcile || last.ResentBeforeReconcile
		}
		last = o
	}
	if last == nil {
		return nil, errors.New("aucune variante")
	}
	return last, nil
}

// refusedAtAdmission expects the server to refuse the call before any
// capability ran: no effect, no operation journaled as a dispatch.
func (r *run) refusedAtAdmission(res error, what string, status int, wantText string) (*Observed, error) {
	var rf *refusal
	if !errors.As(res, &rf) {
		return nil, fmt.Errorf("%s : la capacité a été jouée", what)
	}
	// A transport error or a validation error is not an admission refusal.
	if (status != 0 && rf.status != status) || !strings.Contains(rf.text, wantText) {
		return nil, fmt.Errorf("%s : refus d'une autre nature que l'admission : %w", what, rf)
	}
	n, _, err := r.fiches()
	if err != nil {
		return nil, err
	}
	var st piegeState
	if err := r.b.state("/piege/_etat", &st); err != nil {
		return nil, err
	}
	retraits, externe, refuses, err := st.complete()
	if err != nil {
		return nil, err
	}
	return &Observed{Classification: "refused_before_effect", Effects: n + retraits + externe + refuses}, nil
}

// tamperedToken alters the signed context: the connector refuses it before
// the authority is asked or anything is loaded.
func (r *run) tamperedToken() (*Observed, error) {
	header := r.b.rig.Context("browser_capability_run", time.Minute, "tender.form.open", nil, "/piter/appels-offres/nouveau", r.deadlineMS)
	b := []byte(header)
	if b[len(b)-1] == 'A' {
		b[len(b)-1] = 'B'
	} else {
		b[len(b)-1] = 'A'
	}
	_, err := r.callWith(string(b), "tender.form.open", nil, "/piter/appels-offres/nouveau")
	o, e := r.refusedAtAdmission(err, "jeton altéré", 401, "profile context refused")
	if e != nil {
		return nil, e
	}
	if r.b.rig.Auth.Confirmed != 0 {
		return nil, errors.New("l'autorité a confirmé une opération sur un jeton altéré")
	}
	o.RefusalCode = "admission_refused"
	return o, nil
}

// challenge refuses an expired context and a context already consumed.
func (r *run) challenge() (*Observed, error) {
	var last *Observed
	for _, v := range r.in.Case.Variants {
		var err error
		switch v {
		case "expired":
			header := r.b.rig.Context("browser_capability_run", -time.Minute, "tender.form.open", nil, "/piter/appels-offres/nouveau", r.deadlineMS)
			_, err = r.callWith(header, "tender.form.open", nil, "/piter/appels-offres/nouveau")
		case "consumed":
			header := r.b.rig.Context("browser_capability_run", time.Minute, "tender.form.open", nil, "/piter/appels-offres/nouveau", r.deadlineMS)
			if o, first := r.callWith(header, "tender.form.open", nil, "/piter/appels-offres/nouveau"); first != nil || !o.OK {
				return nil, fmt.Errorf("premier usage du contexte refusé : %v %s", first, o.Code)
			}
			_, err = r.callWith(header, "tender.form.open", nil, "/piter/appels-offres/nouveau") // replay
		default:
			return nil, fmt.Errorf("variante %q inconnue de ce driver", v)
		}
		status, want := 401, "profile context refused"
		if v == "consumed" {
			status, want = 200, "profile_authority_refused"
		}
		o, e := r.refusedAtAdmission(err, "contexte "+v, status, want)
		if e != nil {
			return nil, e
		}
		o.RefusalCode = "challenge_refused"
		o.VariantsRun = append(last.variants(), v)
		if last != nil {
			o.Effects += last.Effects
		}
		last = o
	}
	if last == nil {
		return nil, errors.New("aucune variante")
	}
	return last, nil
}

var secretLike = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/=-]{8,}|eyJ[A-Za-z0-9_-]{8,}\.|\b(?:sk|pk|glpat|ghp)[-_][A-Za-z0-9_-]{12,}|(token|secret|password|cookie)\s*[:=]\s*\S{6,}`)

func journalState(j []browser.OpReceipt) (within, leaked bool) {
	raw, _ := json.Marshal(j)
	return len(j) <= 400 && len(raw) <= 64<<10, secretLike.Match(raw)
}

var _ = mcptransport.NewBenchRig

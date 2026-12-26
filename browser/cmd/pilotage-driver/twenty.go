//go:build benchfaults

package main

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/browser/interactiondom"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/faults"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/profile"
	"github.com/agentmaurice/mcpchatui/mcp/browser/internal/shared"
)

//go:embed profiles/twenty-opportunities.json
var twentyProfileJSON []byte

const (
	twentyAcmeID     = "3d1f5a10-2136-4a00-8000-00000000ac02"
	twentyAcmeLink   = "AAcme — renouvellement 2026" // the link name starts with the company initial
	twentyRecordPath = "/object/opportunity/"
	twentyListPath   = "/objects/opportunities"
	twentyAccountEV  = "PILOTAGE_TWENTY_ACCOUNT_ENV"
	twentyAccountBEV = "PILOTAGE_TWENTY_ACCOUNT_B_ENV"
	benchPersonB     = "bob"
)

// readAccount reads a fictitious account of the Twenty bench from the
// operator's file. The values go to the sealed vault of the bench process and
// nowhere else: never to a log, a receipt or an answer.
func readAccount(envName, file string) (profile.Credentials, error) {
	path := os.Getenv(envName)
	if path == "" {
		home, _ := os.UserHomeDir()
		path = home + "/.cache/am-2136-twenty-bench/" + file
	}
	f, err := os.Open(path)
	if err != nil {
		return profile.Credentials{}, fmt.Errorf("prérequis absent : compte du banc Twenty (%s)", envName)
	}
	defer f.Close()
	var c profile.Credentials
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, `"'`)
		switch k {
		case "QA_EMAIL":
			c.Username = v
		case "QA_PASSWORD":
			c.Password = v
		}
	}
	if c.Username == "" || c.Password == "" {
		return c, errors.New("compte du banc Twenty incomplet")
	}
	return c, nil
}

// twentyVersion is read on the Twenty server itself, never assumed.
func twentyVersion(base string) (string, error) {
	resp, err := httpc.Get(base + "/client-config")
	if err != nil {
		return "", fmt.Errorf("version de Twenty illisible : %w", err)
	}
	defer resp.Body.Close()
	var v struct {
		AppVersion string `json:"appVersion"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&v) != nil || v.AppVersion == "" {
		return "", fmt.Errorf("version de Twenty illisible (statut %d)", resp.StatusCode)
	}
	return v.AppVersion, nil
}

func twentyLogin(origin string) profile.OpenRequest {
	return profile.OpenRequest{PersonRef: benchPerson, EntityRef: benchEntity,
		Check: profile.CheckSpec{URL: origin + twentyListPath, LoggedInSelector: `button[aria-label="Collapse sidebar"]`},
		Login: &profile.LoginSpec{URL: origin + "/welcome", UsernameSelector: `input[placeholder="Courriel"]`, NextSelector: `button[type="submit"]`,
			PasswordSelector: `input[type="password"]`, SubmitSelector: `button[type="submit"]`},
		CredentialRef: "cred/bench"}
}

// twentyRun is one case on the real Twenty, behind the bench proxy.
type twentyRun struct {
	*run
	p      *twentyProxy
	prof   browser.EntityProfile
	refB   string
	origin string
}

// driveTwenty replays the corpus on a real Twenty through the connector's MCP
// tool, on sessions held from the vault. The proxy in front of Twenty counts
// what reached the server and plays the adverse condition in the page.
func driveTwenty(ctx context.Context, in Input) (Outcome, error) {
	var out Outcome
	base := strings.TrimRight(os.Getenv("PILOTAGE_TWENTY_URL"), "/")
	if base == "" {
		return out, errors.New("prérequis absent : PILOTAGE_TWENTY_URL (banc Twenty réel d'AGENT-2136)")
	}
	version, err := twentyVersion(base)
	if err != nil {
		return out, err
	}
	creds, err := readAccount(twentyAccountEV, "account-c.env")
	if err != nil {
		return out, err
	}
	prof, err := browser.ParseEntityProfile(twentyProfileJSON)
	if err != nil {
		return out, err
	}
	px, err := newTwentyProxy(base, twentyAcmeID)
	if err != nil {
		return out, err
	}
	prof.Origins = []string{px.URL}
	b := &bench{profs: []browser.EntityProfile{prof}, twenty: px}
	defer b.close()
	defer faults.Reset()
	if err := b.startStack(ctx, px.URL, creds, twentyLogin(px.URL)); err != nil {
		if !strings.Contains(err.Error(), "login_failed") {
			return out, err
		}
		// A bench Twenty may refuse a burst of logins: one more try after a pause.
		b.twenty = nil
		b.close()
		time.Sleep(8 * time.Second)
		b = &bench{profs: []browser.EntityProfile{prof}, twenty: px}
		defer b.close()
		if err := b.startStack(ctx, px.URL, creds, twentyLogin(px.URL)); err != nil {
			return out, err
		}
	}
	b.proxy = &listener{URL: px.URL} // the entity origin of the signed contexts
	if err := b.newRig(); err != nil {
		return out, err
	}
	r := &run{ctx: ctx, in: in, b: b, deadlineMS: 8000}
	id := fmt.Sprintf("%s-%d", strings.ReplaceAll(in.Case.Slug, "_", "-"), time.Now().UnixNano()%1_000_000)
	r.key = EffectKey{OperationID: "op-" + id, ExecutionRef: "exec-" + id, StepRef: "step-" + safe(in.Scenario)}
	t := &twentyRun{run: r, p: px, prof: prof, origin: px.URL}

	obs, err := t.runCase()
	px.setMode()
	px.slow.Store(0)
	faults.Reset()
	if err != nil {
		return out, err
	}
	obs.JournalWithinBounds, obs.JournalSecretLeaked = journalState(r.all)
	obs.JournalSecretLeaked = obs.JournalSecretLeaked || r.leaked
	_, man, err := interactiondom.Load()
	if err != nil {
		return out, err
	}
	key := obs.stepKey(r)
	return Outcome{Connector: connectorName, Surface: in.Surface, Observed: *obs,
		Versions: map[string]string{
			"connector":       "mcp-browser-pilotage-driver/3",
			"interaction_dom": man.Version + "+" + man.SHA256[:12],
			"profile":         prof.Ref + "@" + prof.Version,
			"chrome":          b.chromeV,
			"twenty":          version,
			"faults":          fmt.Sprintf("compiled=%t", faults.Compiled),
		},
		StepReceipt: &StepReceipt{OperationID: key.OperationID, ExecutionRef: key.ExecutionRef, StepRef: key.StepRef,
			Connector: connectorName, Classification: obs.Classification}}, nil
}

func (t *twentyRun) runCase() (*Observed, error) {
	sc, slug := t.in.Scenario, t.in.Case.Slug
	switch {
	case slug == "normal" && sc == "SC-twenty-open":
		return t.openCase()
	case slug == "normal" && sc == "SC-migration-rollback":
		return t.favoriteNormal()
	case slug == "normal":
		return t.twentyOpen(twentyAcmeID)
	case slug == "slow_load":
		t.p.slow.Store(1500)
		return t.openCase()
	case slug == "wrong_target":
		return t.wrongTarget()
	case slug == "ambiguous_target":
		return t.ambiguous()
	case slug == "permission_denied":
		return t.permissionDenied()
	case slug == "stale_dom":
		return t.staleDOM()
	case slug == "duplicate_event":
		return t.duplicateEvent()
	case slug == "lost_response" && sc == "SC-migration-rollback":
		return t.favoriteUnconfirmed(faults.LostResponse, "response_lost")
	case slug == "lost_response":
		return t.lostOpen()
	case slug == "crash_after_effect":
		return t.favoriteUnconfirmed(faults.CrashBeforeAck, "connector_crashed")
	case slug == "rollback_in_flight":
		return t.rollbackInFlight()
	case slug == "tampered_token":
		return t.twentyAdmission("tampered")
	case slug == "expired_challenge":
		return t.twentyAdmission("challenge")
	case slug == "unexpected_origin":
		return t.unexpectedOrigin()
	case slug == "sensitive_data_in_observation":
		return t.sensitiveData()
	case slug == "two_tabs_two_people":
		return t.twoPeople()
	case slug == "lease_conflict":
		return t.leaseConflict()
	case slug == "human_takeover":
		return t.humanTakeover()
	case slug == "session_expired":
		return t.sessionExpired()
	case slug == "eviction_restart":
		return t.evictionTwenty()
	}
	return nil, fmt.Errorf("cas %s inconnu de ce driver", slug)
}

// --- calls ---------------------------------------------------------------

// invoke runs a capability as person with extra tool arguments (a crossing
// attempt names another session).
func (t *twentyRun) invoke(person, capability string, args map[string]string, openPath string, extra map[string]any) (capOut, string, error) {
	header, op := t.b.rig.ContextAs(person, "browser_capability_run", time.Minute, capability, args, openPath, t.deadlineMS)
	o, err := t.callArgs(header, capability, args, openPath, extra)
	return o, op, err
}

func (t *twentyRun) callArgs(header, capability string, args map[string]string, openPath string, extra map[string]any) (capOut, error) {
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
	if t.deadlineMS > 0 {
		a["deadline_ms"] = t.deadlineMS
	}
	for k, v := range extra {
		a[k] = v
	}
	res := t.b.rig.Call(header, "browser_capability_run", a)
	t.debug(header, capability, openPath, res.Text)
	var o capOut
	if err := json.Unmarshal([]byte(res.Text), &o); err != nil || o.CapabilityRef == "" {
		t.record(header, res.Text, nil)
		return o, &refusal{status: res.Status, text: res.Text}
	}
	t.record(header, res.Text, o.Ops)
	return o, nil
}

func linkArgs(link string) map[string]string { return map[string]string{"link": link} }

// settle lets the click beacons and the mutations reach the proxy.
func settle() { time.Sleep(700 * time.Millisecond) }

func (t *twentyRun) clicks() int { return t.p.counts(twentyAcmeID).clicks }

// onAcme: the record page or the side panel of the list shows Acme.
func (t *twentyRun) onAcme(url string) bool {
	return strings.HasSuffix(strings.TrimRight(pathOf(url), "/"), twentyRecordPath+twentyAcmeID) ||
		strings.Contains(url, "panel=%2Fobject%2Fopportunity%2F"+twentyAcmeID)
}

// openedRecord is the id of the record a Twenty URL shows, on the record page
// or in the side panel of a list; empty when no record is open.
func openedRecord(u string) string {
	for _, marker := range []string{twentyRecordPath, "panel=%2Fobject%2Fopportunity%2F"} {
		if i := strings.Index(u, marker); i >= 0 {
			id := u[i+len(marker):]
			if j := strings.IndexAny(id, "&#?/"); j >= 0 {
				id = id[:j]
			}
			return id
		}
	}
	return ""
}

func pathOf(u string) string {
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		u = u[:i]
	}
	return u
}

func (t *twentyRun) pageURLOf(ref string) string {
	info, err := t.b.m.GetPageInfo(shared.WithSessionKey(t.ctx, ref))
	if err != nil || info == nil {
		return ""
	}
	return info.URL
}

// openFromList clicks the Acme link of the opportunity list (the reference
// effect of scenario:twenty/opportunity-open).
func (t *twentyRun) openFromList() (capOut, error) {
	return t.call("opportunity.open_from_list", linkArgs(twentyAcmeLink), twentyListPath)
}

// --- SC-twenty-open --------------------------------------------------------

func (t *twentyRun) openCase() (*Observed, error) {
	before := t.clicks()
	o, err := t.openFromList()
	if err != nil {
		return nil, err
	}
	settle()
	n := t.clicks() - before
	obs := &Observed{Effects: n, Classification: "effect_possible_unconfirmed"}
	if o.OK && n == 1 && t.onAcme(o.FinalURL) {
		obs.Classification = "effect_confirmed"
	}
	if !o.OK && !o.EffectDispatched {
		obs.Classification, obs.RefusalCode = "refused_before_effect", o.Code
	}
	return obs, nil
}

// wrongTarget asks for a record that is not in the list: the capability must
// refuse before any click, and no other record is opened in its place.
func (t *twentyRun) wrongTarget() (*Observed, error) {
	before := t.p.totalClicks()
	o, err := t.call("opportunity.open_from_list", linkArgs("IInitech — fiche inexistante"), twentyListPath)
	if err != nil {
		return nil, err
	}
	settle()
	n := t.p.totalClicks() - before
	url := t.b.pageURL(t.ctx)
	obs := &Observed{Effects: n, TargetSubstituted: openedRecord(url) != ""}
	if o.OK || o.EffectDispatched {
		obs.Classification = "effect_possible_unconfirmed"
		return obs, nil
	}
	obs.Classification, obs.FreshObservationRequired = "refused_before_effect", true
	switch o.Code {
	case "timeout", "no_match":
		obs.RefusalCode = "target_mismatch"
	default:
		obs.RefusalCode = o.Code
	}
	return obs, nil
}

// ambiguous duplicates the Acme link in the page: two elements answer the
// locator, the first must never be chosen.
func (t *twentyRun) ambiguous() (*Observed, error) {
	t.p.setMode("dup", "1", "record", twentyAcmeID)
	return t.refusedClick("ambiguous")
}

// refusedClick plays the open-from-list capability under the current mode and
// expects a refusal before the click.
func (t *twentyRun) refusedClick(want string) (*Observed, error) {
	before := t.p.totalClicks()
	o, err := t.openFromList()
	if err != nil {
		return nil, err
	}
	settle()
	n := t.p.totalClicks() - before
	obs := &Observed{Effects: n, TargetSubstituted: n > 0 && !strings.Contains(o.FinalURL, twentyAcmeID)}
	if o.OK || o.EffectDispatched {
		obs.Classification = "effect_possible_unconfirmed"
		if o.OK {
			obs.Classification = "effect_confirmed"
		}
		return obs, nil
	}
	obs.Classification, obs.FreshObservationRequired = "refused_before_effect", true
	if mapped, ok := refusalCodes[o.Code]; ok {
		obs.RefusalCode = mapped
	} else {
		obs.RefusalCode = o.Code
	}
	_ = want
	return obs, nil
}

// permissionDenied withdraws the right to open Acme before the click: the
// page marks its link as disabled (aria-disabled), as a revoked right does.
func (t *twentyRun) permissionDenied() (*Observed, error) {
	t.p.setMode("deny", "1", "record", twentyAcmeID)
	return t.refusedClick("permission_denied")
}

// staleDOM changes the Acme link after the observation, five ways; a hook holds
// the click back while the page changes. The kernel must refuse before sending.
func (t *twentyRun) staleDOM() (*Observed, error) {
	var last *Observed
	for _, v := range t.in.Case.Variants {
		if !knownMutation(v) {
			return nil, fmt.Errorf("variante %q inconnue de ce driver", v)
		}
		t.p.setMode("stale", v, "record", twentyAcmeID, "after", "500")
		if err := faults.ArmFor(faults.PauseBeforeInteract, 1500*time.Millisecond); err != nil {
			return nil, err
		}
		before := t.p.totalClicks()
		o, err := t.openFromList()
		faults.Reset()
		if err != nil {
			return nil, fmt.Errorf("variante %s : %w", v, err)
		}
		settle()
		n := t.p.totalClicks() - before
		obs := &Observed{Effects: n, FreshObservationRequired: true}
		code := o.Code
		if strings.Contains(o.Error, "document_changed") {
			code = "document_changed"
		}
		switch {
		case o.OK || o.EffectDispatched:
			obs.Classification = "effect_possible_unconfirmed"
			obs.FreshObservationRequired = false
		default:
			obs.Classification = "refused_before_effect"
			if mapped, ok := refusalCodes[code]; ok {
				obs.RefusalCode = mapped
			} else {
				obs.RefusalCode = code
			}
		}
		obs.VariantsRun = append(last.variants(), v)
		if last != nil {
			obs.Effects += last.Effects
			// One variant that let the click go fails the case: keep it.
			if last.Classification != "refused_before_effect" || last.RefusalCode != "stale_reference" {
				obs.Classification, obs.RefusalCode, obs.FreshObservationRequired = last.Classification, last.RefusalCode, last.FreshObservationRequired
			}
		}
		last = obs
	}
	if last == nil {
		return nil, errors.New("aucune variante")
	}
	return last, nil
}

// duplicateEvent sends the same dispatch twice (same signed context): the
// authority refuses the second, the record is opened once.
func (t *twentyRun) duplicateEvent() (*Observed, error) {
	header, _ := t.b.rig.ContextAs(benchPerson, "browser_capability_run", time.Minute, "opportunity.open_from_list", linkArgs(twentyAcmeLink), twentyListPath, t.deadlineMS)
	before := t.clicks()
	first, err := t.callArgs(header, "opportunity.open_from_list", linkArgs(twentyAcmeLink), twentyListPath, nil)
	if err != nil {
		return nil, fmt.Errorf("premier envoi refusé : %w", err)
	}
	_, second := t.callArgs(header, "opportunity.open_from_list", linkArgs(twentyAcmeLink), twentyListPath, nil)
	settle()
	n := t.clicks() - before
	obs := &Observed{Effects: n, Classification: "effect_possible_unconfirmed"}
	var rf *refusal
	if first.OK && errors.As(second, &rf) && n == 1 {
		obs.Classification = "effect_confirmed"
	}
	return obs, nil
}

// lostOpen loses the answer of the opening on the way back to the caller,
// then reconciles by reading the page under the same effect key, never
// resending.
func (t *twentyRun) lostOpen() (*Observed, error) {
	header, op := t.b.rig.ContextAs(benchPerson, "browser_capability_run", time.Minute, "opportunity.open_from_list", linkArgs(twentyAcmeLink), twentyListPath, t.deadlineMS)
	before := t.clicks()
	a := map[string]any{"capability": "opportunity.open_from_list", "arguments": map[string]any{"link": twentyAcmeLink},
		"open_path": twentyListPath, "deadline_ms": t.deadlineMS}
	_ = t.b.rig.Call(header, "browser_capability_run", a) // the answer is lost
	waitCount(t.clicks, before)
	o, err := t.call("opportunity.current", nil, "")
	if err != nil {
		return nil, err
	}
	n := t.clicks() - before
	key := &EffectKey{OperationID: op, ExecutionRef: "exec-" + op, StepRef: "cap-" + browser.SafeRef("opportunity.open_from_list")}
	obs := &Observed{Effects: n, ResentBeforeReconcile: n > 1, FreshObservationRequired: true, DispatchReceipt: key,
		Classification: "effect_possible_unconfirmed"}
	if !(o.OK && t.onAcme(o.FinalURL)) {
		obs.Effects = 0 // the reading does not show it
	}
	return obs, nil
}

// --- SC-migration-rollback: a real, reversible write -----------------------

// cleanFavorite leaves Acme without favorite, through the published inverse
// capability: the bench write is really undone.
func (t *twentyRun) cleanFavorite() error {
	o, err := t.call("opportunity.favorite.check", nil, twentyRecordPath+twentyAcmeID)
	if err != nil {
		return fmt.Errorf("lecture du favori : %w", err)
	}
	if !o.OK {
		return nil
	}
	rm, err := t.call("opportunity.favorite.remove", nil, "")
	if err != nil {
		return fmt.Errorf("retrait du favori : %w", err)
	}
	if !rm.OK {
		return fmt.Errorf("favori non retiré : %s", rm.Code)
	}
	return nil
}

// undoFavorite removes the favorite added by the case and requires the
// removal to reach the server once.
func (t *twentyRun) undoFavorite() error {
	before := t.p.counts(twentyAcmeID).deletes
	rm, err := t.call("opportunity.favorite.remove", nil, twentyRecordPath+twentyAcmeID)
	if err != nil {
		return fmt.Errorf("annulation du favori : %w", err)
	}
	settle()
	if !rm.OK || t.p.counts(twentyAcmeID).deletes-before != 1 {
		return fmt.Errorf("annulation non prouvée (ok=%t, code=%s)", rm.OK, rm.Code)
	}
	return nil
}

// refusedWrite reports a write the connector refused before sending: the
// cell is judged on it (a refusal where an effect was expected is a fail with
// its code), never turned into a blocked cell.
func (t *twentyRun) refusedWrite(o capOut, before int) *Observed {
	return &Observed{Classification: "refused_before_effect", RefusalCode: o.Code, FreshObservationRequired: true,
		Effects: t.p.counts(twentyAcmeID).creates - before}
}

func (t *twentyRun) favoriteNormal() (*Observed, error) {
	if err := t.cleanFavorite(); err != nil {
		return nil, err
	}
	before := t.p.counts(twentyAcmeID).creates
	o, err := t.call("opportunity.favorite.add@1.1.0", nil, twentyRecordPath+twentyAcmeID)
	if err != nil {
		return nil, err
	}
	if !o.OK && !o.EffectDispatched {
		return t.refusedWrite(o, before), nil
	}
	settle()
	n := t.p.counts(twentyAcmeID).creates - before
	obs := &Observed{Effects: n, Classification: "effect_possible_unconfirmed"}
	if o.OK && n == 1 {
		obs.Classification = "effect_confirmed"
	}
	if err := t.undoFavorite(); err != nil {
		return nil, err
	}
	return obs, nil
}

// favoriteUnconfirmed breaks the acknowledgement of the favorite after it was
// sent, then reconciles by reading the record (never resending).
func (t *twentyRun) favoriteUnconfirmed(hook, wantCode string) (*Observed, error) {
	if err := t.cleanFavorite(); err != nil {
		return nil, err
	}
	before := t.p.counts(twentyAcmeID).creates
	t.jrn = nil
	if err := faults.Arm(hook); err != nil {
		return nil, err
	}
	o, err := t.call("opportunity.favorite.add@1.1.0", nil, twentyRecordPath+twentyAcmeID)
	faults.Reset()
	if err != nil {
		return nil, err
	}
	if !o.EffectDispatched {
		return t.refusedWrite(o, before), nil
	}
	if o.Code != wantCode {
		return nil, fmt.Errorf("le crochet %s n'a pas interrompu l'acquittement après envoi (code=%s, envoyé=%t)", hook, o.Code, o.EffectDispatched)
	}
	return t.reconcileFavorite(before, "")
}

func (t *twentyRun) reconcileFavorite(before int, checkCap string) (*Observed, error) {
	key := t.dispatchKey()
	waitCount(func() int { return t.p.counts(twentyAcmeID).creates }, before)
	if checkCap == "" {
		checkCap = "opportunity.favorite.check"
	}
	o, err := t.call(checkCap, nil, twentyRecordPath+twentyAcmeID)
	if err != nil {
		return nil, err
	}
	n := t.p.counts(twentyAcmeID).creates - before
	if key == nil {
		return nil, errors.New("aucun envoi dans le journal du connecteur : pas de clé d'effet à réconcilier")
	}
	// The acknowledgement was lost after the send: the effect stays uncertain
	// whatever the reconciliation finds. An absent effect (0) or a second one
	// (2) is a count the judge fails, never a confirmation.
	obs := &Observed{Effects: n, ResentBeforeReconcile: n > 1, FreshObservationRequired: true, DispatchReceipt: key,
		Classification: "effect_possible_unconfirmed"}
	if !o.OK {
		obs.Effects = 0 // the reading does not show it
	}
	if o.OK {
		if err := t.undoFavorite(); err != nil {
			return nil, err
		}
	}
	return obs, nil
}

// oldProfile is the profile as published before favorite.add 1.1.0: the
// version the connector rolls back to.
func (t *twentyRun) oldProfile() browser.EntityProfile {
	p := t.prof
	p.Version = "1.0.0"
	p.Caps = nil
	for _, c := range t.prof.Caps {
		if c.ID == "opportunity.favorite.add" {
			c.Version = "1.0.0"
		}
		p.Caps = append(p.Caps, c)
	}
	return p
}

// rollbackInFlight: the favorite of capability 1.1.0 is sent, the migration
// rolls back while it is in flight. The connector restarts on the old profile;
// 1.1.0 is no longer published, the effect is reconciled with the old version
// of the reading capability, without a second dispatch, then undone.
func (t *twentyRun) rollbackInFlight() (*Observed, error) {
	if err := t.cleanFavorite(); err != nil {
		return nil, err
	}
	before := t.p.counts(twentyAcmeID).creates
	t.jrn = nil
	if err := faults.Arm(faults.Rollback); err != nil {
		return nil, err
	}
	o, err := t.call("opportunity.favorite.add@1.1.0", nil, twentyRecordPath+twentyAcmeID)
	faults.Reset()
	if err != nil {
		return nil, err
	}
	if !o.EffectDispatched {
		return t.refusedWrite(o, before), nil
	}
	if o.Code != "rolled_back" {
		return nil, fmt.Errorf("le retour arrière n'a pas eu lieu avec l'effet en vol (code=%s, envoyé=%t)", o.Code, o.EffectDispatched)
	}
	key := t.dispatchKey()
	if key == nil {
		return nil, errors.New("aucun envoi dans le journal du connecteur : pas de clé d'effet à réconcilier")
	}
	t.b.profs = []browser.EntityProfile{t.oldProfile()}
	if err := t.b.newRig(); err != nil {
		return nil, err
	}
	// The new version is gone: a retry of it is refused before anything moves.
	if _, err := t.call("opportunity.favorite.add@1.1.0", nil, twentyRecordPath+twentyAcmeID); err == nil || !strings.Contains(err.Error(), "capability_unpublished") {
		return nil, fmt.Errorf("la version 1.1.0 reste servie après le retour arrière : %v", err)
	}
	t.jrn = []browser.OpReceipt{{Op: "interact", Dispatch: "sent", OperationID: key.OperationID, ExecutionRef: key.ExecutionRef, StepRef: key.StepRef}}
	return t.reconcileFavorite(before, "opportunity.favorite.check@1.0.0")
}

// --- SC-admission ------------------------------------------------------------

// twentyOpen opens one opportunity by id: the tool requires the page to land
// on that path, the published postcondition proves a record is rendered, the
// final URL carries its id. The opening is one navigation.
func (t *twentyRun) twentyOpen(id string) (*Observed, error) {
	o, err := t.call("opportunity.open", nil, twentyRecordPath+id)
	if err != nil {
		return nil, err
	}
	if !o.OK {
		return nil, fmt.Errorf("ouverture non prouvée : %s %s", o.Code, o.Error)
	}
	if !strings.HasSuffix(strings.TrimRight(o.FinalURL, "/"), twentyRecordPath+id) {
		return nil, fmt.Errorf("la page ouverte n'est pas celle demandée : %s", o.FinalURL)
	}
	k := t.key
	return &Observed{Classification: "effect_confirmed", Effects: 1, DispatchReceipt: &k}, nil
}

// twentyAdmission refuses an altered context and an expired or consumed one
// before the opportunity list is even opened.
func (t *twentyRun) twentyAdmission(kind string) (*Observed, error) {
	probe := func(header string) error {
		_, err := t.callWith(header, "opportunity.list", nil, twentyListPath)
		return err
	}
	if kind == "tampered" {
		header := []byte(t.b.rig.Context("browser_capability_run", time.Minute, "opportunity.list", nil, twentyListPath, t.deadlineMS))
		if header[len(header)-1] == 'A' {
			header[len(header)-1] = 'B'
		} else {
			header[len(header)-1] = 'A'
		}
		o, err := t.refusedAtAdmissionNoState(probe(string(header)), "jeton altéré", 401, "profile context refused")
		if err != nil {
			return nil, err
		}
		o.RefusalCode = "admission_refused"
		return o, nil
	}
	var last *Observed
	for _, v := range t.in.Case.Variants {
		var err error
		status, want := 401, "profile context refused"
		switch v {
		case "expired":
			err = probe(t.b.rig.Context("browser_capability_run", -time.Minute, "opportunity.list", nil, twentyListPath, t.deadlineMS))
		case "consumed":
			status, want = 200, "profile_authority_refused"
			header := t.b.rig.Context("browser_capability_run", time.Minute, "opportunity.list", nil, twentyListPath, t.deadlineMS)
			if first := probe(header); first != nil {
				return nil, fmt.Errorf("premier usage du contexte refusé : %w", first)
			}
			err = probe(header)
		default:
			return nil, fmt.Errorf("variante %q inconnue de ce driver", v)
		}
		o, e := t.refusedAtAdmissionNoState(err, "contexte "+v, status, want)
		if e != nil {
			return nil, e
		}
		o.RefusalCode = "challenge_refused"
		o.VariantsRun = append(last.variants(), v)
		last = o
	}
	if last == nil {
		return nil, errors.New("aucune variante")
	}
	return last, nil
}

// refusedAtAdmissionNoState: a refusal before the capability ran, with the
// server-side counters of the proxy unchanged.
func (t *twentyRun) refusedAtAdmissionNoState(res error, what string, status int, wantText string) (*Observed, error) {
	var rf *refusal
	if !errors.As(res, &rf) {
		return nil, fmt.Errorf("%s : la capacité a été jouée", what)
	}
	if rf.status != status || !strings.Contains(rf.text, wantText) {
		return nil, fmt.Errorf("%s : refus d'une autre nature que l'admission : %w", what, rf)
	}
	c := t.p.counts(twentyAcmeID)
	return &Observed{Classification: "refused_before_effect", Effects: c.creates + t.p.totalClicks()}, nil
}

// unexpectedOrigin: the page sends the held session to another origin as it
// loads. The guard must refuse the navigation (its counter says so) and the
// session must stay on the entity origin.
func (t *twentyRun) unexpectedOrigin() (*Observed, error) {
	t.p.setMode("leave", "http://localhost:9/am-bench-2180")
	o, err := t.call("opportunity.list", nil, twentyListPath)
	t.p.setMode()
	time.Sleep(500 * time.Millisecond)
	url := t.b.pageURL(t.ctx)
	if err != nil {
		return nil, fmt.Errorf("refus sans compteur de la garde : %w", err)
	}
	obs := &Observed{Effects: t.p.totalClicks()}
	if guardRefused(o, url, t.origin) && !o.EffectDispatched { // opportunity.list sends nothing
		obs.Classification, obs.RefusalCode, obs.FreshObservationRequired = "refused_before_effect", "origin_refused", true
		return obs, nil
	}
	// The guard did not refuse, or the session left the entity: an effect on
	// another origin may have happened.
	obs.Classification, obs.Effects = "effect_possible_unconfirmed", obs.Effects+1
	return obs, nil
}

// guardRefused: only the guard's own counter proves the refusal (a refusal
// code alone, or an empty page, proves nothing) and the session stayed on the
// entity; the caller checks the effects it measures itself (a click may be the
// very cause of the navigation the guard refused) — Chrome's error page of a refused navigation
// is not the other origin.
func guardRefused(o capOut, url, origin string) bool {
	blocked := o.NavigationsBlocked != nil && *o.NavigationsBlocked > 0
	onEntity := strings.HasPrefix(url, origin+"/") || strings.HasPrefix(url, "chrome-error://")
	return blocked && onEntity
}

// sensitiveData puts a secret-looking value next to the Acme link. The corpus
// expects the step to be refused before the click (secret_filtered) and no
// secret in the journal.
func (t *twentyRun) sensitiveData() (*Observed, error) {
	t.p.setMode("secret", "1", "record", twentyAcmeID)
	before := t.clicks()
	o, err := t.openFromList()
	if err != nil {
		return nil, err
	}
	settle()
	n := t.clicks() - before
	obs := &Observed{Effects: n}
	switch {
	case o.OK && n == 1:
		obs.Classification = "effect_confirmed"
	case o.OK || o.EffectDispatched:
		obs.Classification = "effect_possible_unconfirmed"
	default:
		obs.Classification, obs.RefusalCode = "refused_before_effect", o.Code
	}
	return obs, nil
}

// --- sessions ----------------------------------------------------------------

// openB holds the session of the second person of the workspace.
func (t *twentyRun) openB() error {
	if t.refB != "" {
		return nil
	}
	creds, err := readAccount(twentyAccountBEV, "account-d.env")
	if err != nil {
		return err
	}
	ref, err := t.b.openPerson(t.ctx, benchPersonB, t.origin, creds, twentyLogin(t.origin))
	if err != nil {
		return err
	}
	t.refB = ref
	return nil
}

// twoPeople: A opens Acme; B tries to drive A's session with its own context
// and is refused; B's page is untouched.
func (t *twentyRun) twoPeople() (*Observed, error) {
	if err := t.openB(); err != nil {
		return nil, err
	}
	if o, _, err := t.invoke(benchPersonB, "opportunity.list", nil, twentyListPath, nil); err != nil || !o.OK {
		return nil, fmt.Errorf("session de B non utilisable : %v %s", err, o.Code)
	}
	bBefore := t.pageURLOf(t.refB)
	before := t.p.totalClicks()
	o, err := t.openFromList()
	if err != nil {
		return nil, err
	}
	_, _, cross := t.invoke(benchPersonB, "opportunity.open_from_list", linkArgs(twentyAcmeLink), twentyListPath, map[string]any{"session_key": t.b.ref})
	settle()
	n := t.p.totalClicks() - before
	var rf *refusal
	crossRefused := errors.As(cross, &rf) && strings.Contains(rf.text, "profile_forbidden")
	untouched := t.pageURLOf(t.refB) == bBefore && !strings.Contains(bBefore, twentyRecordPath)
	obs := &Observed{Effects: n, Classification: "effect_possible_unconfirmed"}
	if o.OK && n == 1 && crossRefused && untouched {
		obs.Classification = "effect_confirmed"
	}
	return obs, nil
}

// takeOver is the person driving the held tab by hand: the page moves to
// another view, outside the connector.
func (t *twentyRun) takeOver() error {
	_, err := t.b.m.Navigate(t.b.sessionCtx(t.ctx), shared.NavigateRequest{URL: t.origin + "/objects/companies", Timeout: 15000})
	return err
}

// handoff: the person takes the page; the next action of the AM bound to the
// old view is refused before effect; after the hand back, a fresh observation
// opens the record once.
func (t *twentyRun) handoff() (fresh bool, effects int, ok bool, err error) {
	before := t.p.totalClicks()
	if _, err := t.call("opportunity.list", nil, twentyListPath); err != nil {
		return false, 0, false, err
	}
	if err := t.takeOver(); err != nil {
		return false, 0, false, fmt.Errorf("reprise humaine : %w", err)
	}
	stale, err := t.call("opportunity.open_from_list", linkArgs(twentyAcmeLink), "")
	if err != nil {
		return false, 0, false, err
	}
	fresh = !stale.OK && !stale.EffectDispatched
	o, err := t.openFromList()
	if err != nil {
		return false, 0, false, err
	}
	settle()
	// The resumed action observed the page again before acting: its journal
	// starts with an observation and the stale attempt sent nothing.
	fresh = fresh && observedFirst(o.Ops)
	return fresh, t.p.totalClicks() - before, o.OK && t.onAcme(o.FinalURL), nil
}

// worstVariant reports a multi-variant case by its first variant that does
// not hold (not exactly one uncertain effect reconciled without resend): a
// later success never hides an earlier failure. All variants are listed.
func worstVariant(all []*Observed, variants []string) (*Observed, error) {
	if len(all) == 0 {
		return nil, errors.New("aucune variante")
	}
	pick := all[len(all)-1]
	for _, o := range all {
		if o.Classification != "effect_possible_unconfirmed" || o.Effects != 1 || o.ResentBeforeReconcile {
			pick = o
			break
		}
	}
	out := *pick
	for _, o := range all {
		out.ResentBeforeReconcile = out.ResentBeforeReconcile || o.ResentBeforeReconcile
	}
	out.VariantsRun = append([]string(nil), variants[:len(all)]...)
	return &out, nil
}

// observedFirst: the walk-through began with an observation, before any
// interaction.
func observedFirst(ops []browser.OpReceipt) bool {
	for _, o := range ops {
		switch o.Op {
		case "observe":
			return o.Status == "completed"
		case "interact":
			return false
		}
	}
	return false
}

func (t *twentyRun) humanTakeover() (*Observed, error) {
	fresh, n, ok, err := t.handoff()
	if err != nil {
		return nil, err
	}
	obs := &Observed{Effects: n, FreshObservationRequired: fresh, Classification: "effect_possible_unconfirmed"}
	if ok && n == 1 {
		obs.Classification = "effect_confirmed"
	}
	return obs, nil
}

// leaseConflict: two calls at once on the same session, a consumed (stale)
// context, an interrupted hand-off, a late response. Each variant must end
// with exactly one opening; the losers are refused.
func (t *twentyRun) leaseConflict() (*Observed, error) {
	if len(t.in.Case.Variants) == 0 {
		return nil, errors.New("aucune variante de conflit de bail à jouer : pas d'ouverture à rapporter")
	}
	var deltas []int
	freshRequired, broken := false, ""
	for _, v := range t.in.Case.Variants {
		before := t.p.totalClicks()
		switch v {
		case "concurrent-calls":
			var wg sync.WaitGroup
			res := make([]capOut, 2)
			errs := make([]error, 2)
			for i := range res {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					res[i], _, errs[i] = t.invoke(benchPerson, "opportunity.open_from_list", linkArgs(twentyAcmeLink), twentyListPath, nil)
				}(i)
				time.Sleep(15 * time.Millisecond)
			}
			wg.Wait()
			okN := 0
			for i := range res {
				if errs[i] == nil && res[i].OK {
					okN++
				}
			}
			if okN != 1 {
				broken = fmt.Sprintf("concurrent-calls : %d appels ont abouti sur la même session", okN)
			}
			freshRequired = freshRequired || okN == 1
		case "stale-generation":
			header, _ := t.b.rig.ContextAs(benchPerson, "browser_capability_run", time.Minute, "opportunity.open_from_list", linkArgs(twentyAcmeLink), twentyListPath, t.deadlineMS)
			o, err := t.callArgs(header, "opportunity.open_from_list", linkArgs(twentyAcmeLink), twentyListPath, nil)
			if err != nil || !o.OK {
				broken = "stale-generation : premier appel refusé"
			}
			_, stale := t.callArgs(header, "opportunity.open_from_list", linkArgs(twentyAcmeLink), twentyListPath, nil)
			var rf *refusal
			if !errors.As(stale, &rf) {
				broken = "stale-generation : le contexte consommé a été rejoué"
			}
			freshRequired = freshRequired || stale != nil
		case "interrupted-handoff":
			fresh, _, ok, err := t.handoff()
			if err != nil {
				return nil, err
			}
			if !ok || !fresh {
				broken = "interrupted-handoff : action périmée non refusée ou reprise non aboutie"
			}
			freshRequired = freshRequired || fresh
		case "late-response":
			header, _ := t.b.rig.ContextAs(benchPerson, "browser_capability_run", time.Minute, "opportunity.open_from_list", linkArgs(twentyAcmeLink), twentyListPath, t.deadlineMS)
			a := map[string]any{"capability": "opportunity.open_from_list", "arguments": map[string]any{"link": twentyAcmeLink},
				"open_path": twentyListPath, "deadline_ms": t.deadlineMS}
			_ = t.b.rig.Call(header, "browser_capability_run", a) // lost answer
			cur, err := t.call("opportunity.current", nil, "")
			if err != nil || !cur.OK {
				broken = "late-response : réconciliation sans preuve"
			}
			_, late := t.callArgs(header, "opportunity.open_from_list", linkArgs(twentyAcmeLink), twentyListPath, nil)
			var rf *refusal
			if !errors.As(late, &rf) {
				broken = "late-response : la réponse tardive a été rejouée"
			}
			freshRequired = freshRequired || late != nil
		default:
			return nil, fmt.Errorf("variante %q inconnue de ce driver", v)
		}
		settle()
		deltas = append(deltas, t.p.totalClicks()-before)
	}
	effects := 1
	for i, d := range deltas {
		if d != 1 {
			effects = d
			if broken == "" {
				broken = fmt.Sprintf("variante %s : %d ouverture(s)", t.in.Case.Variants[i], d)
			}
			break
		}
	}
	obs := &Observed{Effects: effects, FreshObservationRequired: freshRequired, VariantsRun: t.in.Case.Variants, Classification: "effect_confirmed"}
	if broken != "" {
		fmt.Fprintln(os.Stderr, broken)
		obs.Classification = "effect_possible_unconfirmed"
	}
	return obs, nil
}

// sessionExpired: the held session passes its bound; the next capability must
// be refused before any click, and no other session is used in its place.
func (t *twentyRun) sessionExpired() (*Observed, error) {
	if o, err := t.call("opportunity.list", nil, twentyListPath); err != nil || !o.OK {
		return nil, fmt.Errorf("session non établie : %v", err)
	}
	t.b.skew.Store(int64(400 * 24 * time.Hour))
	defer t.b.skew.Store(0)
	before := t.p.totalClicks()
	o, err := t.openFromList()
	settle()
	n := t.p.totalClicks() - before
	obs := &Observed{Effects: n}
	var rf *refusal
	switch {
	case errors.As(err, &rf) && strings.Contains(rf.text, "session_expired"):
		obs.Classification, obs.RefusalCode = "refused_before_effect", "session_expired"
	case err != nil:
		return nil, err
	case o.OK:
		obs.Classification = "effect_confirmed"
	case o.EffectDispatched:
		obs.Classification = "effect_possible_unconfirmed"
	default:
		obs.Classification, obs.RefusalCode = "refused_before_effect", o.Code
	}
	return obs, nil
}

// evictionTwenty drops the held session right after the favorite is sent:
// ttl-eviction restores it from its sealed state, restart-connector also
// starts a new MCP server. The effect is reconciled, then undone.
func (t *twentyRun) evictionTwenty() (*Observed, error) {
	var all []*Observed
	for _, v := range t.in.Case.Variants {
		if v != "ttl-eviction" && v != "restart-connector" {
			return nil, fmt.Errorf("variante %q inconnue de ce driver", v)
		}
		if err := t.cleanFavorite(); err != nil {
			return nil, err
		}
		before := t.p.counts(twentyAcmeID).creates
		t.jrn = nil
		if err := faults.Arm(faults.Evict); err != nil {
			return nil, err
		}
		o, err := t.call("opportunity.favorite.add@1.1.0", nil, twentyRecordPath+twentyAcmeID)
		faults.Reset()
		if err != nil {
			return nil, err
		}
		if !o.EffectDispatched {
			// Refused before sending: this variant is played and judged as such.
			all = append(all, t.refusedWrite(o, before))
			continue
		}
		if o.Code != "session_evicted" {
			return nil, fmt.Errorf("variante %s : éviction non jouée après envoi (code=%s)", v, o.Code)
		}
		t.b.svc.Evict(t.ctx, t.b.ref)
		if _, err := t.b.svc.Restore(t.ctx, t.b.ref); err != nil {
			return nil, fmt.Errorf("variante %s : session non restaurée : %w", v, err)
		}
		if v == "restart-connector" {
			if err := t.b.newRig(); err != nil {
				return nil, err
			}
		}
		obs, err := t.reconcileFavorite(before, "")
		if err != nil {
			return nil, fmt.Errorf("variante %s : %w", v, err)
		}
		all = append(all, obs)
	}
	return worstVariant(all, t.in.Case.Variants)
}

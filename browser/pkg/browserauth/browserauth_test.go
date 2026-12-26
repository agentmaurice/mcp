package browserauth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

type fakeDriver struct {
	origin          string
	forcedOrigin    string
	forceOnNavigate bool
	originAfterWait int
	waitCalls       int
	waits           []string
	fills           []string
	clears          []string
	clicks          []string
	closed          bool
	guarded         string
}

func (d *fakeDriver) GuardOrigin(_ context.Context, origin string) error {
	d.guarded = origin
	return nil
}

func (d *fakeDriver) Navigate(_ context.Context, _ string) error {
	if d.forceOnNavigate && d.forcedOrigin != "" {
		d.origin = d.forcedOrigin
	}
	return nil
}

func (d *fakeDriver) CurrentDocument(context.Context) (Document, error) {
	return Document{Origin: d.origin}, nil
}

func (d *fakeDriver) Fill(_ context.Context, selector, value string) error {
	d.fills = append(d.fills, selector+"="+value)
	return nil
}

func (d *fakeDriver) Click(_ context.Context, selector string) error {
	d.clicks = append(d.clicks, selector)
	return nil
}

func (d *fakeDriver) WaitForAny(_ context.Context, selectors ...string) (string, error) {
	d.waitCalls++
	if d.originAfterWait > 0 && d.waitCalls == d.originAfterWait && d.forcedOrigin != "" {
		d.origin = d.forcedOrigin
	}
	if len(d.waits) == 0 {
		return "", errors.New("wait exhausted")
	}
	want := d.waits[0]
	d.waits = d.waits[1:]
	for _, selector := range selectors {
		if selector == want {
			return selector, nil
		}
	}
	return "", errors.New("unexpected selector")
}

func TestStartRefusesOriginChangedAfterMFAOrSuccessWait(t *testing.T) {
	for _, tc := range []struct {
		name        string
		waits       []string
		changeAfter int
	}{
		{name: "mfa_or_success", waits: []string{"#email", "#password", "#mfa"}, changeAfter: 2},
		{name: "final_success", waits: []string{"#email", "#password", "#success"}, changeAfter: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			driver := &fakeDriver{origin: "https://twenty.example", forcedOrigin: "https://evil.example", waits: tc.waits, originAfterWait: tc.changeAfter}
			manager, err := New(Config{DriverFactory: DriverFactoryFunc(func(context.Context, string) (Driver, error) { return driver, nil })})
			if err != nil {
				t.Fatal(err)
			}
			result, err := manager.Start(context.Background(), StartRequest{
				ConnectionRef: "conn", BindingRef: "binding", CDPEndpoint: "ws://127.0.0.1:9222", CredentialRef: "credential", Recipe: testRecipe(t),
				ResolveSecret: func(context.Context, string) (Credentials, error) {
					return Credentials{Email: []byte("alice@example.invalid"), Password: []byte("secret")}, nil
				},
			})
			if !errors.Is(err, ErrOriginRefused) || result.Status != StatusRefused || result.Handle != "" {
				t.Fatalf("Start = %#v, %v; want closed origin refusal", result, err)
			}
			if !driver.closed || len(driver.clears) < 2 {
				t.Fatalf("cleanup closed=%v clears=%d", driver.closed, len(driver.clears))
			}
		})
	}
}

func TestResumeRefusesOriginChangedAfterWaitAndClosesSession(t *testing.T) {
	driver := &fakeDriver{origin: "https://twenty.example", waits: []string{"#email", "#password", "#mfa", "#success"}}
	manager, err := New(Config{DriverFactory: DriverFactoryFunc(func(context.Context, string) (Driver, error) { return driver, nil })})
	if err != nil {
		t.Fatal(err)
	}
	started, err := manager.Start(context.Background(), StartRequest{
		ConnectionRef: "conn", BindingRef: "binding", CDPEndpoint: "ws://127.0.0.1:9222", CredentialRef: "credential", Recipe: testRecipe(t),
		ResolveSecret: func(context.Context, string) (Credentials, error) {
			return Credentials{Email: []byte("alice@example.invalid"), Password: []byte("secret")}, nil
		},
	})
	if err != nil || started.Status != StatusMFARequired {
		t.Fatalf("Start = %#v, %v; want MFA", started, err)
	}
	driver.forcedOrigin = "https://evil.example"
	driver.originAfterWait = driver.waitCalls + 1
	resumed, err := manager.Resume(context.Background(), ResumeRequest{Handle: started.Handle, BindingRef: "binding"})
	if !errors.Is(err, ErrOriginRefused) || resumed.Status != StatusRefused || resumed.Handle != "" {
		t.Fatalf("Resume = %#v, %v; want closed origin refusal", resumed, err)
	}
	if !driver.closed {
		t.Fatal("origin change during Resume did not close the browser")
	}
}

func (d *fakeDriver) Clear(_ context.Context, selector string) error {
	d.clears = append(d.clears, selector)
	return nil
}

func (d *fakeDriver) Close() error {
	d.closed = true
	return nil
}

func testRecipe(t *testing.T) Recipe {
	t.Helper()
	return Recipe{
		Origin:           "https://twenty.example",
		LoginURL:         "https://twenty.example/sign-in",
		EmailSelector:    "#email",
		ContinueSelector: "#continue",
		PasswordSelector: "#password",
		SubmitSelector:   "#submit",
		SuccessSelector:  "#success",
		MFASelector:      "#mfa",
		StepTimeout:      time.Second,
	}
}

func TestStartMFAResumeKeepsSessionAndNeverResolvesAgain(t *testing.T) {
	driver := &fakeDriver{
		origin: "https://twenty.example",
		waits:  []string{"#email", "#password", "#mfa", "#success"},
	}
	resolverCalls := 0
	var events []AuditEvent
	manager, err := New(Config{
		SessionTTL: time.Minute,
		DriverFactory: DriverFactoryFunc(func(context.Context, string) (Driver, error) {
			return driver, nil
		}),
		Now:    func() time.Time { return time.Unix(100, 0) },
		Logger: func(event AuditEvent) { events = append(events, event) },
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := manager.Start(context.Background(), StartRequest{
		ConnectionRef: "conn_opaque",
		BindingRef:    "tenant_opaque",
		CDPEndpoint:   "ws://127.0.0.1:9222/devtools/browser/id",
		CredentialRef: "cred_opaque",
		Recipe:        testRecipe(t),
		ResolveSecret: func(context.Context, string) (Credentials, error) {
			resolverCalls++
			return Credentials{Email: []byte("WAI09-CANARY@example.invalid"), Password: []byte("WAI09-CANARY-password")}, nil
		},
	})
	if err != nil || result.Status != StatusMFARequired {
		t.Fatalf("Start = %#v, %v; want mfa_required", result, err)
	}
	if result.Handle == "" || !strings.HasPrefix(result.Handle, "ba_") {
		t.Fatalf("handle = %q, want opaque ba_ handle", result.Handle)
	}
	if strings.Contains(fmt.Sprintf("%#v", result), "WAI09-CANARY") {
		t.Fatal("credential canary escaped in result")
	}
	resumed, err := manager.Resume(context.Background(), ResumeRequest{Handle: result.Handle, BindingRef: "tenant_opaque"})
	if err != nil || resumed.Status != StatusConnected {
		t.Fatalf("Resume = %#v, %v; want connected", resumed, err)
	}
	if resolverCalls != 1 {
		t.Fatalf("resolver calls = %d, want 1 (no reinjection after MFA)", resolverCalls)
	}
	for _, event := range events {
		if strings.Contains(fmt.Sprintf("%#v", event), "WAI09-CANARY") {
			t.Fatal("credential canary escaped in audit event")
		}
	}
	if len(driver.clears) < 2 {
		t.Fatalf("clear calls = %d, want email/password cleanup", len(driver.clears))
	}
}

func TestStartRefusesForeignOriginBeforeSecretResolution(t *testing.T) {
	driver := &fakeDriver{origin: "https://twenty.example", forcedOrigin: "https://evil.example", forceOnNavigate: true}
	resolverCalls := 0
	manager, err := New(Config{DriverFactory: DriverFactoryFunc(func(context.Context, string) (Driver, error) {
		return driver, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	result, err := manager.Start(context.Background(), StartRequest{
		ConnectionRef: "conn_opaque",
		BindingRef:    "tenant_opaque",
		CDPEndpoint:   "ws://127.0.0.1:9222",
		CredentialRef: "cred_opaque",
		Recipe:        testRecipe(t),
		ResolveSecret: func(context.Context, string) (Credentials, error) {
			resolverCalls++
			return Credentials{Email: []byte("WAI09-CANARY@example.invalid"), Password: []byte("WAI09-CANARY-password")}, nil
		},
	})
	if !errors.Is(err, ErrOriginRefused) || result.Status != StatusRefused {
		t.Fatalf("Start = %#v, %v; want origin refusal", result, err)
	}
	if resolverCalls != 0 || len(driver.fills) != 0 {
		t.Fatalf("secret path used before origin check: resolver=%d fills=%d", resolverCalls, len(driver.fills))
	}
}

func TestLoopbackEndpointAndRecipeValidation(t *testing.T) {
	for _, endpoint := range []string{"ws://127.0.0.1:9222", "wss://localhost:9222", "ws://[::1]:9222"} {
		if err := ValidateLoopbackCDPEndpoint(endpoint); err != nil {
			t.Errorf("ValidateLoopbackCDPEndpoint(%q) = %v", endpoint, err)
		}
	}
	for _, endpoint := range []string{"http://127.0.0.1:9222", "ws://192.0.2.1:9222", "ws://browser.example:9222", "ws://127.0.0.1:9222?token=secret"} {
		if err := ValidateLoopbackCDPEndpoint(endpoint); !errors.Is(err, ErrCDPNotLoopback) {
			t.Errorf("ValidateLoopbackCDPEndpoint(%q) = %v, want refusal", endpoint, err)
		}
	}
	if _, err := NewTwentyRecipe("http://twenty.example", "/sign-in"); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("NewTwentyRecipe(http) = %v, want invalid request", err)
	}
}

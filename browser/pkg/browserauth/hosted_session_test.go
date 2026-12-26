package browserauth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type hostedSessionTestLogin struct {
	loginResult  Result
	resumeResult Result
	loginCalls   int
	resumeCalls  int
	closeCalls   int
	resolve      func(context.Context) (Credential, error)
}

func (s *hostedSessionTestLogin) Login(_ context.Context, resolve func(context.Context) (Credential, error)) (Result, error) {
	s.loginCalls++
	s.resolve = resolve
	if _, err := resolve(context.Background()); err != nil {
		return Result{Status: StatusRefused}, err
	}
	return s.loginResult, nil
}

func (s *hostedSessionTestLogin) Resume(context.Context, string) (Result, error) {
	s.resumeCalls++
	return s.resumeResult, nil
}

func (s *hostedSessionTestLogin) Close() error {
	s.closeCalls++
	return nil
}

func testHostedSessionRecipe(t *testing.T) Recipe {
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
	}
}

func testHostedProfile(t *testing.T) string {
	t.Helper()
	profile := filepath.Join(t.TempDir(), "profile")
	if err := os.Mkdir(profile, 0700); err != nil {
		t.Fatal(err)
	}
	return profile
}

func testHostedBrowser(profile string) *IsolatedChromium {
	return &IsolatedChromium{profile: profile, endpoint: "ws://127.0.0.1:9222/devtools/browser/test", done: make(chan struct{})}
}

func TestStartHostedSessionBindsDeliveryOnceAndResumesSameSession(t *testing.T) {
	profile := testHostedProfile(t)
	browser := testHostedBrowser(profile)
	fake := &hostedSessionTestLogin{loginResult: Result{Status: StatusMFARequired, Handle: "ba_test"}, resumeResult: Result{Status: StatusConnected}}
	deliveryCalls := 0
	hosted, err := newHostedSession(context.Background(), HostedSessionConfig{Recipe: testHostedSessionRecipe(t)}, func(context.Context) ([]byte, error) {
		deliveryCalls++
		return []byte(`{"email":"alice@example.invalid","password":"native-canary"}`), nil
	}, func(context.Context, IsolatedChromiumConfig) (*IsolatedChromium, error) {
		return browser, nil
	}, func(string, Recipe) (hostedLoginSession, error) {
		return fake, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := hosted.Login(context.Background())
	if err != nil || result.Status != StatusMFARequired {
		t.Fatalf("Login = %#v, %v", result, err)
	}
	if deliveryCalls != 1 || fake.loginCalls != 1 {
		t.Fatalf("login calls = %d, delivery calls = %d", fake.loginCalls, deliveryCalls)
	}
	if _, err := hosted.Login(context.Background()); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("second Login = %v, want refused", err)
	}
	result, err = hosted.Resume(context.Background(), "ba_test")
	if err != nil || result.Status != StatusConnected {
		t.Fatalf("Resume = %#v, %v", result, err)
	}
	if fake.resumeCalls != 1 || deliveryCalls != 1 {
		t.Fatalf("resume calls = %d, delivery calls = %d", fake.resumeCalls, deliveryCalls)
	}
	if err := hosted.Close(); err != nil {
		t.Fatal(err)
	}
	if fake.closeCalls != 1 {
		t.Fatalf("session close calls = %d, want one", fake.closeCalls)
	}
	if _, err := os.Stat(profile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("profile still exists after close: %v", err)
	}
	if err := hosted.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestStartHostedSessionCleansBrowserWhenSessionBuildFails(t *testing.T) {
	profile := testHostedProfile(t)
	browser := testHostedBrowser(profile)
	want := errors.New("session build refused")
	_, err := newHostedSession(context.Background(), HostedSessionConfig{Recipe: testHostedSessionRecipe(t)}, func(context.Context) ([]byte, error) {
		return nil, nil
	}, func(context.Context, IsolatedChromiumConfig) (*IsolatedChromium, error) {
		return browser, nil
	}, func(string, Recipe) (hostedLoginSession, error) {
		return nil, want
	})
	if !errors.Is(err, want) {
		t.Fatalf("start = %v, want build error", err)
	}
	if _, err := os.Stat(profile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("profile still exists after build failure: %v", err)
	}
}

func TestStartHostedSessionPropagatesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	_, err := newHostedSession(ctx, HostedSessionConfig{Recipe: testHostedSessionRecipe(t)}, func(context.Context) ([]byte, error) {
		return nil, nil
	}, func(got context.Context, _ IsolatedChromiumConfig) (*IsolatedChromium, error) {
		called = true
		return nil, got.Err()
	}, func(string, Recipe) (hostedLoginSession, error) {
		t.Fatal("session builder called after cancellation")
		return nil, nil
	})
	if !called || !errors.Is(err, context.Canceled) {
		t.Fatalf("start = %v, called=%v; want cancellation", err, called)
	}
}

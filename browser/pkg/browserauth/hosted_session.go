package browserauth

import (
	"context"
	"errors"
	"sync"
)

// HostedSessionConfig is trusted native configuration for one private hosted
// login. It is not a wire type and must never be populated from MCP or model
// arguments.
type HostedSessionConfig struct {
	ChromiumExecutable string
	Recipe             Recipe
}

// HostedSession owns one isolated Chromium profile and one browserauth login
// lease. The delivery closure is expected to be a native, already-approved
// HostedConsumer.Use call; credentials never leave this package's resolver
// path.
type HostedSession struct {
	mu        sync.Mutex
	browser   *IsolatedChromium
	session   hostedLoginSession
	resolve   func(context.Context) (Credential, error)
	started   bool
	canResume bool
	closed    bool
}

// hostedLoginSession keeps the composition testable without widening the
// production browser surface. *Session is the only production implementation.
type hostedLoginSession interface {
	Login(context.Context, func(context.Context) (Credential, error)) (Result, error)
	Resume(context.Context, string) (Result, error)
	Close() error
}

type hostedChromiumStarter func(context.Context, IsolatedChromiumConfig) (*IsolatedChromium, error)
type hostedLoginSessionBuilder func(string, Recipe) (hostedLoginSession, error)

// StartHostedSession starts one disposable Chromium profile and binds it to a
// single native credential delivery closure. The returned session must be
// closed by the native caller after a connected login; failed Login/Resume
// operations close it automatically.
func StartHostedSession(ctx context.Context, cfg HostedSessionConfig, delivery func(context.Context) ([]byte, error)) (*HostedSession, error) {
	return newHostedSession(ctx, cfg, delivery, StartIsolatedChromium, func(endpoint string, recipe Recipe) (hostedLoginSession, error) {
		return NewSession(endpoint, recipe)
	})
}

func newHostedSession(
	ctx context.Context,
	cfg HostedSessionConfig,
	delivery func(context.Context) ([]byte, error),
	start hostedChromiumStarter,
	build hostedLoginSessionBuilder,
) (*HostedSession, error) {
	if ctx == nil || delivery == nil || start == nil || build == nil {
		return nil, ErrInvalidRequest
	}
	recipe, err := cfg.Recipe.validate()
	if err != nil {
		return nil, ErrInvalidRequest
	}
	browser, err := start(ctx, IsolatedChromiumConfig{Executable: cfg.ChromiumExecutable})
	if err != nil {
		return nil, err
	}
	if browser == nil || browser.Endpoint() == "" {
		if browser != nil {
			_ = browser.Close()
		}
		return nil, ErrBrowserUnavailable
	}
	if err := ctx.Err(); err != nil {
		_ = browser.Close()
		return nil, err
	}

	session, err := build(browser.Endpoint(), recipe)
	if err != nil || session == nil {
		closeErr := browser.Close()
		if err == nil {
			err = ErrBrowserUnavailable
		}
		if closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		return nil, err
	}
	return &HostedSession{
		browser: browser,
		session: session,
		resolve: NewHostedCredentialResolver(delivery),
	}, nil
}

// Login performs the fixed native login recipe. A second Login is refused;
// after MFA the caller must use Resume on this same HostedSession value.
func (s *HostedSession) Login(ctx context.Context) (Result, error) {
	if s == nil {
		return Result{Status: StatusRefused}, ErrInvalidRequest
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.session == nil || s.started || ctx == nil {
		return Result{Status: StatusRefused}, ErrInvalidRequest
	}
	s.started = true
	resolve := s.resolve
	s.resolve = nil
	result, err := s.session.Login(ctx, resolve)
	if err != nil {
		return s.failLocked(result, err)
	}
	switch result.Status {
	case StatusMFARequired:
		s.canResume = true
		return result, nil
	case StatusConnected:
		return result, nil
	default:
		return s.failLocked(result, ErrBrowserUnavailable)
	}
}

// Resume continues only the private session that returned the MFA handle from
// Login. It accepts no OTP or credential and never invokes the resolver.
func (s *HostedSession) Resume(ctx context.Context, handoffID string) (Result, error) {
	if s == nil {
		return Result{Status: StatusRefused}, ErrInvalidRequest
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.session == nil || !s.started || !s.canResume || ctx == nil || handoffID == "" {
		return Result{Status: StatusRefused}, ErrInvalidRequest
	}
	result, err := s.session.Resume(ctx, handoffID)
	if err != nil {
		return s.failLocked(result, err)
	}
	switch result.Status {
	case StatusMFARequired:
		return result, nil
	case StatusConnected:
		s.canResume = false
		return result, nil
	default:
		return s.failLocked(result, ErrBrowserUnavailable)
	}
}

// Close releases the browserauth lease and the disposable Chromium profile.
// It is safe to call more than once and is also called automatically after a
// failed Login or Resume.
func (s *HostedSession) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeLocked()
}

func (s *HostedSession) failLocked(result Result, operationErr error) (Result, error) {
	closeErr := s.closeLocked()
	if closeErr != nil {
		return result, errors.Join(operationErr, closeErr)
	}
	return result, operationErr
}

func (s *HostedSession) closeLocked() error {
	if s.closed {
		return nil
	}
	s.closed = true
	s.canResume = false
	s.resolve = nil
	var closeErr error
	if s.session != nil {
		closeErr = s.session.Close()
	}
	if s.browser != nil {
		closeErr = errors.Join(closeErr, s.browser.Close())
	}
	return closeErr
}

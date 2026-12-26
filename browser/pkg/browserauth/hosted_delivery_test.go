package browserauth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestHostedCredentialResolverIsStrictAndOneShot(t *testing.T) {
	const canary = "HOSTED-DELIVERY-CANARY"
	raw := []byte(`{"email":"alice@example.invalid","password":"HOSTED-DELIVERY-CANARY"}`)
	deliveryCalls := 0
	var resolve func(context.Context) (Credential, error) = NewHostedCredentialResolver(func(context.Context) ([]byte, error) {
		deliveryCalls++
		return raw, nil
	})

	credentials, err := resolve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if string(credentials.Email) != "alice@example.invalid" || string(credentials.Password) != canary {
		t.Fatalf("credentials = %#v", credentials)
	}
	if !bytes.Equal(raw, make([]byte, len(raw))) {
		t.Fatal("delivery bytes were not cleared")
	}
	credentials.clear()

	second, err := resolve(context.Background())
	if !errors.Is(err, errHostedCredentialConsumed) || len(second.Email) != 0 || len(second.Password) != 0 {
		t.Fatalf("second resolve = %#v, %v; want consumed", second, err)
	}
	if deliveryCalls != 1 {
		t.Fatalf("delivery calls = %d, want one", deliveryCalls)
	}
}

func TestHostedCredentialResolverRejectsMalformedAndZerosBuffers(t *testing.T) {
	const canary = "MALFORMED-HOSTED-CANARY"
	cases := []string{
		`{"email":"alice@example.invalid","password":"secret","extra":"refuse"}`,
		`{"email":"alice@example.invalid","email":"duplicate","password":"secret"}`,
		`{"email":"alice@example.invalid","password":"secret"} trailing`,
		`{"email":"alice@example.invalid"}`,
		`{"email":null,"password":"secret"}`,
		`{"email":"alice@example.invalid","password":"` + strings.Repeat("x", hostedCredentialPayloadLimit) + `"}`,
	}
	for _, payload := range cases {
		raw := []byte(payload)
		calls := 0
		resolve := NewHostedCredentialResolver(func(context.Context) ([]byte, error) {
			calls++
			return raw, nil
		})
		got, err := resolve(context.Background())
		if !errors.Is(err, ErrCredentialUnavailable) || len(got.Email) != 0 || len(got.Password) != 0 {
			t.Fatalf("payload %q: got %#v, %v; want unavailable", payload, got, err)
		}
		if !bytes.Equal(raw, make([]byte, len(raw))) {
			t.Fatalf("payload %q: raw bytes were not cleared", payload)
		}
		if strings.Contains(fmt.Sprint(err), canary) {
			t.Fatalf("payload %q: canary escaped in error", payload)
		}
		if _, err := resolve(context.Background()); !errors.Is(err, errHostedCredentialConsumed) || calls != 1 {
			t.Fatalf("payload %q: second invocation = %v, calls=%d", payload, err, calls)
		}
	}
}

func TestHostedCredentialResolverSanitizesDeliveryError(t *testing.T) {
	const canary = "DELIVERY-ERROR-CANARY"
	raw := []byte(canary)
	calls := 0
	resolve := NewHostedCredentialResolver(func(context.Context) ([]byte, error) {
		calls++
		return raw, errors.New("transport: " + canary)
	})
	got, err := resolve(context.Background())
	if !errors.Is(err, ErrCredentialUnavailable) || len(got.Email) != 0 || len(got.Password) != 0 {
		t.Fatalf("got %#v, %v; want sanitized unavailable", got, err)
	}
	if strings.Contains(fmt.Sprint(err), canary) || calls != 1 {
		t.Fatalf("delivery error leaked or was retried: %v calls=%d", err, calls)
	}
	if !bytes.Equal(raw, make([]byte, len(raw))) {
		t.Fatal("delivery bytes were not cleared after delivery error")
	}
}

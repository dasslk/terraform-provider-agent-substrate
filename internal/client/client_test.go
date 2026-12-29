package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func fast(t *testing.T) {
	base := BaseDelay
	BaseDelay = time.Millisecond
	t.Cleanup(func() { BaseDelay = base })
}

func TestTokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	creds := tokenFile(path)
	if !creds.RequireTransportSecurity() {
		t.Error("the token must require transport security")
	}
	if _, err := creds.GetRequestMetadata(t.Context()); err == nil {
		t.Error("a missing file must be an error")
	}
	for content, want := range map[string]string{"one\n": "Bearer one", " two ": "Bearer two", " \n": ""} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		md, err := creds.GetRequestMetadata(t.Context())
		if (err != nil) != (want == "") || md["authorization"] != want {
			t.Errorf("token file %q: got %v, %v, want %q", content, md, err, want)
		}
	}
}

func TestNew_invalid(t *testing.T) {
	notPEM := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(notPEM, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, cfg := range map[string]Config{
		"no port":      {Endpoint: "api.ate-system.svc", CAFile: notPEM, TokenFile: "t"},
		"with scheme":  {Endpoint: "https://api.ate-system.svc", CAFile: notPEM, TokenFile: "t"},
		"no CA file":   {Endpoint: "api:443", TokenFile: "t"},
		"no PEM":       {Endpoint: "api:443", CAFile: notPEM, TokenFile: "t"},
		"no tokenfile": {Endpoint: "api:443", CAFile: notPEM},
	} {
		if c, err := New(cfg); err == nil {
			_ = c.Close()
			t.Errorf("%s: no error", name)
		}
	}
}

func TestRetry(t *testing.T) {
	fast(t)
	for name, tc := range map[string]struct {
		err       error
		failures  int
		wantCalls int
		wantErr   bool
	}{
		"success":              {nil, 0, 1, false},
		"aborted":              {status.Error(codes.Aborted, "conflict"), 7, 8, false},
		"wrapped aborted":      {fmt.Errorf("x: %w", status.Error(codes.Aborted, "conflict")), 1, 2, false},
		"again":                {ErrAgain, 2, 3, false},
		"unavailable for long": {status.Error(codes.Unavailable, "down"), 100, unavailableAttempts, true},
		"final":                {status.Error(codes.FailedPrecondition, "no"), 100, 1, true},
		"not from the server":  {errors.New("no"), 100, 1, true},
	} {
		calls := 0
		err := Retry(t.Context(), func(context.Context) error {
			if calls++; calls <= tc.failures {
				return tc.err
			}
			return nil
		})
		if calls != tc.wantCalls || (err != nil) != tc.wantErr {
			t.Errorf("%s: %d calls, error %v; want %d calls, error %t", name, calls, err, tc.wantCalls, tc.wantErr)
		}
	}
}

func TestRetry_deadline(t *testing.T) {
	fast(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	err := Retry(ctx, func(context.Context) error { return status.Error(codes.Aborted, "conflict") })
	if !errors.Is(err, context.DeadlineExceeded) || Code(err) != codes.Aborted {
		t.Errorf("got %v, want both the deadline and the last error", err)
	}
}

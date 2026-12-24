package scaleset

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/novr/utsusemi/internal/registrar"
	"github.com/novr/utsusemi/internal/target"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type stubTokenCreator struct {
	calls atomic.Int32
	err   error
	token registrar.RegistrationToken
}

func (s *stubTokenCreator) CreateRegistrationToken(context.Context, target.Target) (registrar.RegistrationToken, error) {
	s.calls.Add(1)
	if s.err != nil {
		return registrar.RegistrationToken{}, s.err
	}
	return s.token, nil
}

func (s *stubTokenCreator) CreateJIT(context.Context, target.Target, []string, string) (registrar.JITConfig, error) {
	panic("not implemented")
}
func (s *stubTokenCreator) DeleteRunner(context.Context, target.Target, int64) error {
	panic("not implemented")
}
func (s *stubTokenCreator) ListRunners(context.Context, target.Target, string) ([]registrar.Runner, error) {
	panic("not implemented")
}
func (s *stubTokenCreator) ValidateCredential(context.Context, string, string) error {
	panic("not implemented")
}

func TestRegistrationTokenRoundTripperIntercept(t *testing.T) {
	tgt := target.Target{Type: target.TypeOrg, Org: "my-org", RunnerGroupID: 1}
	base, _ := githubAPIBaseURL("http://127.0.0.1:12345/my-org")
	want := registrationTokenRequestURL(base, "my-org")
	stub := &stubTokenCreator{token: registrar.RegistrationToken{Token: "reg", ExpiresAt: time.Unix(0, 0)}}
	rt := &registrationTokenRoundTripper{
		base:     http.DefaultTransport,
		wantURL:  want,
		tgt:      tgt,
		creator:  stub,
		dummyPAT: hostedAppScaleSetDummyPAT,
	}
	req, err := http.NewRequest(http.MethodPost, want.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if stub.calls.Load() != 1 {
		t.Fatalf("calls=%d", stub.calls.Load())
	}
}

func TestScaleSetShouldRetry(t *testing.T) {
	ctx := context.Background()
	permanent := &registrationTokenError{cause: fmt.Errorf("api 403: forbidden")}
	retry, err := scaleSetShouldRetry(ctx, nil, permanent)
	if retry || err == nil {
		t.Fatalf("retry=%v err=%v", retry, err)
	}

	transient := &registrationTokenError{cause: registrar.MarkTransient(fmt.Errorf("upstream"))}
	retry, err = scaleSetShouldRetry(ctx, nil, transient)
	if !retry || err != nil {
		t.Fatalf("retry=%v err=%v", retry, err)
	}
}

func TestHostedAppScaleSetClientBrokerRegistrationToken(t *testing.T) {
	adminJWT := testActionsAdminJWT(t)
	stub := &stubTokenCreator{
		token: registrar.RegistrationToken{Token: "broker-reg", ExpiresAt: time.Now().Add(time.Hour)},
	}
	tgt := target.Target{Type: target.TypeOrg, Org: "my-org", RunnerGroupID: 1}

	var actionsBase string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/actions/runner-registration":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"url":   actionsBase,
				"token": adminJWT,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/actions/_apis/runtime/runnerscalesets":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"count": 0,
				"value": []any{},
			})
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	actionsBase = srv.URL + "/actions"

	client, err := newHostedAppScaleSetClient(srv.URL+"/my-org", tgt, stub)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.ListRunnerScaleSets(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if stub.calls.Load() != 1 {
		t.Fatalf("broker calls=%d", stub.calls.Load())
	}
}

func testActionsAdminJWT(t *testing.T) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	})
	out, err := tok.SignedString([]byte("test"))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRegistrationTokenRoundTripperTransientRecovery(t *testing.T) {
	tgt := target.Target{Type: target.TypeOrg, Org: "my-org", RunnerGroupID: 1}
	base, _ := githubAPIBaseURL("http://127.0.0.1:12345/my-org")
	want := registrationTokenRequestURL(base, "my-org")
	stub := &stubTokenCreator{
		token: registrar.RegistrationToken{Token: "reg", ExpiresAt: time.Now().Add(time.Hour)},
	}
	stub.err = registrar.MarkTransient(&net.OpError{Op: "dial", Err: errors.New("refused")})

	rt := &registrationTokenRoundTripper{
		wantURL: want, tgt: tgt, creator: stub, dummyPAT: hostedAppScaleSetDummyPAT,
		base: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("unexpected forward")
		}),
	}
	req, _ := http.NewRequest(http.MethodPost, want.String(), nil)
	_, err := rt.RoundTrip(req)
	if err == nil || !registrar.IsTransient(errors.Unwrap(err)) {
		t.Fatalf("err=%v", err)
	}
	stub.err = nil
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if stub.calls.Load() != 2 {
		t.Fatalf("calls=%d", stub.calls.Load())
	}
}

func TestRegistrationTokenRoundTripperRejectsDummyPATPassthrough(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Fatalf("authorization leaked: %q", r.Header.Get("Authorization"))
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	tgt := target.Target{Type: target.TypeOrg, Org: "my-org", RunnerGroupID: 1}
	base, _ := githubAPIBaseURL("http://127.0.0.1:12345/my-org")
	want := registrationTokenRequestURL(base, "my-org")
	rt := &registrationTokenRoundTripper{
		base:     srv.Client().Transport,
		wantURL:  want,
		tgt:      tgt,
		creator:  &stubTokenCreator{},
		dummyPAT: hostedAppScaleSetDummyPAT,
	}
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/other", nil)
	req.Header.Set("Authorization", "Bearer "+hostedAppScaleSetDummyPAT)
	_, err := rt.RoundTrip(req)
	if err == nil {
		t.Fatal("expected error")
	}
}

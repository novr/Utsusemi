package scaleset

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	ss "github.com/actions/scaleset"

	"github.com/novr/utsusemi/internal/registrar"
	"github.com/novr/utsusemi/internal/target"
)

const hostedAppScaleSetDummyPAT = "utsusemi-hosted-app-scaleset-intercept"

type registrationTokenError struct {
	cause error
}

func (e *registrationTokenError) Error() string { return e.cause.Error() }

func (e *registrationTokenError) Unwrap() error { return e.cause }

type registrationTokenRoundTripper struct {
	base     http.RoundTripper
	wantURL  url.URL
	tgt      target.Target
	creator  registrar.ScaleSetRegistrationTokenCreator
	dummyPAT string
}

func (rt *registrationTokenRoundTripper) matches(req *http.Request) bool {
	if req == nil || req.Method != http.MethodPost {
		return false
	}
	got := *req.URL
	if got.Scheme == "" {
		got.Scheme = "https"
	}
	return got.Scheme == rt.wantURL.Scheme &&
		strings.EqualFold(got.Host, rt.wantURL.Host) &&
		got.EscapedPath() == rt.wantURL.EscapedPath()
}

func (rt *registrationTokenRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if rt.matches(req) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		tok, err := rt.creator.CreateRegistrationToken(req.Context(), rt.tgt)
		if err != nil {
			return nil, &registrationTokenError{cause: err}
		}
		payload, err := json.Marshal(map[string]any{
			"token":      tok.Token,
			"expires_at": tok.ExpiresAt,
		})
		if err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode:    http.StatusCreated,
			Header:        http.Header{"Content-Type": {"application/json"}},
			Body:          io.NopCloser(bytes.NewReader(payload)),
			ContentLength: int64(len(payload)),
			Request:       req,
		}, nil
	}
	if leaked := bearerTokenValue(req.Header.Get("Authorization")); leaked == rt.dummyPAT {
		return nil, fmt.Errorf("refusing to forward scale set dummy PAT")
	}
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

func bearerTokenValue(authorization string) string {
	const prefix = "Bearer "
	if len(authorization) < len(prefix) || !strings.EqualFold(authorization[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(authorization[len(prefix):])
}

func scaleSetShouldRetry(ctx context.Context, resp *http.Response, err error) (bool, error) {
	var rte *registrationTokenError
	if errors.As(err, &rte) {
		if registrar.IsTransient(rte.Unwrap()) {
			return ss.DefaultShouldRetry(ctx, resp, err)
		}
		return false, rte.Unwrap()
	}
	return ss.DefaultShouldRetry(ctx, resp, err)
}

func newHostedAppScaleSetClient(githubConfigURL string, tgt target.Target, creator registrar.ScaleSetRegistrationTokenCreator) (*ss.Client, error) {
	apiBase, err := githubAPIBaseURL(githubConfigURL)
	if err != nil {
		return nil, err
	}
	wantURL := registrationTokenRequestURL(apiBase, tgt.Org)
	baseHTTP := ss.NewHTTPClient(ss.HTTPClientConfig{})
	transport := &registrationTokenRoundTripper{
		base:     chainRunnerScaleSetWrite(baseHTTP.Transport),
		wantURL:  wantURL,
		tgt:      tgt,
		creator:  creator,
		dummyPAT: hostedAppScaleSetDummyPAT,
	}
	httpClient := *baseHTTP
	httpClient.Transport = transport

	retry := ss.DefaultRetryConfig()
	retry.ShouldRetry = scaleSetShouldRetry

	return ss.NewClientWithPersonalAccessToken(ss.NewClientWithPersonalAccessTokenConfig{
		GitHubConfigURL:     githubConfigURL,
		PersonalAccessToken: hostedAppScaleSetDummyPAT,
	}, ss.WithHTTPClient(&httpClient), ss.WithRetry(retry))
}
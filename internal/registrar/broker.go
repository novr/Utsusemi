package registrar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"
	"path/filepath"
	"strings"

	"github.com/novr/utsusemi/internal/config"
	"github.com/novr/utsusemi/internal/credentialview"
	"github.com/novr/utsusemi/internal/hostcredential"
	"github.com/novr/utsusemi/internal/keychain"
	"github.com/novr/utsusemi/internal/target"
)

var _ ScaleSetRegistrationTokenCreator = (*BrokerRegistrar)(nil)

type BrokerRegistrar struct {
	client            *http.Client
	api               *httpClient
	credentials       *hostcredential.Manager
	cfg               *config.Config
	credentialService string
	baseURL           string
	logger            *slog.Logger
}

func NewBrokerRegistrar(store keychain.Store, cfg *config.Config, logger *slog.Logger) *BrokerRegistrar {
	client := &http.Client{Timeout: defaultHTTPTimeout}
	baseURL := strings.TrimRight(cfg.Registration.BrokerURL, "/")
	service := cfg.CredentialService()
	reg := &BrokerRegistrar{
		client:            client,
		api:               newBrokerHTTPClient(client, baseURL),
		cfg:               cfg,
		credentialService: service,
		baseURL:           baseURL,
		logger:            logger,
	}
	reg.credentials = hostcredential.NewManager(hostcredential.ManagerOptions{
		Store:         store,
		Service:       service,
		Account:       cfg.CredentialAccount(),
		BrokerURL:     baseURL,
		OAuthClientID: cfg.Registration.OAuthClientID,
		LockPath:      filepath.Join(cfg.StateDir, "credential.refresh.lock"),
		HTTPClient:    client,
		OnFailure:     reg.logCredentialFailure,
	})
	return reg
}

func (r *BrokerRegistrar) ValidateCredential(ctx context.Context, service, account string) error {
	tgt, err := target.FromConfig(r.cfg.Target)
	if err != nil {
		return err
	}
	targetBody, err := hostcredential.TargetPayload(tgt)
	if err != nil {
		return err
	}
	err = r.requestWithCredential(ctx, tgt, func(token string) error {
		reqBody := map[string]any{
			"target": targetBody,
			"prefix": "",
		}
		return r.post(ctx, BrokerRunnersListPath, token, reqBody, &struct {
			Runners []Runner `json:"runners"`
		}{})
	})
	if errors.Is(err, keychain.ErrNotFound) {
		return credentialview.MissingKeychainError(config.ModeHostedApp, r.credentialService)
	}
	return err
}

func (r *BrokerRegistrar) CreateJIT(ctx context.Context, tgt target.Target, labels []string, name string) (JITConfig, error) {
	if err := target.RequireOrg(tgt); err != nil {
		return JITConfig{}, err
	}
	targetBody, err := hostcredential.TargetPayload(tgt)
	if err != nil {
		return JITConfig{}, err
	}
	reqBody := map[string]any{
		"target": targetBody,
		"labels": labels,
		"name":   name,
	}
	var resp jitResponse
	err = r.requestWithCredential(ctx, tgt, func(token string) error {
		return r.post(ctx, BrokerJITConfigPath, token, reqBody, &resp)
	})
	if err != nil {
		return JITConfig{}, err
	}
	return JITConfig{
		Encoded: resp.EncodedJITConfig,
		Runner: Runner{
			ID:   resp.Runner.ID,
			Name: resp.Runner.Name,
		},
	}, nil
}

func (r *BrokerRegistrar) DeleteRunner(ctx context.Context, tgt target.Target, runnerID int64) error {
	if err := target.RequireOrg(tgt); err != nil {
		return err
	}
	targetBody, err := hostcredential.TargetPayload(tgt)
	if err != nil {
		return err
	}
	path := BrokerRunnerPath(runnerID)
	reqBody := map[string]any{"target": targetBody}
	return r.requestWithCredential(ctx, tgt, func(token string) error {
		err := r.delete(ctx, path, token, reqBody)
		if IsNotFound(err) {
			return nil
		}
		return err
	})
}

func (r *BrokerRegistrar) CreateRegistrationToken(ctx context.Context, tgt target.Target) (RegistrationToken, error) {
	if err := target.RequireOrg(tgt); err != nil {
		return RegistrationToken{}, err
	}
	targetBody, err := hostcredential.TargetPayload(tgt)
	if err != nil {
		return RegistrationToken{}, err
	}
	var resp struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	err = r.requestWithCredential(ctx, tgt, func(token string) error {
		reqBody := map[string]any{"target": targetBody}
		payload, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		if err := r.api.do(ctx, http.MethodPost, BrokerScaleSetRegistrationTokenPath, token, payload, &resp); err != nil {
			if IsNotFound(err) {
				return fmt.Errorf("broker does not support runner scale sets; update the broker before pool_mode on_demand with hosted_app")
			}
			return err
		}
		return nil
	})
	if err != nil {
		return RegistrationToken{}, err
	}
	if resp.Token == "" {
		return RegistrationToken{}, fmt.Errorf("broker returned empty registration token")
	}
	return RegistrationToken{Token: resp.Token, ExpiresAt: resp.ExpiresAt}, nil
}

func (r *BrokerRegistrar) ListRunners(ctx context.Context, tgt target.Target, prefix string) ([]Runner, error) {
	if err := target.RequireOrg(tgt); err != nil {
		return nil, err
	}
	targetBody, err := hostcredential.TargetPayload(tgt)
	if err != nil {
		return nil, err
	}
	reqBody := map[string]any{
		"target": targetBody,
		"prefix": prefix,
	}
	var resp struct {
		Runners []Runner `json:"runners"`
	}
	err = r.requestWithCredential(ctx, tgt, func(token string) error {
		return r.post(ctx, BrokerRunnersListPath, token, reqBody, &resp)
	})
	if err != nil {
		return nil, err
	}
	return resp.Runners, nil
}

func (r *BrokerRegistrar) post(ctx context.Context, path, token string, body any, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return r.api.doWithRetry(ctx, http.MethodPost, path, token, payload, out)
}

func (r *BrokerRegistrar) delete(ctx context.Context, path, token string, body any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return r.api.doWithRetry(ctx, http.MethodDelete, path, token, payload, nil)
}

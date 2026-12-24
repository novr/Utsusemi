package scaleset

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	ss "github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"

	"github.com/novr/utsusemi/internal/config"
	"github.com/novr/utsusemi/internal/hostid"
	"github.com/novr/utsusemi/internal/keychain"
	"github.com/novr/utsusemi/internal/registrar"
	"github.com/novr/utsusemi/internal/target"
)

const (
	reconnectMin = 2 * time.Second
	reconnectMax = 2 * time.Minute
)

// Scaler handles runner scale set messages. Implemented by pool.Pool.
type Scaler interface {
	ScaleSetMessage(ctx context.Context, msg *ss.RunnerScaleSetMessage) error
	SetScaleSetConnected(connected bool, assigned, need int, lastErr error)
}

// Service owns scale set registration and the message listener loop.
type Service struct {
	cfg       *config.Config
	tgt       target.Target
	store     keychain.Store
	hostID    string
	setName   string
	scaler    Scaler
	logger    *slog.Logger
	scaleSetID    int
	client        *ss.Client
	sessionClient *ss.MessageSessionClient
	paused        func() bool
}

func (s *Service) ScaleSetID() int { return s.scaleSetID }

type Options struct {
	Config  *config.Config
	Target  target.Target
	Store   keychain.Store
	Scaler  Scaler
	Logger  *slog.Logger
}

func NewService(opts Options) (*Service, error) {
	if opts.Config == nil {
		return nil, fmt.Errorf("config is required")
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	store := opts.Store
	if store == nil {
		store = keychain.New()
	}
	hostID := hostid.Load(opts.Config.StateDir)
	name := opts.Config.VMNamePrefix + hostID
	return &Service{
		cfg:     opts.Config,
		tgt:     opts.Target,
		store:   store,
		hostID:  hostID,
		setName: name,
		scaler:  opts.Scaler,
		logger:  logger,
	}, nil
}

func (s *Service) BindScaler(sc Scaler) {
	s.scaler = sc
}

func (s *Service) EnsureRegistered(ctx context.Context) (registrar.RunnerRegistrar, error) {
	if strings.TrimSpace(s.setName) == "" {
		return nil, fmt.Errorf("runner scale set name is empty")
	}
	client, err := s.newClient(ctx)
	if err != nil {
		return nil, err
	}
	s.client = client

	groupID := int(s.tgt.RunnerGroupID)
	if s.tgt.Type == target.TypeRepo && groupID <= 0 {
		groupID = 1
	}

	labels := make([]ss.Label, 0, len(s.cfg.Labels))
	for _, name := range s.cfg.Labels {
		labels = append(labels, ss.Label{Name: name})
	}

	desired := Registration{
		Name:          s.setName,
		Target:        s.tgt.DisplayString(),
		RunnerGroupID: s.tgt.RunnerGroupID,
	}

	stored, ok := LoadRegistration(s.cfg.StateDir)
	if ok && stored.Target == desired.Target && stored.Name == desired.Name && stored.RunnerGroupID == desired.RunnerGroupID {
		if existing, err := client.GetRunnerScaleSetByID(ctx, stored.ScaleSetID); err == nil && existing != nil {
			s.scaleSetID = existing.ID
			if !scaleSetLabelsMatch(existing.Labels, labels) {
				updated, uerr := client.UpdateRunnerScaleSet(ctx, existing.ID, runnerScaleSetPayload(s.setName, groupID, labels))
				if uerr != nil {
					return nil, mapError(uerr)
				}
				if updated != nil {
					existing = updated
				}
			}
			desired.ScaleSetID = existing.ID
			if err := SaveRegistration(s.cfg.StateDir, desired); err != nil {
				s.logger.Warn("save scale set registration failed", "error", err)
			}
			inner, err := s.innerRegistrar()
			if err != nil {
				return nil, err
			}
			return NewJITRegistrar(inner, client, s.scaleSetID), nil
		}
	}

	existing, err := client.GetRunnerScaleSet(ctx, groupID, s.setName)
	if err != nil {
		return nil, mapError(err)
	}
	var scaleSet *ss.RunnerScaleSet
	if existing != nil {
		scaleSet = existing
		updated, err := client.UpdateRunnerScaleSet(ctx, existing.ID, runnerScaleSetPayload(s.setName, groupID, labels))
		if err != nil {
			return nil, mapError(err)
		}
		if updated != nil {
			scaleSet = updated
		}
	} else {
		scaleSet, err = client.CreateRunnerScaleSet(ctx, runnerScaleSetPayload(s.setName, groupID, labels))
		if err != nil {
			return nil, mapError(err)
		}
		if scaleSet == nil {
			return nil, fmt.Errorf("create runner scale set returned no scale set")
		}
	}
	s.scaleSetID = scaleSet.ID
	desired.ScaleSetID = scaleSet.ID
	if err := SaveRegistration(s.cfg.StateDir, desired); err != nil {
		s.logger.Warn("save scale set registration failed", "error", err)
	}
	inner, err := s.innerRegistrar()
	if err != nil {
		return nil, err
	}
	return NewJITRegistrar(inner, client, s.scaleSetID), nil
}

func (s *Service) innerRegistrar() (registrar.RunnerRegistrar, error) {
	return registrar.NewFromConfig(s.cfg, s.store, s.logger)
}

// DeleteRegistered removes the scale set and on-disk registration (clean only).
func DeleteRegistered(ctx context.Context, cfg *config.Config, store keychain.Store) error {
	reg, ok := LoadRegistration(cfg.StateDir)
	if !ok {
		return RemoveRegistration(cfg.StateDir)
	}
	svc, err := NewService(Options{Config: cfg, Target: mustTarget(cfg), Store: store, Scaler: noopScaler{}})
	if err != nil {
		return err
	}
	client, err := svc.newClient(ctx)
	if err != nil {
		return err
	}
	if err := client.DeleteRunnerScaleSet(ctx, reg.ScaleSetID); err != nil && !errors.Is(err, ss.NotFoundError) {
		return mapError(err)
	}
	return RemoveRegistration(cfg.StateDir)
}

type noopScaler struct{}

func (noopScaler) ScaleSetMessage(context.Context, *ss.RunnerScaleSetMessage) error { return nil }
func (noopScaler) SetScaleSetConnected(bool, int, int, error)                      {}

func mustTarget(cfg *config.Config) target.Target {
	tgt, _ := target.FromConfig(cfg.Target)
	return tgt
}

func (s *Service) Run(ctx context.Context) error {
	if s.client == nil || s.scaleSetID == 0 {
		return fmt.Errorf("scale set not registered")
	}
	owner, err := os.Hostname()
	if err != nil {
		owner = s.hostID
	}
	backoff := reconnectMin
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if s.listenerPaused(ctx) {
			s.scaler.SetScaleSetConnected(false, 0, 0, nil)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
				continue
			}
		}
		err := s.runSession(ctx, owner)
		s.scaler.SetScaleSetConnected(false, 0, 0, err)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if registrar.IsUnauthorized(err) {
			return err
		}
		if err != nil {
			s.logger.Warn("scale set listener ended", "error", err, "backoff", backoff)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < reconnectMax {
			backoff *= 2
			if backoff > reconnectMax {
				backoff = reconnectMax
			}
		}
	}
}

func (s *Service) SetPausedCheck(fn func() bool) {
	s.paused = fn
}

func (s *Service) listenerPaused(ctx context.Context) bool {
	_ = ctx
	return s.paused != nil && s.paused()
}

func (s *Service) runSession(ctx context.Context, owner string) error {
	sessionClient, err := s.client.MessageSessionClient(ctx, s.scaleSetID, owner)
	if err != nil {
		return mapError(err)
	}
	s.sessionClient = sessionClient
	defer func() {
		s.sessionClient = nil
		sessionClient.Close(context.WithoutCancel(ctx))
	}()

	s.scaler.SetScaleSetConnected(true, 0, 0, nil)
	l, err := listener.New(sessionClient, listener.Config{
		ScaleSetID: s.scaleSetID,
		MaxRunners: s.cfg.PoolSize,
		Logger:     s.logger.With("component", "scaleset-listener"),
	})
	if err != nil {
		return err
	}
	return l.Run(ctx, scaleSetAdapter{s: s})
}

type scaleSetAdapter struct {
	s *Service
}

func (a scaleSetAdapter) Scale(ctx context.Context, msg *ss.RunnerScaleSetMessage) error {
	if a.s.scaler == nil {
		return fmt.Errorf("scale set scaler not bound")
	}
	if msg != nil && len(msg.JobAvailableMessages) > 0 && a.s.sessionClient != nil {
		ids := make([]int64, 0, len(msg.JobAvailableMessages))
		for _, job := range msg.JobAvailableMessages {
			ids = append(ids, job.RunnerRequestID)
		}
		if _, err := a.s.sessionClient.AcquireJobs(ctx, ids); err != nil {
			return mapError(err)
		}
	}
	return a.s.scaler.ScaleSetMessage(ctx, msg)
}

func scaleSetLabelsMatch(existing, want []ss.Label) bool {
	if len(existing) != len(want) {
		return false
	}
	have := make(map[string]string, len(existing))
	for _, l := range existing {
		have[l.Name] = l.Type
	}
	for _, l := range want {
		if !labelTypesMatch(l.Type, have[l.Name]) {
			return false
		}
	}
	return true
}

// SDK applyDefaultLabelTypes uses "System"; legacy scale sets may have "custom".
func labelTypesMatch(want, have string) bool {
	if want == have {
		return true
	}
	if want == "" && (have == "System" || have == "custom") {
		return true
	}
	return false
}

func (s *Service) newClient(ctx context.Context) (*ss.Client, error) {
	_ = ctx
	githubURL, err := target.GitHubConfigURL(s.tgt)
	if err != nil {
		return nil, err
	}
	if s.cfg.Registration.Mode == config.ModeHostedApp {
		inner, err := s.innerRegistrar()
		if err != nil {
			return nil, err
		}
		creator, ok := inner.(registrar.ScaleSetRegistrationTokenCreator)
		if !ok {
			return nil, fmt.Errorf("registration backend does not support scale set registration tokens")
		}
		return newHostedAppScaleSetClient(githubURL, s.tgt, creator)
	}
	token, err := s.store.Get(s.cfg.CredentialService(), s.cfg.CredentialAccount())
	if err != nil {
		return nil, err
	}
	baseHTTP := ss.NewHTTPClient(ss.HTTPClientConfig{})
	baseHTTP.Transport = chainRunnerScaleSetWrite(baseHTTP.Transport)
	client, err := ss.NewClientWithPersonalAccessToken(ss.NewClientWithPersonalAccessTokenConfig{
		GitHubConfigURL:     githubURL,
		PersonalAccessToken: token,
	}, ss.WithHTTPClient(baseHTTP))
	if err != nil {
		return nil, err
	}
	return client, nil
}

// DeleteStaleOnWarm removes a saved scale set when returning to warm mode.
func DeleteStaleOnWarm(ctx context.Context, cfg *config.Config, store keychain.Store, logger *slog.Logger) {
	if cfg.PoolMode != config.PoolModeWarm {
		return
	}
	if _, ok := LoadRegistration(cfg.StateDir); !ok {
		return
	}
	if logger == nil {
		logger = slog.Default()
	}
	if err := DeleteRegistered(ctx, cfg, store); err != nil {
		logger.Warn("remove stale scale set after pool_mode warm", "error", err)
	} else {
		logger.Info("removed stale runner scale set")
	}
}
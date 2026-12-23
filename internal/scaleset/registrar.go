package scaleset

import (
	"context"
	"errors"
	"fmt"

	ss "github.com/actions/scaleset"

	"github.com/novr/utsusemi/internal/registrar"
	"github.com/novr/utsusemi/internal/target"
)

// JITRegistrar implements RunnerRegistrar using a scale set JIT endpoint.
type JITRegistrar struct {
	inner     registrar.RunnerRegistrar
	client    *ss.Client
	scaleSetID int
}

func NewJITRegistrar(inner registrar.RunnerRegistrar, client *ss.Client, scaleSetID int) *JITRegistrar {
	return &JITRegistrar{inner: inner, client: client, scaleSetID: scaleSetID}
}

func (r *JITRegistrar) ValidateCredential(ctx context.Context, service, account string) error {
	return r.inner.ValidateCredential(ctx, service, account)
}

func (r *JITRegistrar) CreateJIT(ctx context.Context, tgt target.Target, labels []string, name string) (registrar.JITConfig, error) {
	_ = tgt
	_ = labels
	jit, err := r.client.GenerateJitRunnerConfig(ctx, &ss.RunnerScaleSetJitRunnerSetting{
		Name:       name,
		WorkFolder: "_work",
	}, r.scaleSetID)
	if err != nil {
		return registrar.JITConfig{}, mapError(err)
	}
	if jit == nil || jit.Runner == nil {
		return registrar.JITConfig{}, fmt.Errorf("scale set jit: empty response")
	}
	return registrar.JITConfig{
		Encoded: jit.EncodedJITConfig,
		Runner: registrar.Runner{
			ID:   int64(jit.Runner.ID),
			Name: jit.Runner.Name,
		},
	}, nil
}

func (r *JITRegistrar) DeleteRunner(ctx context.Context, tgt target.Target, runnerID int64) error {
	_ = tgt
	err := r.client.RemoveRunner(ctx, runnerID)
	if err == nil {
		return nil
	}
	mapped := mapError(err)
	if errors.Is(mapped, ss.RunnerNotFoundError) || errors.Is(mapped, ss.NotFoundError) {
		return nil
	}
	return mapped
}

func (r *JITRegistrar) ListRunners(ctx context.Context, tgt target.Target, prefix string) ([]registrar.Runner, error) {
	return r.inner.ListRunners(ctx, tgt, prefix)
}

func mapError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ss.UnauthorizedError) {
		return registrar.Unauthorized(err)
	}
	return err
}
package scaleset

import (
	"context"

	"github.com/novr/utsusemi/internal/config"
	"github.com/novr/utsusemi/internal/keychain"
	"github.com/novr/utsusemi/internal/target"
)

// CheckAPI verifies scale set API access (PAT or hosted_app broker registration-token path). It does not create scale sets.
func CheckAPI(ctx context.Context, cfg *config.Config, tgt target.Target, store keychain.Store) error {
	svc, err := NewService(Options{Config: cfg, Target: tgt, Store: store})
	if err != nil {
		return err
	}
	client, err := svc.newClient(ctx)
	if err != nil {
		return err
	}
	reg, ok := LoadRegistration(cfg.StateDir)
	if !ok {
		groupID := int(tgt.RunnerGroupID)
		if tgt.Type == target.TypeRepo && groupID <= 0 {
			groupID = 1
		}
		_, err := client.ListRunnerScaleSets(ctx, groupID)
		return mapError(err)
	}
	_, err = client.GetRunnerScaleSetByID(ctx, reg.ScaleSetID)
	return mapError(err)
}
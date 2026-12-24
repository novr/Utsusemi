package brokerhttp

import "log/slog"

func auditCredentialIssued(installationID int64, tgt orgTarget, claims jwtClaims) {
	slog.Info("broker credential issued",
		"event", "credential_issued",
		"sub", claims.Sub,
		"jti", claims.Jti,
		"installation_id", installationID,
		"org", tgt.Org,
		"runner_group_id", tgt.RunnerGroupID,
	)
}

func auditScaleSetRegistrationToken(installationID int64, tgt orgTarget, claims jwtClaims, err error) {
	attrs := []any{
		"event", "scaleset_registration_token",
		"sub", claims.Sub,
		"jti", claims.Jti,
		"installation_id", installationID,
		"org", tgt.Org,
		"runner_group_id", tgt.RunnerGroupID,
	}
	if err != nil {
		attrs = append(attrs, "error", err.Error(), "result", "failure")
		slog.Warn("broker scaleset registration token", attrs...)
		return
	}
	attrs = append(attrs, "result", "success")
	slog.Info("broker scaleset registration token", attrs...)
}
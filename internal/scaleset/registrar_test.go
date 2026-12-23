package scaleset

import (
	"errors"
	"testing"

	ss "github.com/actions/scaleset"

	"github.com/novr/utsusemi/internal/registrar"
)

func TestMapErrorUnauthorized(t *testing.T) {
	err := mapError(ss.UnauthorizedError)
	if !registrar.IsUnauthorized(err) {
		t.Fatalf("expected unauthorized, got %v", err)
	}
}

func TestMapErrorJobStillRunningPreserved(t *testing.T) {
	err := mapError(ss.JobStillRunningError)
	if !errors.Is(err, ss.JobStillRunningError) {
		t.Fatalf("want JobStillRunningError, got %v", err)
	}
}

func TestMapErrorQueueTokenExpiredNotUnauthorized(t *testing.T) {
	err := mapError(ss.MessageQueueTokenExpiredError)
	if registrar.IsUnauthorized(err) {
		t.Fatal("queue token expiry must not map to unauthorized")
	}
	if !errors.Is(err, ss.MessageQueueTokenExpiredError) {
		t.Fatalf("want sentinel preserved, got %v", err)
	}
}
package scaleset

import (
	"testing"

	ss "github.com/actions/scaleset"
)

func TestRunnerScaleSetPayloadName(t *testing.T) {
	got := runnerScaleSetPayload("my-set", 1, []ss.Label{{Name: "self-hosted"}})
	if got.Name != "my-set" || got.RunnerGroupID != 1 {
		t.Fatalf("payload: %+v", got)
	}
}
package scaleset

import (
	ss "github.com/actions/scaleset"
)

func runnerScaleSetPayload(name string, groupID int, labels []ss.Label) *ss.RunnerScaleSet {
	return &ss.RunnerScaleSet{
		Name:          name,
		RunnerGroupID: groupID,
		Labels:        labels,
		RunnerSetting: ss.RunnerSetting{DisableUpdate: true},
	}
}
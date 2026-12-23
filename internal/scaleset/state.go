package scaleset

import (
	"encoding/json"
	"os"
	"path/filepath"
)

const stateFileName = "scaleset.json"

// Registration persists the runner scale set owned by this host.
type Registration struct {
	ScaleSetID    int    `json:"scale_set_id"`
	Name          string `json:"name"`
	Target        string `json:"target"`
	RunnerGroupID int64  `json:"runner_group_id"`
}

func statePath(stateDir string) string {
	return filepath.Join(stateDir, stateFileName)
}

func LoadRegistration(stateDir string) (Registration, bool) {
	if stateDir == "" {
		return Registration{}, false
	}
	data, err := os.ReadFile(statePath(stateDir))
	if err != nil {
		return Registration{}, false
	}
	var reg Registration
	if err := json.Unmarshal(data, &reg); err != nil || reg.ScaleSetID <= 0 {
		return Registration{}, false
	}
	return reg, true
}

func SaveRegistration(stateDir string, reg Registration) error {
	if stateDir == "" {
		return nil
	}
	data, err := json.Marshal(reg)
	if err != nil {
		return err
	}
	final := statePath(stateDir)
	tmp := final + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, final)
}

func RemoveRegistration(stateDir string) error {
	if stateDir == "" {
		return nil
	}
	err := os.Remove(statePath(stateDir))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
package scaleset

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

const statusFileName = "scaleset_status.json"

// Status is written for `utsusemi status` (no network).
type Status struct {
	UpdatedAt  time.Time `json:"updated_at"`
	Connected  bool      `json:"connected"`
	Assigned   int       `json:"assigned_jobs"`
	Need       int       `json:"need"`
	LastError  string    `json:"last_error,omitempty"`
	ScaleSetID int       `json:"scale_set_id,omitempty"`
}

func SaveStatus(stateDir string, st Status) error {
	if stateDir == "" {
		return nil
	}
	st.UpdatedAt = time.Now().UTC()
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	final := filepath.Join(stateDir, statusFileName)
	tmp := final + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, final)
}

func LoadStatus(stateDir string) (Status, bool) {
	if stateDir == "" {
		return Status{}, false
	}
	data, err := os.ReadFile(filepath.Join(stateDir, statusFileName))
	if err != nil {
		return Status{}, false
	}
	var st Status
	if err := json.Unmarshal(data, &st); err != nil {
		return Status{}, false
	}
	return st, true
}
package scaleset

import (
	"testing"
)

func TestRegistrationRoundTrip(t *testing.T) {
	dir := t.TempDir()
	reg := Registration{ScaleSetID: 42, Name: "utsusemi-host", Target: "repo:novr/Utsusemi", RunnerGroupID: 1}
	if err := SaveRegistration(dir, reg); err != nil {
		t.Fatal(err)
	}
	got, ok := LoadRegistration(dir)
	if !ok || got.ScaleSetID != 42 || got.Name != reg.Name {
		t.Fatalf("got=%+v ok=%v", got, ok)
	}
	if err := RemoveRegistration(dir); err != nil {
		t.Fatal(err)
	}
	if _, ok := LoadRegistration(dir); ok {
		t.Fatal("expected removed")
	}
}
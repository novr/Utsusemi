package registrar

import (
	"errors"
	"fmt"
	"testing"
)

func TestIsTransient(t *testing.T) {
	if IsTransient(nil) {
		t.Fatal("nil")
	}
	root := fmt.Errorf("net down")
	if !IsTransient(MarkTransient(root)) {
		t.Fatal("marked transient")
	}
	if IsTransient(root) {
		t.Fatal("unmarked")
	}
	if !errors.Is(MarkTransient(root), root) {
		t.Fatal("unwrap")
	}
}
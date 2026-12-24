package scaleset

import "testing"

func TestLabelTypesMatch(t *testing.T) {
	if !labelTypesMatch("", "System") {
		t.Fatal("empty want matches System")
	}
	if !labelTypesMatch("", "custom") {
		t.Fatal("empty want matches legacy custom")
	}
	if labelTypesMatch("", "ReadOnly") {
		t.Fatal("empty want must not match arbitrary type")
	}
}
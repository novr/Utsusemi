package scaleset

import (
	"net/url"
	"strings"
	"testing"
)

func TestShouldFixRunnerScaleSetBody(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"/rest/_apis/runtime/runnerscalesets", true},
		{"/rest/_apis/runtime/runnerscalesets/42", true},
		{"/rest/_apis/runtime/runnerscalesets/42/sessions", false},
		{"/rest/_apis/runtime/runnerscalesets/42/generatejitconfig", false},
		{"/api/v3/actions/runner-registration", false},
	}
	for _, tc := range cases {
		u, err := url.Parse("https://broker.actions.githubusercontent.com" + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		if got := shouldFixRunnerScaleSetBody(u); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.path, got, tc.want)
		}
	}
}

func TestFixRunnerScaleSetWriteBodyStripsZeroCreatedOn(t *testing.T) {
	in := []byte(`{"name":"my-set","runnerGroupId":1,"createdOn":"0001-01-01T00:00:00Z","RunnerSetting":{}}`)
	out, err := fixRunnerScaleSetWriteBody(in)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if strings.Contains(s, "createdOn") {
		t.Fatalf("expected createdOn removed: %s", s)
	}
	if !strings.Contains(s, `"name":"my-set"`) && !strings.Contains(s, `"name": "my-set"`) {
		t.Fatalf("name preserved: %s", s)
	}
}

func TestFixRunnerScaleSetWriteBodyKeepsValidCreatedOn(t *testing.T) {
	in := []byte(`{"name":"my-set","createdOn":"2026-01-01T00:00:00Z"}`)
	out, err := fixRunnerScaleSetWriteBody(in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "createdOn") {
		t.Fatalf("valid createdOn should remain: %s", out)
	}
}
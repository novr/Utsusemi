package scaleset

import "testing"

func TestRegistrationTokenRequestURLMatchesGitHubCom(t *testing.T) {
	base, err := githubAPIBaseURL("https://github.com/my-org")
	if err != nil {
		t.Fatal(err)
	}
	got := registrationTokenRequestURL(base, "my-org")
	const want = "https://api.github.com/orgs/my-org/actions/runners/registration-token"
	if got.String() != want {
		t.Fatalf("got %q want %q", got.String(), want)
	}
}

func TestRegistrationTokenRequestURLHosted(t *testing.T) {
	base, err := githubAPIBaseURL("https://github.com/my-org")
	if err != nil {
		t.Fatal(err)
	}
	if base.Host != "api.github.com" || base.Scheme != "https" {
		t.Fatalf("base=%#v", base)
	}
	got := registrationTokenRequestURL(base, "my-org")
	if got.String() != "https://api.github.com/orgs/my-org/actions/runners/registration-token" {
		t.Fatalf("got %s", got.String())
	}
}

func TestRegistrationTokenRequestURLTestServer(t *testing.T) {
	base, err := githubAPIBaseURL("http://127.0.0.1:12345/my-org")
	if err != nil {
		t.Fatal(err)
	}
	got := registrationTokenRequestURL(base, "my-org")
	if got.String() != "http://127.0.0.1:12345/api/v3/orgs/my-org/actions/runners/registration-token" {
		t.Fatalf("got %s", got.String())
	}
}
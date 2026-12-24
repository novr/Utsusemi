package scaleset

import (
	"fmt"
	"net/url"
	"os"
	"strings"
)

func githubAPIBaseURL(githubConfigURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(githubConfigURL, "/"))
	if err != nil {
		return nil, fmt.Errorf("parse github config url: %w", err)
	}
	if isHostedGitHubConfig(u) {
		host := "api.github.com"
		if strings.EqualFold(u.Host, "www.github.com") {
			host = "api.github.com"
		} else if !strings.EqualFold(u.Host, "github.com") && !strings.HasSuffix(strings.ToLower(u.Host), ".ghe.com") {
			host = "api." + u.Host
		}
		return &url.URL{Scheme: "https", Host: host}, nil
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/api/v3"}, nil
}

func registrationTokenRequestURL(apiBase *url.URL, org string) url.URL {
	u := *apiBase
	prefix := strings.TrimSuffix(u.Path, "/")
	u.Path = prefix + fmt.Sprintf("/orgs/%s/actions/runners/registration-token", org)
	return u
}

func isHostedGitHubConfig(u *url.URL) bool {
	_, forceGhes := os.LookupEnv("GITHUB_ACTIONS_FORCE_GHES")
	if forceGhes {
		return false
	}
	host := strings.ToLower(u.Host)
	return host == "github.com" ||
		host == "www.github.com" ||
		host == "github.localhost" ||
		strings.HasSuffix(host, ".ghe.com")
}
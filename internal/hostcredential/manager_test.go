package hostcredential

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/novr/utsusemi/internal/keychain"
	"github.com/novr/utsusemi/internal/target"
)

func TestManagerEnsureFreshWhenValid(t *testing.T) {
	jwt := makeManagerTestJWT(time.Now().Add(30*24*time.Hour), "my-org", 1)
	bundle, err := NewBundle(jwt, "refresh-old", "octocat")
	if err != nil {
		t.Fatal(err)
	}

	store := keychain.NewMemoryStore()
	_ = store.Set("svc", "acct", bundle)
	oauthCalls := 0
	oauth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oauthCalls++
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "a", "refresh_token": "b"})
	}))
	defer oauth.Close()

	mgr := NewManager(ManagerOptions{
		Store:      store,
		Service:    "svc",
		Account:    "acct",
		BrokerURL:  "https://broker.example",
		LockPath:   t.TempDir() + "/credential.refresh.lock",
		HTTPClient: http.DefaultClient,
	})
	mgr.SetOAuth(&OAuthClient{TokenURL: oauth.URL})

	token, err := mgr.EnsureFresh(context.Background(), target.Target{Type: target.TypeOrg, Org: "my-org", RunnerGroupID: 1}, false)
	if err != nil {
		t.Fatal(err)
	}
	if token != jwt {
		t.Fatalf("token=%q", token)
	}
	if oauthCalls != 0 {
		t.Fatalf("oauth calls=%d", oauthCalls)
	}
}

func TestManagerEnsureFreshReexchangesOnRunnerGroupMismatch(t *testing.T) {
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case CredentialExchangePath:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"credential": makeManagerTestJWT(time.Now().Add(30*24*time.Hour), "my-org", 2),
				"target": map[string]any{
					"type":            "org",
					"org":             "my-org",
					"runner_group_id": float64(2),
				},
			})
		default:
			t.Fatalf("path %s", r.URL.Path)
		}
	}))
	defer broker.Close()

	oauth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "access",
			"refresh_token": "refresh-new",
		})
	}))
	defer oauth.Close()

	jwt := makeManagerTestJWT(time.Now().Add(30*24*time.Hour), "my-org", 1)
	bundle, err := NewBundle(jwt, "refresh-old", "octocat")
	if err != nil {
		t.Fatal(err)
	}

	store := keychain.NewMemoryStore()
	_ = store.Set("svc", "acct", bundle)
	mgr := NewManager(ManagerOptions{
		Store:      store,
		Service:    "svc",
		Account:    "acct",
		BrokerURL:  broker.URL,
		LockPath:   t.TempDir() + "/credential.refresh.lock",
		HTTPClient: broker.Client(),
	})
	mgr.SetOAuth(&OAuthClient{TokenURL: oauth.URL})

	token, err := mgr.EnsureFresh(context.Background(), target.Target{Type: target.TypeOrg, Org: "my-org", RunnerGroupID: 2}, false)
	if err != nil {
		t.Fatal(err)
	}
	if token == jwt {
		t.Fatal("expected re-exchanged host JWT")
	}
	updated, err := store.Get("svc", "acct")
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(updated)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.RefreshToken != "refresh-new" {
		t.Fatalf("refresh=%q", loaded.RefreshToken)
	}
	got, err := HostJWTTarget(loaded.HostJWT)
	if err != nil {
		t.Fatal(err)
	}
	if got.RunnerGroupID != 2 {
		t.Fatalf("group=%d", got.RunnerGroupID)
	}
}

func TestManagerEnsureFreshRefreshesStaleJWT(t *testing.T) {
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case CredentialExchangePath:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"credential": makeManagerTestJWT(time.Now().Add(30*24*time.Hour), "my-org", 1),
				"target": map[string]any{
					"type":            "org",
					"org":             "my-org",
					"runner_group_id": float64(1),
				},
			})
		default:
			t.Fatalf("path %s", r.URL.Path)
		}
	}))
	defer broker.Close()

	oauth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "access",
			"refresh_token": "refresh-new",
		})
	}))
	defer oauth.Close()

	jwt := makeManagerTestJWT(time.Now().Add(48*time.Hour), "my-org", 1)
	bundle, err := NewBundle(jwt, "refresh-old", "octocat")
	if err != nil {
		t.Fatal(err)
	}

	store := keychain.NewMemoryStore()
	_ = store.Set("svc", "acct", bundle)
	mgr := NewManager(ManagerOptions{
		Store:      store,
		Service:    "svc",
		Account:    "acct",
		BrokerURL:  broker.URL,
		LockPath:   t.TempDir() + "/credential.refresh.lock",
		HTTPClient: broker.Client(),
	})
	mgr.SetOAuth(&OAuthClient{TokenURL: oauth.URL})

	_, err = mgr.EnsureFresh(context.Background(), target.Target{Type: target.TypeOrg, Org: "my-org", RunnerGroupID: 1}, false)
	if err != nil {
		t.Fatal(err)
	}

	updated, err := store.Get("svc", "acct")
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(updated)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.RefreshToken != "refresh-new" {
		t.Fatalf("refresh=%q", loaded.RefreshToken)
	}
}

func TestManagerEnsureFreshBrokerFailure(t *testing.T) {
	const refused = -1
	tests := []struct {
		name     string
		status   int
		validFor time.Duration
		group    int64
		force    bool
		wantOld  bool
	}{
		{name: "connection refused", status: refused, validFor: 48 * time.Hour, group: 1, wantOld: true},
		{name: "bad gateway", status: http.StatusBadGateway, validFor: 48 * time.Hour, group: 1, wantOld: true},
		{name: "expired", status: refused, validFor: -time.Hour, group: 1},
		{name: "different target", status: refused, validFor: 48 * time.Hour, group: 2},
		{name: "forced", status: refused, validFor: 48 * time.Hour, group: 1, force: true},
		{name: "unauthorized", status: http.StatusUnauthorized, validFor: 48 * time.Hour, group: 1},
		{name: "not found", status: http.StatusNotFound, validFor: 48 * time.Hour, group: 1},
		{name: "internal error", status: http.StatusInternalServerError, validFor: 48 * time.Hour, group: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
			}))
			defer broker.Close()
			if tt.status == refused {
				broker.Close()
			}
			oauthCalls := 0
			oauth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				oauthCalls++
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "access", "refresh_token": "refresh-new"})
			}))
			defer oauth.Close()

			jwt := makeManagerTestJWT(time.Now().Add(tt.validFor), "my-org", tt.group)
			bundle, err := NewBundle(jwt, "refresh-old", "octocat")
			if err != nil {
				t.Fatal(err)
			}
			store := keychain.NewMemoryStore()
			_ = store.Set("svc", "acct", bundle)
			failures := 0
			mgr := NewManager(ManagerOptions{
				Store:     store,
				Service:   "svc",
				Account:   "acct",
				BrokerURL: broker.URL,
				LockPath:  t.TempDir() + "/credential.refresh.lock",
				OAuth:     &OAuthClient{TokenURL: oauth.URL},
				OnFailure: func(string, string, error) { failures++ },
			})
			tgt := target.Target{Type: target.TypeOrg, Org: "my-org", RunnerGroupID: 1}

			token, err := mgr.EnsureFresh(context.Background(), tgt, tt.force)
			if tt.wantOld && (err != nil || token != jwt) {
				t.Fatalf("token=%q err=%v want existing credential", token, err)
			}
			if !tt.wantOld && err == nil {
				t.Fatal("expected error")
			}
			if failures != 1 {
				t.Fatalf("failures=%d want 1", failures)
			}
			raw, _ := store.Get("svc", "acct")
			if loaded, err := Load(raw); err != nil || loaded.RefreshToken != "refresh-new" {
				t.Fatalf("rotated refresh token not kept: %+v err=%v", loaded, err)
			}
			if !tt.wantOld {
				return
			}

			if _, err := mgr.EnsureFresh(context.Background(), tgt, false); err != nil {
				t.Fatal(err)
			}
			if oauthCalls != 1 {
				t.Fatalf("oauth calls=%d want 1 during retry interval", oauthCalls)
			}
			mgr.retryAfter = time.Now().Add(-time.Second)
			if _, err := mgr.EnsureFresh(context.Background(), tgt, false); err != nil {
				t.Fatal(err)
			}
			if oauthCalls != 2 {
				t.Fatalf("oauth calls=%d want 2 after retry interval", oauthCalls)
			}
		})
	}
}

func makeManagerTestJWT(exp time.Time, org string, group int64) string {
	payload, _ := json.Marshal(map[string]any{
		"exp": exp.Unix(),
		"target": map[string]any{
			"type":            "org",
			"org":             org,
			"runner_group_id": group,
		},
	})
	payloadB64 := base64.RawURLEncoding.EncodeToString(payload)
	return "eyJhbGciOiJFUzI1NiJ9." + payloadB64 + ".sig"
}

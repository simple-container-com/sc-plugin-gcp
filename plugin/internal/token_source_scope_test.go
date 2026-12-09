// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeTokenEndpoint answers the service-account token exchange and records the
// scope claim of each signed assertion it receives.
func fakeTokenEndpoint(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var scopes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("token request form: %v", err)
		}
		parts := strings.Split(r.PostForm.Get("assertion"), ".")
		if len(parts) != 3 {
			t.Errorf("token request without a signed assertion")
			http.Error(w, "bad assertion", http.StatusBadRequest)
			return
		}
		payload, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			t.Errorf("assertion payload: %v", err)
		}
		var claims struct {
			Scope string `json:"scope"`
		}
		if err := json.Unmarshal(payload, &claims); err != nil {
			t.Errorf("assertion claims: %v", err)
		}
		scopes = append(scopes, claims.Scope)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"minted","token_type":"Bearer","expires_in":3600}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &scopes
}

func fakeServiceAccountKey(t *testing.T, tokenURI string) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]string{
		"type":           "service_account",
		"project_id":     "proj",
		"private_key_id": "kid",
		"private_key":    string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"client_email":   "deployer@proj.iam.gserviceaccount.com",
		"client_id":      "1",
		"token_uri":      tokenURI,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func mintedScope(t *testing.T, mint func(context.Context) error, scopes *[]string) string {
	t.Helper()
	*scopes = nil
	if err := mint(context.Background()); err != nil {
		t.Fatalf("mint: %v", err)
	}
	if len(*scopes) != 1 {
		t.Fatalf("token requests = %d, want 1", len(*scopes))
	}
	return (*scopes)[0]
}

func TestCaddyPatchTokenCarriesTheEmailScope(t *testing.T) {
	srv, scopes := fakeTokenEndpoint(t)
	key := fakeServiceAccountKey(t, srv.URL)
	keyFile := filepath.Join(t.TempDir(), "adc.json")
	if err := os.WriteFile(keyFile, []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", keyFile)

	cases := []struct {
		name        string
		credentials string
	}{
		{"configured key", key},
		{"ambient credentials", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Negative control: the default token has no email scope, which is why
			// GKE saw the deployer as its numeric ID.
			plain := mintedScope(t, func(ctx context.Context) error {
				ts, err := tokenSource(ctx, tc.credentials)
				if err != nil {
					return err
				}
				_, err = ts.Token()
				return err
			}, scopes)
			if plain != cloudPlatformScope {
				t.Fatalf("default scope = %q, want %q", plain, cloudPlatformScope)
			}

			got := mintedScope(t, func(ctx context.Context) error {
				ts, err := caddyPatchTokenSource(ctx, tc.credentials)
				if err != nil {
					return err
				}
				_, err = ts.Token()
				return err
			}, scopes)
			fields := strings.Fields(got)
			if len(fields) != 2 || !containsScope(fields, cloudPlatformScope) || !containsScope(fields, userinfoEmailScope) {
				t.Fatalf("Caddy patch scope = %q, want cloud-platform and userinfo.email", got)
			}
		})
	}
}

func containsScope(scopes []string, want string) bool {
	for _, s := range scopes {
		if s == want {
			return true
		}
	}
	return false
}

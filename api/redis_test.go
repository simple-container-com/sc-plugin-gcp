// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/simple-container-com/api/pkg/api"
)

func readRedis(t *testing.T, raw map[string]any) *RedisConfig {
	t.Helper()
	res, err := RedisReadConfig(&api.Config{Config: raw})
	if err != nil {
		t.Fatal(err)
	}
	return res.Config.(*RedisConfig)
}

func TestRedisConfig_Security(t *testing.T) {
	for name, tc := range map[string]struct {
		raw       map[string]any
		auth, tls bool
		wantErr   string
	}{
		"unset":            {raw: map[string]any{}},
		"auth":             {raw: map[string]any{"authEnabled": true}, auth: true},
		"explicitly off":   {raw: map[string]any{"authEnabled": false, "transitEncryptionMode": "DISABLED"}},
		"tls":              {raw: map[string]any{"transitEncryptionMode": "SERVER_AUTHENTICATION"}, tls: true},
		"lower case mode":  {raw: map[string]any{"transitEncryptionMode": "server_authentication"}, wantErr: "transitEncryptionMode must be"},
		"unsupported mode": {raw: map[string]any{"transitEncryptionMode": "TLS"}, wantErr: `got "TLS"`},
		"empty mode":       {raw: map[string]any{"transitEncryptionMode": ""}, wantErr: `got ""`},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := readRedis(t, tc.raw)
			err := cfg.Validate()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.UsesAuth() != tc.auth || cfg.UsesTLS() != tc.tls {
				t.Fatalf("auth=%t tls=%t, want %t %t", cfg.UsesAuth(), cfg.UsesTLS(), tc.auth, tc.tls)
			}
		})
	}
}

// SC core serialises the config to send it to the plugin, so an unset field must
// not turn into an explicit value on the way.
func TestRedisConfig_UnsetSecurityFieldsStayAbsentOnTheWire(t *testing.T) {
	b, err := json.Marshal(readRedis(t, map[string]any{"memorySizeGb": 1}))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"authEnabled", "transitEncryptionMode"} {
		if strings.Contains(string(b), k) {
			t.Errorf("%s present in %s", k, b)
		}
	}
	if !strings.Contains(string(b), "memorySizeGb") {
		t.Fatalf("config was not serialised: %s", b)
	}
}

// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestControlPlaneAccess_AuthorizedNetworksWithTheKubeconfigOnIp(t *testing.T) {
	const refused = "authorized network list is empty while the kubeconfig uses the IP endpoint"
	for name, tc := range map[string]struct {
		config  string
		wantErr string
	}{
		"list not managed":                      {config: `{"dnsEndpoint":true}`},
		"null list is not managed":              {config: `{"dnsEndpoint":true,"authorizedNetworks":null}`},
		"empty list":                            {config: `{"dnsEndpoint":true,"authorizedNetworks":[]}`, wantErr: refused},
		"empty list, explicit ip":               {config: `{"dnsEndpoint":true,"kubeconfigEndpoint":"ip","authorizedNetworks":[]}`, wantErr: refused},
		"only allowGcpPublicCidrs false":        {config: `{"dnsEndpoint":true,"allowGcpPublicCidrs":false}`, wantErr: refused},
		"empty list, google addresses admitted": {config: `{"dnsEndpoint":true,"authorizedNetworks":[],"allowGcpPublicCidrs":true}`},
		"empty list, kubeconfig on dns":         {config: `{"dnsEndpoint":true,"kubeconfigEndpoint":"dns","authorizedNetworks":[]}`},
		"filled list":                           {config: `{"dnsEndpoint":true,"authorizedNetworks":[{"cidr":"198.51.100.7/32"}]}`},
	} {
		t.Run(name, func(t *testing.T) {
			var cfg ControlPlaneAccessConfig
			if err := json.Unmarshal([]byte(tc.config), &cfg); err != nil {
				t.Fatal(err)
			}
			err := cfg.Validate()
			if tc.wantErr == "" && err != nil {
				t.Fatalf("expected the config to be accepted, got %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("expected %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestGkeAutopilotResource_CaddyOnDnsNeedsTheAcknowledgement(t *testing.T) {
	const refused = "caddyIdentifierInState: true"
	for name, tc := range map[string]struct {
		config  string
		wantErr string
	}{
		"kubeconfig on dns":               {config: `{"caddy":{},"controlPlaneAccess":{"dnsEndpoint":true,"kubeconfigEndpoint":"dns"}}`, wantErr: refused},
		"ip endpoint off":                 {config: `{"caddy":{},"controlPlaneAccess":{"dnsEndpoint":true,"ipEndpoint":false}}`, wantErr: refused},
		"explicit false":                  {config: `{"caddy":{},"controlPlaneAccess":{"dnsEndpoint":true,"kubeconfigEndpoint":"dns","caddyIdentifierInState":false}}`, wantErr: refused},
		"kubeconfig on dns, acknowledged": {config: `{"caddy":{},"controlPlaneAccess":{"dnsEndpoint":true,"kubeconfigEndpoint":"dns","caddyIdentifierInState":true}}`},
		"ip endpoint off, acknowledged":   {config: `{"caddy":{},"controlPlaneAccess":{"dnsEndpoint":true,"ipEndpoint":false,"caddyIdentifierInState":true}}`},
		"no caddy":                        {config: `{"controlPlaneAccess":{"dnsEndpoint":true,"kubeconfigEndpoint":"dns"}}`},
		"adopted":                         {config: `{"adopt":true,"caddy":{},"controlPlaneAccess":{"dnsEndpoint":true,"kubeconfigEndpoint":"dns"}}`},
		"kubeconfig on ip":                {config: `{"caddy":{},"controlPlaneAccess":{"dnsEndpoint":true}}`},
		"no block":                        {config: `{"caddy":{}}`},
		"the block's own rules still run": {config: `{"caddy":{},"controlPlaneAccess":{"kubeconfigEndpoint":"dns","caddyIdentifierInState":true}}`, wantErr: "dnsEndpoint is not enabled"},
	} {
		t.Run(name, func(t *testing.T) {
			var cfg GkeAutopilotResource
			if err := json.Unmarshal([]byte(tc.config), &cfg); err != nil {
				t.Fatal(err)
			}
			err := cfg.ValidateControlPlaneAccess()
			if tc.wantErr == "" && err != nil {
				t.Fatalf("expected the config to be accepted, got %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("expected %q, got %v", tc.wantErr, err)
			}
		})
	}
}

// Copyright 2025 Daytona Platforms Inc.
// Copyright Cognifyi
// SPDX-License-Identifier: AGPL-3.0

package netrules

import (
	"reflect"
	"testing"
)

func TestEgressChainRules(t *testing.T) {
	tests := []struct {
		name    string
		plan    EgressPlan
		want    [][]string
		wantErr bool
	}{
		{
			name: "deny",
			plan: EgressPlan{Mode: EgressModeDeny},
			want: [][]string{{"-j", "DROP", "-p", "all"}},
		},
		{
			name: "allowlist any port",
			plan: EgressPlan{Mode: EgressModeAllowlist, Rules: []EgressRuleSpec{{Dst: "10.0.0.0/8"}}},
			want: [][]string{
				{"-j", "RETURN", "-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED"},
				{"-j", "RETURN", "-d", "10.0.0.0/8", "-p", "all"},
				{"-j", "DROP", "-p", "all"},
			},
		},
		{
			name: "allowlist single port",
			plan: EgressPlan{Mode: EgressModeAllowlist, Rules: []EgressRuleSpec{{Dst: "1.2.3.4/32", Ports: []int{443}}}},
			want: [][]string{
				{"-j", "RETURN", "-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED"},
				{"-j", "RETURN", "-d", "1.2.3.4/32", "-p", "tcp", "--dport", "443"},
				{"-j", "DROP", "-p", "all"},
			},
		},
		{
			name: "allowlist multiport",
			plan: EgressPlan{Mode: EgressModeAllowlist, Rules: []EgressRuleSpec{{Dst: "1.2.3.4/32", Ports: []int{80, 443}}}},
			want: [][]string{
				{"-j", "RETURN", "-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED"},
				{"-j", "RETURN", "-d", "1.2.3.4/32", "-p", "tcp", "-m", "multiport", "--dports", "80,443"},
				{"-j", "DROP", "-p", "all"},
			},
		},
		{
			name:    "empty destination",
			plan:    EgressPlan{Mode: EgressModeAllowlist, Rules: []EgressRuleSpec{{}}},
			wantErr: true,
		},
		{
			name:    "unknown mode",
			plan:    EgressPlan{Mode: "bogus"},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := egressChainRules(tt.plan)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestEgressNATRules(t *testing.T) {
	hostRules := []EgressHostRule{{Kind: "domain", Pattern: "example.com"}}
	tests := []struct {
		name    string
		plan    EgressPlan
		want    [][]string
		wantErr bool
	}{
		{
			name: "deny installs nothing",
			plan: EgressPlan{Mode: EgressModeDeny},
		},
		{
			name: "allow_all installs nothing",
			plan: EgressPlan{Mode: EgressModeAllowAll},
		},
		{
			name: "allowlist with cidr and host rules",
			plan: EgressPlan{
				Mode:          EgressModeAllowlist,
				Rules:         []EgressRuleSpec{{Dst: "10.0.0.0/8"}},
				HostRules:     hostRules,
				ProxyHTTPPort: 15001,
				ProxyTLSPort:  15002,
			},
			want: [][]string{
				{"-j", "RETURN", "-d", "10.0.0.0/8", "-p", "all"},
				{"-j", "REDIRECT", "-p", "tcp", "--dport", "80", "--to-ports", "15001"},
				{"-j", "REDIRECT", "-p", "tcp", "--dport", "443", "--to-ports", "15002"},
			},
		},
		{
			name: "allowlist cidr port semantics",
			plan: EgressPlan{
				Mode:          EgressModeAllowlist,
				Rules:         []EgressRuleSpec{{Dst: "1.2.3.4/32", Ports: []int{80, 443}}},
				HostRules:     hostRules,
				ProxyHTTPPort: 15001,
				ProxyTLSPort:  15002,
			},
			want: [][]string{
				{"-j", "RETURN", "-d", "1.2.3.4/32", "-p", "tcp", "-m", "multiport", "--dports", "80,443"},
				{"-j", "REDIRECT", "-p", "tcp", "--dport", "80", "--to-ports", "15001"},
				{"-j", "REDIRECT", "-p", "tcp", "--dport", "443", "--to-ports", "15002"},
			},
		},
		{
			name: "allowlist single port cidr",
			plan: EgressPlan{
				Mode:          EgressModeAllowlist,
				Rules:         []EgressRuleSpec{{Dst: "1.2.3.4/32", Ports: []int{443}}},
				HostRules:     hostRules,
				ProxyHTTPPort: 15001,
				ProxyTLSPort:  15002,
			},
			want: [][]string{
				{"-j", "RETURN", "-d", "1.2.3.4/32", "-p", "tcp", "--dport", "443"},
				{"-j", "REDIRECT", "-p", "tcp", "--dport", "80", "--to-ports", "15001"},
				{"-j", "REDIRECT", "-p", "tcp", "--dport", "443", "--to-ports", "15002"},
			},
		},
		{
			name: "invalid http port",
			plan: EgressPlan{
				Mode:          EgressModeAllowlist,
				HostRules:     hostRules,
				ProxyHTTPPort: 0,
				ProxyTLSPort:  15002,
			},
			wantErr: true,
		},
		{
			name: "invalid tls port",
			plan: EgressPlan{
				Mode:          EgressModeAllowlist,
				HostRules:     hostRules,
				ProxyHTTPPort: 15001,
				ProxyTLSPort:  70000,
			},
			wantErr: true,
		},
		{
			name: "empty destination",
			plan: EgressPlan{
				Mode:          EgressModeAllowlist,
				Rules:         []EgressRuleSpec{{}},
				HostRules:     hostRules,
				ProxyHTTPPort: 15001,
				ProxyTLSPort:  15002,
			},
			wantErr: true,
		},
		{
			name:    "unknown mode",
			plan:    EgressPlan{Mode: "bogus"},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := egressNATRules(tt.plan)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

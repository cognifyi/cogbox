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

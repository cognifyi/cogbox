// Copyright 2025 Daytona Platforms Inc.
// Copyright Cognifyi
// SPDX-License-Identifier: AGPL-3.0

package egress

import (
	"reflect"
	"strings"
	"testing"

	"github.com/cognifyi/cogbox/runner/pkg/api/dto"
	"github.com/cognifyi/cogbox/runner/pkg/netrules"
)

func boolPtr(v bool) *bool    { return &v }
func strPtr(v string) *string { return &v }

func TestValidate(t *testing.T) {
	tests := []struct {
		name    string
		policy  *dto.EgressPolicyDTO
		wantErr string
	}{
		{name: "nil", policy: nil},
		{name: "deny", policy: &dto.EgressPolicyDTO{Mode: ModeDeny}},
		{name: "allow_all", policy: &dto.EgressPolicyDTO{Mode: ModeAllowAll}},
		{name: "empty mode", policy: &dto.EgressPolicyDTO{}, wantErr: "mode is required"},
		{name: "bad mode", policy: &dto.EgressPolicyDTO{Mode: "open"}, wantErr: "invalid egress policy mode"},
		{
			name: "valid cidr",
			policy: &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
				{Kind: KindCIDR, Pattern: "10.0.0.0/8", Ports: []int{443}},
			}},
		},
		{
			name: "invalid cidr",
			policy: &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
				{Kind: KindCIDR, Pattern: "not-a-cidr"},
			}},
			wantErr: "invalid cidr",
		},
		{
			name: "ipv6 cidr rejected",
			policy: &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
				{Kind: KindCIDR, Pattern: "2001:db8::/32"},
			}},
			wantErr: "not IPv4",
		},
		{
			name: "valid domain_suffix",
			policy: &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
				{Kind: KindDomainSuffix, Pattern: "example.com", Ports: []int{443}},
			}},
		},
		{
			name: "wildcard domain accepted",
			policy: &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
				{Kind: KindDomain, Pattern: "*.example.com"},
			}},
		},
		{
			name: "invalid domain_suffix",
			policy: &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
				{Kind: KindDomainSuffix, Pattern: "bad_host!"},
			}},
			wantErr: "invalid domain",
		},
		{
			name: "invalid domain",
			policy: &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
				{Kind: KindDomain, Pattern: "bad_host!"},
			}},
			wantErr: "invalid domain",
		},
		{
			name: "domain allows 80/443",
			policy: &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
				{Kind: KindDomain, Pattern: "example.com", Ports: []int{80, 443}},
			}},
		},
		{
			name: "domain rejects other ports",
			policy: &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
				{Kind: KindDomain, Pattern: "example.com", Ports: []int{3306}},
			}},
			wantErr: ErrDomainPortsUnsupported,
		},
		{
			name: "cidr keeps arbitrary ports",
			policy: &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
				{Kind: KindCIDR, Pattern: "10.0.0.0/8", Ports: []int{3306}},
			}},
		},
		{
			name: "invalid port",
			policy: &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
				{Kind: KindCIDR, Pattern: "10.0.0.0/8", Ports: []int{0}},
			}},
			wantErr: "invalid port",
		},
		{
			name:    "too many rules",
			policy:  &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: make([]dto.EgressRuleDTO, MaxRules+1)},
			wantErr: "maximum",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Validate(tt.policy)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestEffectivePolicy(t *testing.T) {
	explicit := &dto.EgressPolicyDTO{Mode: ModeAllowAll}
	tests := []struct {
		name   string
		policy *dto.EgressPolicyDTO
		legacy LegacyPolicy
		want   *dto.EgressPolicyDTO
	}{
		{
			name:   "explicit wins",
			policy: explicit,
			legacy: LegacyPolicy{NetworkBlockAll: boolPtr(true)},
			want:   explicit,
		},
		{
			name:   "block all",
			legacy: LegacyPolicy{NetworkBlockAll: boolPtr(true)},
			want:   &dto.EgressPolicyDTO{Mode: ModeDeny},
		},
		{
			name:   "cidr allowlist",
			legacy: LegacyPolicy{NetworkAllowList: strPtr("10.0.0.0/8, 192.168.0.0/16")},
			want: &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
				{Kind: KindCIDR, Pattern: "10.0.0.0/8"},
				{Kind: KindCIDR, Pattern: "192.168.0.0/16"},
			}},
		},
		{
			name:   "domain allowlist",
			legacy: LegacyPolicy{DomainAllowList: strPtr("example.com")},
			want: &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
				{Kind: KindDomain, Pattern: "example.com"},
			}},
		},
		{
			name:   "wildcard domain becomes suffix",
			legacy: LegacyPolicy{DomainAllowList: strPtr("*.example.com")},
			want: &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
				{Kind: KindDomainSuffix, Pattern: "example.com"},
			}},
		},
		{
			name:   "explicitly unblocked",
			legacy: LegacyPolicy{NetworkBlockAll: boolPtr(false)},
			want:   &dto.EgressPolicyDTO{Mode: ModeAllowAll},
		},
		{
			name:   "unblocked with cidr list",
			legacy: LegacyPolicy{NetworkBlockAll: boolPtr(false), NetworkAllowList: strPtr("10.0.0.0/8")},
			want: &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
				{Kind: KindCIDR, Pattern: "10.0.0.0/8"},
			}},
		},
		{
			name:   "nothing means deny",
			legacy: LegacyPolicy{},
			want:   &dto.EgressPolicyDTO{Mode: ModeDeny},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := EffectivePolicy(tt.policy, tt.legacy)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestCompile(t *testing.T) {
	tests := []struct {
		name    string
		policy  *dto.EgressPolicyDTO
		want    netrules.EgressPlan
		wantErr string
	}{
		{
			name: "nil is deny",
			want: netrules.EgressPlan{Mode: netrules.EgressModeDeny},
		},
		{
			name:   "allow all",
			policy: &dto.EgressPolicyDTO{Mode: ModeAllowAll},
			want:   netrules.EgressPlan{Mode: netrules.EgressModeAllowAll},
		},
		{
			name: "cidr and domain",
			policy: &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
				{Kind: KindCIDR, Pattern: "10.0.0.1/8", Ports: []int{443}},
				{Kind: KindDomain, Pattern: "Example.com.", Ports: []int{80, 443}},
			}},
			want: netrules.EgressPlan{Mode: netrules.EgressModeAllowlist,
				Rules: []netrules.EgressRuleSpec{
					{Dst: "10.0.0.0/8", Ports: []int{443}},
				},
				HostRules: []netrules.EgressHostRule{
					{Kind: KindDomain, Pattern: "example.com", Ports: []int{80, 443}},
				},
			},
		},
		{
			name: "domain_suffix lands in host rules",
			policy: &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
				{Kind: KindDomainSuffix, Pattern: "example.com"},
			}},
			want: netrules.EgressPlan{Mode: netrules.EgressModeAllowlist,
				HostRules: []netrules.EgressHostRule{
					{Kind: KindDomainSuffix, Pattern: "example.com"},
				},
			},
		},
		{
			name: "wildcard domain normalizes to suffix",
			policy: &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
				{Kind: KindDomain, Pattern: "*.Example.com."},
			}},
			want: netrules.EgressPlan{Mode: netrules.EgressModeAllowlist,
				HostRules: []netrules.EgressHostRule{
					{Kind: KindDomainSuffix, Pattern: "example.com"},
				},
			},
		},
		{
			name: "domain_port_other_than_80_443_fails",
			policy: &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
				{Kind: KindDomain, Pattern: "example.com", Ports: []int{3306}},
			}},
			wantErr: ErrDomainPortsUnsupported,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Compile(tt.policy)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("got %v, want error containing %q", err, tt.wantErr)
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

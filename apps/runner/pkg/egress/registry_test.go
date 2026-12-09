// Copyright 2025 Daytona Platforms Inc.
// Copyright Cognifyi
// SPDX-License-Identifier: AGPL-3.0

package egress

import (
	"testing"

	"github.com/cognifyi/cogbox/runner/pkg/api/dto"
)

func TestRegistrySetLookupRemove(t *testing.T) {
	registry := NewRegistry()
	policy := &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
		{Kind: KindDomain, Pattern: "example.com", Ports: []int{443}},
	}}
	registry.Set("sbx-1", "172.17.0.2", policy)

	got, ok := registry.Lookup("172.17.0.2")
	if !ok {
		t.Fatalf("expected policy for registered source IP")
	}
	if got.Mode != ModeAllowlist || len(got.Rules) != 1 || got.Rules[0].Pattern != "example.com" {
		t.Fatalf("unexpected policy: %#v", got)
	}

	if _, ok := registry.Lookup("172.17.0.3"); ok {
		t.Fatalf("unexpected policy for unknown source IP")
	}

	registry.RemoveSandbox("sbx-1")
	if _, ok := registry.Lookup("172.17.0.2"); ok {
		t.Fatalf("expected policy to be removed")
	}
}

func TestRegistrySetDropsPreviousAddress(t *testing.T) {
	registry := NewRegistry()
	registry.Set("sbx-1", "172.17.0.2", &dto.EgressPolicyDTO{Mode: ModeDeny})
	registry.Set("sbx-1", "172.17.0.7", &dto.EgressPolicyDTO{Mode: ModeDeny})

	if _, ok := registry.Lookup("172.17.0.2"); ok {
		t.Fatalf("registry kept the sandbox's previous address")
	}
	if _, ok := registry.Lookup("172.17.0.7"); !ok {
		t.Fatalf("registry lost the sandbox's current address")
	}
}

func TestRegistryRemoveOnlyMatchingSandbox(t *testing.T) {
	registry := NewRegistry()
	registry.Set("sbx-1", "172.17.0.2", &dto.EgressPolicyDTO{Mode: ModeDeny})
	registry.Set("sbx-2", "172.17.0.3", &dto.EgressPolicyDTO{Mode: ModeDeny})

	registry.RemoveSandbox("sbx-1")
	if _, ok := registry.Lookup("172.17.0.2"); ok {
		t.Fatalf("expected sbx-1 policy to be removed")
	}
	if _, ok := registry.Lookup("172.17.0.3"); !ok {
		t.Fatalf("expected sbx-2 policy to remain")
	}
}

func TestRegistryIsImmutable(t *testing.T) {
	registry := NewRegistry()
	policy := &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
		{Kind: KindDomain, Pattern: "example.com", Ports: []int{443}},
	}}
	registry.Set("sbx-1", "172.17.0.2", policy)

	// Mutating the caller's policy must not affect the registry.
	policy.Mode = ModeAllowAll
	policy.Rules[0].Pattern = "evil.example"
	policy.Rules[0].Ports[0] = 80

	got, ok := registry.Lookup("172.17.0.2")
	if !ok || got.Mode != ModeAllowlist || got.Rules[0].Pattern != "example.com" || got.Rules[0].Ports[0] != 443 {
		t.Fatalf("registry state was mutated through the caller's policy: %#v", got)
	}

	// Mutating a looked-up policy must not affect the registry either.
	got.Mode = ModeDeny
	got.Rules[0].Pattern = "evil.example"
	again, _ := registry.Lookup("172.17.0.2")
	if again.Mode != ModeAllowlist || again.Rules[0].Pattern != "example.com" {
		t.Fatalf("registry state was mutated through a lookup result: %#v", again)
	}
}

func TestRegistryIgnoresEmptySourceIP(t *testing.T) {
	registry := NewRegistry()
	registry.Set("sbx-1", "", &dto.EgressPolicyDTO{Mode: ModeAllowAll})
	if _, ok := registry.Lookup(""); ok {
		t.Fatalf("empty source IP must not be registered")
	}
}

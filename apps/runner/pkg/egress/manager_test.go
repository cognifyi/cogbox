// Copyright 2025 Daytona Platforms Inc.
// Copyright Cognifyi
// SPDX-License-Identifier: AGPL-3.0

package egress

import (
	"context"
	"errors"
	"testing"

	"github.com/cognifyi/cogbox/runner/pkg/api/dto"
	"github.com/cognifyi/cogbox/runner/pkg/netrules"
)

type fakeEnforcer struct {
	plans    map[string]netrules.EgressPlan
	deleted  []string
	applyErr error
}

func newFakeEnforcer() *fakeEnforcer {
	return &fakeEnforcer{plans: make(map[string]netrules.EgressPlan)}
}

func (f *fakeEnforcer) SetEgressRules(name string, sourceIp string, plan netrules.EgressPlan) error {
	if f.applyErr != nil {
		return f.applyErr
	}
	f.plans[name] = plan
	return nil
}

func (f *fakeEnforcer) DeleteNetworkRules(name string) error {
	f.deleted = append(f.deleted, name)
	delete(f.plans, name)
	return nil
}

func newTestManager(t *testing.T, enforcer Enforcer) *Manager {
	t.Helper()
	m, err := NewManager(ManagerConfig{StateDir: t.TempDir(), Enforcer: enforcer})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	return m
}

func TestManagerApplyPersistAndReapply(t *testing.T) {
	enforcer := newFakeEnforcer()
	m := newTestManager(t, enforcer)
	ctx := context.Background()

	policy := &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
		{Kind: KindCIDR, Pattern: "10.0.0.0/8", Ports: []int{443}},
	}}
	if err := m.Apply(ctx, "sbx-1", "abc123def456", "172.17.0.2", policy); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	got := enforcer.plans["abc123def456"]
	if got.Mode != netrules.EgressModeAllowlist || len(got.Rules) != 1 || got.Rules[0].Dst != "10.0.0.0/8" {
		t.Fatalf("unexpected applied plan: %#v", got)
	}
	if got.ProxyHTTPPort != defaultProxyHTTPPort || got.ProxyTLSPort != defaultProxyTLSPort {
		t.Fatalf("unexpected proxy ports: %#v", got)
	}

	stored, err := m.Get("sbx-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if stored == nil || stored.Mode != ModeAllowlist {
		t.Fatalf("unexpected stored policy: %#v", stored)
	}

	delete(enforcer.plans, "abc123def456")
	applied, err := m.Reapply(ctx, "sbx-1", "abc123def456", "172.17.0.3")
	if err != nil {
		t.Fatalf("Reapply: %v", err)
	}
	if !applied {
		t.Fatalf("expected policy to be reapplied")
	}
	if _, ok := enforcer.plans["abc123def456"]; !ok {
		t.Fatalf("policy was not re-applied to the enforcer")
	}
}

func TestManagerReapplyWithoutPolicy(t *testing.T) {
	m := newTestManager(t, newFakeEnforcer())
	applied, err := m.Reapply(context.Background(), "nosuch", "nosuchchain", "172.17.0.2")
	if err != nil {
		t.Fatalf("Reapply: %v", err)
	}
	if applied {
		t.Fatalf("expected no policy to be applied")
	}
}

func TestManagerApplyFailClosed(t *testing.T) {
	enforcer := newFakeEnforcer()
	enforcer.applyErr = errors.New("iptables down")
	m := newTestManager(t, enforcer)

	err := m.Apply(context.Background(), "abc", "abcchain", "172.17.0.2", &dto.EgressPolicyDTO{Mode: ModeDeny})
	if err == nil {
		t.Fatalf("expected apply error to propagate")
	}
	if _, err := m.Get("abc"); err != nil {
		t.Fatalf("Get: %v", err)
	}
}

func TestManagerApplyInvalidPolicyFailsBeforeEnforcer(t *testing.T) {
	enforcer := newFakeEnforcer()
	m := newTestManager(t, enforcer)

	err := m.Apply(context.Background(), "abc", "abcchain", "172.17.0.2", &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
		{Kind: KindDomainSuffix, Pattern: "bad_host!"},
	}})
	if err == nil {
		t.Fatalf("expected validation error")
	}
	if len(enforcer.plans) != 0 {
		t.Fatalf("enforcer must not be called for an invalid policy")
	}
}

func TestManagerRemove(t *testing.T) {
	enforcer := newFakeEnforcer()
	m := newTestManager(t, enforcer)
	ctx := context.Background()

	policy := &dto.EgressPolicyDTO{Mode: ModeDeny}
	if err := m.Apply(ctx, "abc", "abcchain", "172.17.0.2", policy); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if err := m.Remove("abc", "abcchain"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if len(enforcer.deleted) != 1 || enforcer.deleted[0] != "abcchain" {
		t.Fatalf("expected chain removal, got %#v", enforcer.deleted)
	}
	stored, err := m.Get("abc")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if stored != nil {
		t.Fatalf("expected persisted policy to be removed")
	}
}

func TestManagerApplyNilIsDeny(t *testing.T) {
	enforcer := newFakeEnforcer()
	m := newTestManager(t, enforcer)

	if err := m.Apply(context.Background(), "abc", "abcchain", "172.17.0.2", nil); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if got := enforcer.plans["abcchain"]; got.Mode != netrules.EgressModeDeny {
		t.Fatalf("expected deny plan, got %#v", got)
	}
	stored, err := m.Get("abc")
	if err != nil || stored == nil || stored.Mode != ModeDeny {
		t.Fatalf("expected persisted deny policy, got %#v err %v", stored, err)
	}
}

func TestManagerPersistWithoutApply(t *testing.T) {
	enforcer := newFakeEnforcer()
	m := newTestManager(t, enforcer)

	if err := m.Persist("sbx-skipstart", &dto.EgressPolicyDTO{Mode: ModeDeny}); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	if len(enforcer.plans) != 0 {
		t.Fatalf("Persist must not install rules before the container starts")
	}
	stored, err := m.Get("sbx-skipstart")
	if err != nil || stored == nil || stored.Mode != ModeDeny {
		t.Fatalf("expected persisted deny policy, got %#v err %v", stored, err)
	}
	if _, ok := m.Registry().Lookup("172.17.0.2"); ok {
		t.Fatalf("Persist must not register a policy without a source IP")
	}
}

func TestManagerRestoreRegistersRunningSandboxes(t *testing.T) {
	enforcer := newFakeEnforcer()
	m := newTestManager(t, enforcer)
	ctx := context.Background()

	policy := &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
		{Kind: KindDomain, Pattern: "example.com", Ports: []int{443}},
	}}
	// Persisted by a previous process; the registry is empty after a restart.
	if err := m.Persist("sbx-1", policy); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	if err := m.Persist("sbx-stopped", &dto.EgressPolicyDTO{Mode: ModeDeny}); err != nil {
		t.Fatalf("Persist: %v", err)
	}

	err := m.Restore(ctx, func(sandboxID string) (string, string, bool) {
		if sandboxID == "sbx-1" {
			return "chain1", "172.17.0.2", true
		}
		return "", "", false
	})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}

	registered, ok := m.Registry().Lookup("172.17.0.2")
	if !ok || registered.Mode != ModeAllowlist || len(registered.Rules) != 1 {
		t.Fatalf("expected restored policy in registry, got %#v ok=%v", registered, ok)
	}
	if len(enforcer.plans) != 1 {
		t.Fatalf("expected exactly the running sandbox to be reapplied, got %#v", enforcer.plans)
	}
	if _, ok := enforcer.plans["chain1"]; !ok {
		t.Fatalf("expected rules to be reapplied for the running sandbox")
	}
}

func TestManagerRegistryLifecycle(t *testing.T) {
	enforcer := newFakeEnforcer()
	m := newTestManager(t, enforcer)
	ctx := context.Background()

	policy := &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: []dto.EgressRuleDTO{
		{Kind: KindDomain, Pattern: "example.com", Ports: []int{443}},
	}}
	if err := m.Apply(ctx, "sbx-1", "chain1", "172.17.0.2", policy); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	registered, ok := m.Registry().Lookup("172.17.0.2")
	if !ok || registered.Mode != ModeAllowlist || len(registered.Rules) != 1 {
		t.Fatalf("expected policy in registry, got %#v ok=%v", registered, ok)
	}

	if err := m.Remove("sbx-1", "chain1"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, ok := m.Registry().Lookup("172.17.0.2"); ok {
		t.Fatalf("Remove must unregister the sandbox policy")
	}
}

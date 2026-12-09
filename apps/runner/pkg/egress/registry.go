// Copyright 2025 Daytona Platforms Inc.
// Copyright Cognifyi
// SPDX-License-Identifier: AGPL-3.0

package egress

import (
	"sync"

	"github.com/cognifyi/cogbox/runner/pkg/api/dto"
)

// Registry maps a sandbox source IP (the address the proxy sees as
// RemoteAddr) to the policy currently in force for that sandbox. The egress
// proxy reads from it on every connection, so Set and Lookup always copy the
// policy to keep callers from mutating shared state.
type Registry struct {
	mu      sync.RWMutex
	entries map[string]registryEntry
}

type registryEntry struct {
	sandboxID string
	policy    *dto.EgressPolicyDTO
}

func NewRegistry() *Registry {
	return &Registry{entries: make(map[string]registryEntry)}
}

// Set records the policy for a sandbox at the given source IP. An empty source
// IP is ignored: the proxy can never match it.
func (r *Registry) Set(sandboxID, sourceIP string, policy *dto.EgressPolicyDTO) {
	if sourceIP == "" {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	// A restarted sandbox gets a new address; drop the old one so a sandbox that
	// later reuses it cannot inherit this policy before it registers its own.
	for ip, entry := range r.entries {
		if entry.sandboxID == sandboxID && ip != sourceIP {
			delete(r.entries, ip)
		}
	}
	r.entries[sourceIP] = registryEntry{sandboxID: sandboxID, policy: clonePolicy(policy)}
}

// RemoveSandbox deletes every entry belonging to the sandbox. It is used on
// teardown when the source IP may already be unknown.
func (r *Registry) RemoveSandbox(sandboxID string) {
	if sandboxID == "" {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for ip, entry := range r.entries {
		if entry.sandboxID == sandboxID {
			delete(r.entries, ip)
		}
	}
}

// Lookup returns a copy of the policy registered for the source IP.
func (r *Registry) Lookup(sourceIP string) (*dto.EgressPolicyDTO, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	entry, ok := r.entries[sourceIP]
	if !ok {
		return nil, false
	}
	return clonePolicy(entry.policy), true
}

func clonePolicy(policy *dto.EgressPolicyDTO) *dto.EgressPolicyDTO {
	if policy == nil {
		return nil
	}

	out := &dto.EgressPolicyDTO{Mode: policy.Mode}
	if policy.Rules != nil {
		out.Rules = make([]dto.EgressRuleDTO, len(policy.Rules))
		for i, rule := range policy.Rules {
			out.Rules[i] = dto.EgressRuleDTO{
				Kind:    rule.Kind,
				Pattern: rule.Pattern,
				Ports:   clonePorts(rule.Ports),
			}
		}
	}
	return out
}

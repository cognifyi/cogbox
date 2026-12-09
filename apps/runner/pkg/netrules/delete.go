// Copyright 2025 Daytona Platforms Inc.
// Copyright Cognifyi
// SPDX-License-Identifier: AGPL-3.0

package netrules

import "strings"

// DeleteNetworkRules completely removes network rules for a container
func (manager *NetRulesManager) DeleteNetworkRules(name string) error {
	// Add prefix to chain name
	chainName := formatChainName(name)

	manager.mu.Lock()
	defer manager.mu.Unlock()

	// First unassign the rules from the container (atomic within the same mutex)
	rules, err := manager.ipt.List("filter", "DOCKER-USER")
	if err != nil {
		return err
	}

	// Find and remove rules that reference our chain
	for _, rule := range rules {
		if strings.Contains(rule, chainName) {
			// Parse the rule to extract arguments
			args, err := ParseRuleArguments(rule)
			if err != nil {
				// Skip malformed rules
				continue
			}

			if err := manager.ipt.Delete("filter", "DOCKER-USER", args...); err != nil {
				return err
			}
		}
	}

	// Then delete the chain and all its rules. A missing chain means the rules
	// were already torn down; treat it as success so cleanup is idempotent.
	if err := swallowMissingRule(manager.ipt.ClearAndDeleteChain("filter", chainName)); err != nil {
		return err
	}

	// Egress host rules install a same-named nat redirect chain; remove it too.
	// Missing chains/rules are swallowed, so non-egress sandboxes are unaffected.
	return manager.removeEgressNATLocked(chainName)
}

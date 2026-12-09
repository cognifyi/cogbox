// Copyright 2025 Daytona Platforms Inc.
// Copyright Cognifyi
// SPDX-License-Identifier: AGPL-3.0

package netrules

import (
	"fmt"
	"strconv"
	"strings"
)

// Egress enforcement modes understood by SetEgressRules.
const (
	EgressModeDeny      = "deny"
	EgressModeAllowlist = "allowlist"
	EgressModeAllowAll  = "allow_all"
)

// EgressPlan is a compiled, resolution-free egress policy. Dst is a CIDR (or a
// resolved /32); an empty Ports slice means any port.
type EgressPlan struct {
	Mode  string
	Rules []EgressRuleSpec
}

type EgressRuleSpec struct {
	Dst   string
	Ports []int
}

// SetEgressRules replaces the sandbox chain with the given plan and (re)assigns
// it at DOCKER-USER position 1. The COGBOX-SB- prefix and source-IP jump shape
// stay identical to SetNetworkRules so existing teardown paths keep working.
func (manager *NetRulesManager) SetEgressRules(name string, sourceIp string, plan EgressPlan) error {
	chainName := formatChainName(name)

	manager.mu.Lock()
	defer manager.mu.Unlock()

	if plan.Mode == EgressModeAllowAll {
		return manager.removeEgressChainLocked(chainName)
	}

	rules, err := egressChainRules(plan)
	if err != nil {
		return err
	}

	err = manager.ipt.NewChain("filter", chainName)
	if err != nil && !strings.Contains(err.Error(), "Chain already exists") {
		return err
	}

	if err := manager.ipt.ClearChain("filter", chainName); err != nil {
		return err
	}

	for _, ruleArgs := range rules {
		if err := manager.ipt.AppendUnique("filter", chainName, ruleArgs...); err != nil {
			return err
		}
	}

	return manager.ipt.InsertUnique("filter", "DOCKER-USER", 1, "-j", chainName, "-s", sourceIp, "-p", "all")
}

// removeEgressChainLocked unassigns the chain from DOCKER-USER and deletes it.
// Missing chains/rules are treated as already removed. Caller holds manager.mu.
func (manager *NetRulesManager) removeEgressChainLocked(chainName string) error {
	rules, err := manager.ipt.List("filter", "DOCKER-USER")
	if err != nil {
		return err
	}

	for _, rule := range rules {
		if !strings.Contains(rule, chainName) {
			continue
		}
		args, err := ParseRuleArguments(rule)
		if err != nil {
			continue
		}
		if err := swallowMissingRule(manager.ipt.Delete("filter", "DOCKER-USER", args...)); err != nil {
			return err
		}
	}

	return swallowMissingRule(manager.ipt.ClearAndDeleteChain("filter", chainName))
}

// egressChainRules builds the in-chain rule arguments for a plan.
func egressChainRules(plan EgressPlan) ([][]string, error) {
	switch plan.Mode {
	case EgressModeDeny:
		return [][]string{{"-j", "DROP", "-p", "all"}}, nil
	case EgressModeAllowlist:
		// Reply traffic must not be dropped: only new outbound connections are
		// subject to the allowlist.
		rules := [][]string{{"-j", "RETURN", "-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED"}}
		for _, rule := range plan.Rules {
			if rule.Dst == "" {
				return nil, fmt.Errorf("egress rule has an empty destination")
			}
			args := []string{"-j", "RETURN", "-d", rule.Dst}
			if len(rule.Ports) == 0 {
				args = append(args, "-p", "all")
			} else {
				args = append(args, "-p", "tcp")
				if len(rule.Ports) == 1 {
					args = append(args, "--dport", strconv.Itoa(rule.Ports[0]))
				} else {
					ports := make([]string, len(rule.Ports))
					for i, p := range rule.Ports {
						ports[i] = strconv.Itoa(p)
					}
					args = append(args, "-m", "multiport", "--dports", strings.Join(ports, ","))
				}
			}
			rules = append(rules, args)
		}
		rules = append(rules, []string{"-j", "DROP", "-p", "all"})
		return rules, nil
	default:
		return nil, fmt.Errorf("unsupported egress mode %q", plan.Mode)
	}
}

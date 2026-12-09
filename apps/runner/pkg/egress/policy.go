// Copyright 2025 Daytona Platforms Inc.
// Copyright Cognifyi
// SPDX-License-Identifier: AGPL-3.0

package egress

import (
	"fmt"
	"net"
	"strings"

	"github.com/cognifyi/cogbox/runner/pkg/api/dto"
	"github.com/cognifyi/cogbox/runner/pkg/netrules"
)

// Policy modes, matching netrules.EgressMode*.
const (
	ModeDeny      = netrules.EgressModeDeny
	ModeAllowlist = netrules.EgressModeAllowlist
	ModeAllowAll  = netrules.EgressModeAllowAll
)

// Rule kinds accepted in an EgressPolicyDTO.
const (
	KindDomain       = "domain"
	KindDomainSuffix = "domain_suffix"
	KindCIDR         = "cidr"
)

const MaxRules = 16

// MaxPortsPerRule matches iptables' multiport limit, so one rule always maps
// to one `-m multiport --dports` match.
const MaxPortsPerRule = 15

// Domain/suffix rules are enforced by the transparent egress proxy; any other
// port must use a cidr rule.
const ErrDomainPortsUnsupported = "domain rules support ports 80/443 only; use a cidr rule for other ports"

// LegacyPolicy carries the pre-existing network fields that the runner still
// accepts when EgressPolicy is absent.
type LegacyPolicy struct {
	NetworkBlockAll  *bool
	NetworkAllowList *string
	DomainAllowList  *string
}

// EffectivePolicy returns the policy to enforce. An explicit EgressPolicy wins
// over the legacy fields. When neither is provided the result is default-deny,
// never allow-all.
func EffectivePolicy(policy *dto.EgressPolicyDTO, legacy LegacyPolicy) *dto.EgressPolicyDTO {
	if policy != nil {
		return policy
	}

	if legacy.NetworkBlockAll != nil && *legacy.NetworkBlockAll {
		return &dto.EgressPolicyDTO{Mode: ModeDeny}
	}

	var rules []dto.EgressRuleDTO
	if legacy.NetworkAllowList != nil {
		for _, cidr := range splitList(*legacy.NetworkAllowList) {
			rules = append(rules, dto.EgressRuleDTO{Kind: KindCIDR, Pattern: cidr})
		}
	}
	if legacy.DomainAllowList != nil {
		for _, domain := range splitList(*legacy.DomainAllowList) {
			if suffix, ok := strings.CutPrefix(domain, "*."); ok {
				rules = append(rules, dto.EgressRuleDTO{Kind: KindDomainSuffix, Pattern: suffix})
			} else {
				rules = append(rules, dto.EgressRuleDTO{Kind: KindDomain, Pattern: domain})
			}
		}
	}

	if len(rules) == 0 {
		// An explicit false with no allow list is an unrestricted sandbox; the
		// control plane sends it on normal creates, so defaulting to deny here
		// would cut off every sandbox the moment enforcement is enabled.
		if legacy.NetworkBlockAll != nil {
			return &dto.EgressPolicyDTO{Mode: ModeAllowAll}
		}
		return &dto.EgressPolicyDTO{Mode: ModeDeny}
	}
	return &dto.EgressPolicyDTO{Mode: ModeAllowlist, Rules: rules}
}

// Validate checks the shape of a policy independent of DNS resolution.
func Validate(policy *dto.EgressPolicyDTO) error {
	if policy == nil {
		return nil
	}

	switch policy.Mode {
	case ModeDeny, ModeAllowlist, ModeAllowAll:
	case "":
		return fmt.Errorf("egress policy mode is required")
	default:
		return fmt.Errorf("invalid egress policy mode %q", policy.Mode)
	}

	if len(policy.Rules) > MaxRules {
		return fmt.Errorf("egress policy has %d rules, maximum is %d", len(policy.Rules), MaxRules)
	}
	for i, rule := range policy.Rules {
		if len(rule.Ports) > MaxPortsPerRule {
			return fmt.Errorf("egress rule %d has %d ports, maximum is %d", i, len(rule.Ports), MaxPortsPerRule)
		}
	}

	for i, rule := range policy.Rules {
		if err := validateRule(rule); err != nil {
			return fmt.Errorf("egress rule %d: %w", i, err)
		}
	}
	return nil
}

func validateRule(rule dto.EgressRuleDTO) error {
	if rule.Pattern == "" {
		return fmt.Errorf("pattern is required")
	}

	switch rule.Kind {
	case KindCIDR:
		ip, ipNet, err := net.ParseCIDR(rule.Pattern)
		if err != nil {
			return fmt.Errorf("invalid cidr %q: %w", rule.Pattern, err)
		}
		if ip.To4() == nil || ipNet.IP.To4() == nil {
			return fmt.Errorf("cidr %q is not IPv4", rule.Pattern)
		}
	case KindDomainSuffix:
		if !validHostname(strings.TrimPrefix(rule.Pattern, "*.")) {
			return fmt.Errorf("invalid domain %q", rule.Pattern)
		}
		if err := validateDomainPorts(rule.Ports); err != nil {
			return err
		}
	case KindDomain:
		if !validHostname(strings.TrimPrefix(rule.Pattern, "*.")) {
			return fmt.Errorf("invalid domain %q", rule.Pattern)
		}
		if err := validateDomainPorts(rule.Ports); err != nil {
			return err
		}
	default:
		return fmt.Errorf("invalid kind %q", rule.Kind)
	}

	for _, port := range rule.Ports {
		if port < 1 || port > 65535 {
			return fmt.Errorf("invalid port %d", port)
		}
	}
	return nil
}

// Compile validates a policy and produces a netrules.EgressPlan. CIDR rules are
// enforced by iptables; domain and domain_suffix rules become HostRules that the
// transparent egress proxy enforces. A "*.example.com" domain rule normalizes to
// a domain_suffix rule.
func Compile(policy *dto.EgressPolicyDTO) (netrules.EgressPlan, error) {
	if policy == nil {
		return netrules.EgressPlan{Mode: netrules.EgressModeDeny}, nil
	}
	if err := Validate(policy); err != nil {
		return netrules.EgressPlan{}, err
	}

	switch policy.Mode {
	case ModeDeny:
		return netrules.EgressPlan{Mode: netrules.EgressModeDeny}, nil
	case ModeAllowAll:
		return netrules.EgressPlan{Mode: netrules.EgressModeAllowAll}, nil
	}

	plan := netrules.EgressPlan{Mode: netrules.EgressModeAllowlist}
	seen := make(map[string]struct{})

	addRule := func(dst string, ports []int) {
		key := dst
		if len(ports) > 0 {
			key = fmt.Sprintf("%s|%v", dst, ports)
		}
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		plan.Rules = append(plan.Rules, netrules.EgressRuleSpec{Dst: dst, Ports: clonePorts(ports)})
	}

	seenHosts := make(map[string]struct{})

	addHostRule := func(kind, pattern string, ports []int) {
		key := fmt.Sprintf("%s|%s|%v", kind, pattern, ports)
		if _, exists := seenHosts[key]; exists {
			return
		}
		seenHosts[key] = struct{}{}
		plan.HostRules = append(plan.HostRules, netrules.EgressHostRule{Kind: kind, Pattern: pattern, Ports: clonePorts(ports)})
	}

	for _, rule := range policy.Rules {
		switch rule.Kind {
		case KindCIDR:
			_, ipNet, err := net.ParseCIDR(rule.Pattern)
			if err != nil {
				return netrules.EgressPlan{}, err
			}
			addRule(ipNet.String(), rule.Ports)
		case KindDomain, KindDomainSuffix:
			kind := rule.Kind
			pattern := strings.ToLower(strings.TrimSuffix(rule.Pattern, "."))
			if suffix, ok := strings.CutPrefix(pattern, "*."); ok {
				kind = KindDomainSuffix
				pattern = suffix
			}
			addHostRule(kind, pattern, rule.Ports)
		default:
			return netrules.EgressPlan{}, fmt.Errorf("unsupported rule kind %q", rule.Kind)
		}
	}

	return plan, nil
}

func clonePorts(ports []int) []int {
	if ports == nil {
		return nil
	}
	out := make([]int, len(ports))
	copy(out, ports)
	return out
}

func splitList(value string) []string {
	var out []string
	for _, part := range strings.Split(value, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func validateDomainPorts(ports []int) error {
	for _, port := range ports {
		if port != 80 && port != 443 {
			return fmt.Errorf("%s", ErrDomainPortsUnsupported)
		}
	}
	return nil
}

func validHostname(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if host == "" || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' {
				continue
			}
			return false
		}
	}
	return true
}

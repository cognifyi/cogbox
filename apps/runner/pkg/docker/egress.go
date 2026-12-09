// Copyright 2025 Daytona Platforms Inc.
// Copyright Cognifyi
// SPDX-License-Identifier: AGPL-3.0

package docker

import (
	"context"

	"github.com/cognifyi/cogbox/runner/pkg/api/dto"
	"github.com/cognifyi/cogbox/runner/pkg/egress"
)

// applyEgressPolicy maps legacy network fields to a policy when needed and
// applies it synchronously. sandboxID is the stable key; chainKey is the short
// container ID. Callers must check egressEnforced() first.
func (d *DockerClient) applyEgressPolicy(ctx context.Context, sandboxID, chainKey, sourceIP string, policy *dto.EgressPolicyDTO, legacy egress.LegacyPolicy) error {
	return d.egressManager.Apply(ctx, sandboxID, chainKey, sourceIP, egress.EffectivePolicy(policy, legacy))
}

// persistEgressPolicy stores the effective policy without installing rules,
// for create paths that return before a container IP exists.
func (d *DockerClient) persistEgressPolicy(sandboxID string, policy *dto.EgressPolicyDTO, legacy egress.LegacyPolicy) error {
	return d.egressManager.Persist(sandboxID, egress.EffectivePolicy(policy, legacy))
}

// hasEgressIntent reports whether a network-settings update actually carries an
// egress decision; otherwise an update must leave the stored policy untouched.
func hasEgressIntent(policy *dto.EgressPolicyDTO, blockAll *bool, allowList, domainAllowList *string) bool {
	return policy != nil || blockAll != nil || allowList != nil || domainAllowList != nil
}

func legacyEgressPolicy(networkBlockAll *bool, networkAllowList, domainAllowList *string) egress.LegacyPolicy {
	return egress.LegacyPolicy{
		NetworkBlockAll:  networkBlockAll,
		NetworkAllowList: networkAllowList,
		DomainAllowList:  domainAllowList,
	}
}

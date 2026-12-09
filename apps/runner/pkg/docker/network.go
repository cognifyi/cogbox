// Copyright 2025 Daytona Platforms Inc.
// Copyright Cognifyi
// SPDX-License-Identifier: AGPL-3.0

package docker

import (
	"context"
	"errors"
	"strings"

	"github.com/cognifyi/cogbox/runner/pkg/api/dto"
)

func (d *DockerClient) UpdateNetworkSettings(ctx context.Context, containerId string, updateNetworkSettingsDto dto.UpdateNetworkSettingsDTO) error {
	info, err := d.ContainerInspect(ctx, containerId)
	if err != nil {
		return err
	}
	containerShortId := info.ID[:12]

	ipAddress := GetContainerIpAddress(ctx, info)

	// Return error if container does not have an IP address
	if ipAddress == "" {
		return errors.New("sandbox does not have an IP address")
	}

	blockAll := updateNetworkSettingsDto.NetworkBlockAll != nil && *updateNetworkSettingsDto.NetworkBlockAll
	var allowListTrimmed string
	hasAllowList := false
	if updateNetworkSettingsDto.NetworkAllowList != nil {
		allowListTrimmed = strings.TrimSpace(*updateNetworkSettingsDto.NetworkAllowList)
		hasAllowList = allowListTrimmed != ""
	}

	if d.egressEnforced() {
		// Only a request that carries an egress decision may replace the stored
		// policy; e.g. a bare `networkLimitEgress` update must not downgrade an
		// existing allowlist to default-deny.
		if hasEgressIntent(updateNetworkSettingsDto.EgressPolicy, updateNetworkSettingsDto.NetworkBlockAll,
			updateNetworkSettingsDto.NetworkAllowList, updateNetworkSettingsDto.DomainAllowList) {
			legacy := legacyEgressPolicy(updateNetworkSettingsDto.NetworkBlockAll, updateNetworkSettingsDto.NetworkAllowList, updateNetworkSettingsDto.DomainAllowList)
			if err := d.applyEgressPolicy(ctx, containerId, containerShortId, ipAddress, updateNetworkSettingsDto.EgressPolicy, legacy); err != nil {
				return err
			}
		}
	} else {
		switch {
		case blockAll:
			err = d.netRulesManager.SetNetworkRules(containerShortId, ipAddress, "")
		case hasAllowList:
			err = d.netRulesManager.SetNetworkRules(containerShortId, ipAddress, allowListTrimmed)
		case updateNetworkSettingsDto.NetworkBlockAll != nil && !*updateNetworkSettingsDto.NetworkBlockAll && !hasAllowList:
			// Restore general outbound access (clear Cogbox filter rules for this sandbox)
			err = d.netRulesManager.DeleteNetworkRules(containerShortId)
		case updateNetworkSettingsDto.NetworkAllowList != nil && !hasAllowList:
			// Explicit empty allow list: treat as open network
			err = d.netRulesManager.DeleteNetworkRules(containerShortId)
		default:
			// No applicable filter change
			err = nil
		}
		if err != nil {
			return err
		}
	}

	if updateNetworkSettingsDto.NetworkLimitEgress != nil && *updateNetworkSettingsDto.NetworkLimitEgress {
		err = d.netRulesManager.SetNetworkLimiter(containerShortId, ipAddress)
		if err != nil {
			return err
		}
	} else if updateNetworkSettingsDto.NetworkLimitEgress != nil && !*updateNetworkSettingsDto.NetworkLimitEgress {
		err = d.netRulesManager.RemoveNetworkLimiter(containerShortId)
		if err != nil {
			return err
		}
	}

	return nil
}

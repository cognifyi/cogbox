// Copyright 2025 Daytona Platforms Inc.
// Copyright Cognifyi
// SPDX-License-Identifier: AGPL-3.0

package docker

import (
	"context"
	"fmt"

	"github.com/cognifyi/cogbox/runner/pkg/api/dto"
	"github.com/cognifyi/cogbox/runner/pkg/common"
	"github.com/cognifyi/cogbox/runner/pkg/models"
)

func (d *DockerClient) RecoverSandbox(ctx context.Context, sandboxId string, recoverDto dto.RecoverSandboxDTO) error {
	// Deduce recovery type from error reason, falling back to backup error reason
	recoveryType := common.DeduceRecoveryType(recoverDto.ErrorReason)
	if recoveryType == models.UnknownRecoveryType {
		recoveryType = common.DeduceRecoveryType(recoverDto.BackupErrorReason)
	}
	if recoveryType == models.UnknownRecoveryType {
		return fmt.Errorf("unable to deduce recovery type from error reason: %s, backup error reason: %s", recoverDto.ErrorReason, recoverDto.BackupErrorReason)
	}

	if d.egressEnforced() {
		// Recovery recreates the container under a new ID; persist the caller's
		// policy under the stable sandbox key so the next Start reapplies it.
		if err := d.persistEgressPolicy(sandboxId, recoverDto.EgressPolicy,
			legacyEgressPolicy(recoverDto.NetworkBlockAll, recoverDto.NetworkAllowList, nil)); err != nil {
			return err
		}
	}

	switch recoveryType {
	case models.RecoveryTypeStorageExpansion:
		return d.RecoverFromStorageLimit(ctx, sandboxId, float64(recoverDto.StorageQuota), recoverDto.Registry)
	default:
		return fmt.Errorf("unsupported recovery type: %s", recoveryType)
	}
}

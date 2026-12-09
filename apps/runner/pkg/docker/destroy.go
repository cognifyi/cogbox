// Copyright 2025 Daytona Platforms Inc.
// Copyright Cognifyi
// SPDX-License-Identifier: AGPL-3.0

package docker

import (
	"context"
	"fmt"
	"time"

	"github.com/cognifyi/cogbox/runner/pkg/common"
	"github.com/cognifyi/cogbox/runner/pkg/models/enums"
	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"

	common_errors "github.com/cognifyi/cogbox/common-go/pkg/errors"
	"github.com/cognifyi/cogbox/common-go/pkg/utils"
)

func (d *DockerClient) Destroy(ctx context.Context, containerId string) error {
	startTime := time.Now()
	defer func() {
		obs, err := common.ContainerOperationDuration.GetMetricWithLabelValues("destroy")
		if err == nil {
			obs.Observe(time.Since(startTime).Seconds())
		}
	}()

	// Tear down the per-sandbox link network on every "container is gone" path
	// — NotFound on inspect, already destroyed/destroying, NotFound on remove,
	// and the normal success paths. Skipped only when we bail with a hard
	// error and the container is still around, so a retry can finish cleanup.
	teardownLinkNetwork := false
	// Chain names are keyed by the short container ID; the policy file by the
	// stable sandbox key (containerId). Inspect fills chainKey when available.
	chainKey := ""
	defer func() {
		if !teardownLinkNetwork {
			return
		}
		// Best effort: chains and persisted policy must not leak once the
		// container is gone. Works in both enforcement modes.
		if d.egressManager != nil {
			if err := d.egressManager.Remove(containerId, chainKey); err != nil {
				d.logger.WarnContext(ctx, "Failed to remove sandbox egress policy", "sandboxId", containerId, "error", err)
			}
		}
		if err := d.teardownOwnedLinkNetwork(ctx, containerId); err != nil {
			d.logger.WarnContext(ctx, "Failed to teardown owned link network", "sandboxId", containerId, "error", err)
		}
	}()

	// Cancel a backup if it's already in progress
	backup_context, ok := backup_context_map.Get(containerId)
	if ok {
		backup_context.cancel()
	}

	ct, err := d.ContainerInspect(ctx, containerId)
	if err == nil {
		chainKey = ct.ID[:12]
	}
	if err != nil {
		if common_errors.IsNotFoundError(err) {
			teardownLinkNetwork = true
			return nil
		}
		return err
	}

	// Ignore err because we want to destroy the container even if it exited
	state, _ := d.getSandboxState(ct)
	if state == enums.SandboxStateDestroyed || state == enums.SandboxStateDestroying {
		d.logger.DebugContext(ctx, "Sandbox is already destroyed or destroying", "containerId", containerId)
		teardownLinkNetwork = true
		return nil
	}

	if state == enums.SandboxStateStopped {
		err = d.apiClient.ContainerRemove(ctx, containerId, container.RemoveOptions{
			Force:         false,
			RemoveVolumes: true,
		})
		if err == nil {
			go func() {
				containerShortId := ct.ID[:12]
				err := d.netRulesManager.DeleteNetworkRules(containerShortId)
				if err != nil {
					d.logger.ErrorContext(ctx, "Failed to delete sandbox network settings", "error", err)
				}
			}()

			teardownLinkNetwork = true
			return nil
		}

		// Handle not found case
		if errdefs.IsNotFound(err) {
			teardownLinkNetwork = true
			return nil
		}

		d.logger.WarnContext(ctx, "Failed to remove stopped sandbox without force", "error", err)
		d.logger.WarnContext(ctx, "Trying to remove stopped sandbox with force")
	}

	// Use exponential backoff helper for container removal
	err = utils.RetryWithExponentialBackoff(
		ctx,
		fmt.Sprintf("remove sandbox %s", containerId),
		utils.DEFAULT_MAX_RETRIES,
		utils.DEFAULT_BASE_DELAY,
		utils.DEFAULT_MAX_DELAY,
		func() error {
			return d.apiClient.ContainerRemove(ctx, containerId, container.RemoveOptions{
				Force: true,
			})
		},
	)
	if err != nil {
		// Handle NotFound error case
		if errdefs.IsNotFound(err) {
			teardownLinkNetwork = true
			return nil
		}
		return err
	}

	go func() {
		containerShortId := ct.ID[:12]
		err := d.netRulesManager.DeleteNetworkRules(containerShortId)
		if err != nil {
			d.logger.ErrorContext(ctx, "Failed to delete sandbox network settings", "error", err)
		}
	}()

	teardownLinkNetwork = true
	return nil
}

// Copyright 2025 Daytona Platforms Inc.
// Copyright Cognifyi
// SPDX-License-Identifier: AGPL-3.0

package egress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/cognifyi/cogbox/runner/pkg/api/dto"
	"github.com/cognifyi/cogbox/runner/pkg/netrules"
)

const defaultStateDir = "/var/lib/cogbox/egress"

const (
	defaultProxyHTTPPort = 15001
	defaultProxyTLSPort  = 15002
)

// Enforcer is the subset of netrules.NetRulesManager the manager needs. It is
// an interface so policy persistence and lifecycle can be tested without root.
type Enforcer interface {
	SetEgressRules(name string, sourceIp string, plan netrules.EgressPlan) error
	DeleteNetworkRules(name string) error
}

type ManagerConfig struct {
	Logger        *slog.Logger
	StateDir      string
	Enforcer      Enforcer
	ProxyHTTPPort int
	ProxyTLSPort  int
}

// Manager compiles egress policies, applies them through the Enforcer and
// persists them per sandbox so Start can reapply after a stop. It also owns the
// Registry the transparent proxy reads to resolve a source IP to a policy.
type Manager struct {
	logger        *slog.Logger
	stateDir      string
	enforcer      Enforcer
	proxyHTTPPort int
	proxyTLSPort  int
	registry      *Registry
	mu            sync.Mutex
}

func NewManager(cfg ManagerConfig) (*Manager, error) {
	if cfg.Enforcer == nil {
		return nil, errors.New("egress enforcer can't be nil")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	stateDir := cfg.StateDir
	if stateDir == "" {
		stateDir = defaultStateDir
	}
	httpPort := cfg.ProxyHTTPPort
	if httpPort == 0 {
		httpPort = defaultProxyHTTPPort
	}
	tlsPort := cfg.ProxyTLSPort
	if tlsPort == 0 {
		tlsPort = defaultProxyTLSPort
	}
	return &Manager{
		logger:        logger.With(slog.String("component", "egress_manager")),
		stateDir:      stateDir,
		enforcer:      cfg.Enforcer,
		proxyHTTPPort: httpPort,
		proxyTLSPort:  tlsPort,
		registry:      NewRegistry(),
	}, nil
}

// Registry returns the source-IP to policy registry shared with the proxy.
func (m *Manager) Registry() *Registry {
	return m.registry
}

// Apply compiles and applies the policy synchronously. An application or
// persistence failure is returned to the caller so the sandbox operation fails
// closed: without the stored policy, a later stop/start would silently drop
// enforcement.
//
// sandboxID is the stable sandbox key used for persistence (the container name,
// which survives container recreation); chainKey is the short Docker container
// ID used for iptables chain naming.
func (m *Manager) Apply(ctx context.Context, sandboxID, chainKey, sourceIP string, policy *dto.EgressPolicyDTO) error {
	if sandboxID == "" {
		return errors.New("sandbox id is required")
	}
	if chainKey == "" {
		return errors.New("chain key is required")
	}

	plan, err := Compile(policy)
	if err != nil {
		return err
	}
	plan.ProxyHTTPPort = m.proxyHTTPPort
	plan.ProxyTLSPort = m.proxyTLSPort
	if err := m.enforcer.SetEgressRules(chainKey, sourceIP, plan); err != nil {
		return fmt.Errorf("apply egress rules for %s: %w", sandboxID, err)
	}

	if policy == nil {
		policy = &dto.EgressPolicyDTO{Mode: ModeDeny}
	}
	if err := m.save(sandboxID, policy); err != nil {
		return fmt.Errorf("persist egress policy for %s: %w", sandboxID, err)
	}
	m.registry.Set(sandboxID, sourceIP, policy)
	return nil
}

// Persist validates and stores a policy without touching iptables. It is used
// when the container has not started yet (skipStart) or when another process
// is still creating it; the next Start reapplies it.
func (m *Manager) Persist(sandboxID string, policy *dto.EgressPolicyDTO) error {
	if sandboxID == "" {
		return errors.New("sandbox id is required")
	}
	if policy == nil {
		policy = &dto.EgressPolicyDTO{Mode: ModeDeny}
	}
	if err := Validate(policy); err != nil {
		return err
	}
	return m.save(sandboxID, policy)
}

// Remove tears down the sandbox chain and deletes its persisted policy. It is
// best effort: missing chains/files are not errors. chainKey may be empty when
// the container is already gone; the policy file is still removed.
func (m *Manager) Remove(sandboxID, chainKey string) error {
	if sandboxID == "" {
		return nil
	}

	if chainKey != "" {
		if err := m.enforcer.DeleteNetworkRules(chainKey); err != nil {
			m.logger.Warn("Failed to remove egress rules", "sandboxId", sandboxID, "error", err)
		}
	}
	m.registry.RemoveSandbox(sandboxID)
	if err := os.Remove(m.policyPath(sandboxID)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Reapply loads the persisted policy and applies it. It returns false when no
// policy is stored, which can happen for sandboxes created before enforcement
// was enabled.
func (m *Manager) Reapply(ctx context.Context, sandboxID, chainKey, sourceIP string) (bool, error) {
	if sandboxID == "" {
		return false, errors.New("sandbox id is required")
	}
	if chainKey == "" {
		return false, errors.New("chain key is required")
	}

	policy, err := m.Get(sandboxID)
	if err != nil {
		return false, err
	}
	if policy == nil {
		return false, nil
	}

	plan, err := Compile(policy)
	if err != nil {
		return true, err
	}
	plan.ProxyHTTPPort = m.proxyHTTPPort
	plan.ProxyTLSPort = m.proxyTLSPort
	if err := m.enforcer.SetEgressRules(chainKey, sourceIP, plan); err != nil {
		return true, fmt.Errorf("reapply egress rules for %s: %w", sandboxID, err)
	}
	m.registry.Set(sandboxID, sourceIP, policy)
	return true, nil
}

// Restore re-applies the persisted policies of containers that are already
// running when the runner process starts. Iptables chains live in the pod
// network namespace and survive a process restart, but the Registry does not:
// without this the proxy would see redirected connections it cannot map to a
// sandbox and deny every allowlisted domain. resolve reports the short
// container ID (chain key) and current source IP, and ok=false for containers
// that are not running.
func (m *Manager) Restore(ctx context.Context, resolve func(sandboxID string) (chainKey, sourceIP string, ok bool)) error {
	if resolve == nil {
		return nil
	}

	entries, err := os.ReadDir(m.stateDir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		sandboxID := strings.TrimSuffix(entry.Name(), ".json")

		policy, err := m.Get(sandboxID)
		if err != nil {
			m.logger.Warn("Skipping unreadable persisted egress policy", "sandboxId", sandboxID, "error", err)
			continue
		}
		if policy == nil {
			continue
		}

		chainKey, sourceIP, ok := resolve(sandboxID)
		if !ok || sourceIP == "" {
			continue
		}
		if _, err := m.Reapply(ctx, sandboxID, chainKey, sourceIP); err != nil {
			m.logger.Warn("Failed to restore egress policy", "sandboxId", sandboxID, "error", err)
		}
	}
	return nil
}

// Get returns the persisted policy, or (nil, nil) when none is stored.
func (m *Manager) Get(sandboxID string) (*dto.EgressPolicyDTO, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	data, err := os.ReadFile(m.policyPath(sandboxID))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var policy dto.EgressPolicyDTO
	if err := json.Unmarshal(data, &policy); err != nil {
		return nil, fmt.Errorf("decode egress policy for %s: %w", sandboxID, err)
	}
	return &policy, nil
}

func (m *Manager) save(sandboxID string, policy *dto.EgressPolicyDTO) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := os.MkdirAll(m.stateDir, 0o750); err != nil {
		return fmt.Errorf("create egress state dir %s: %w", m.stateDir, err)
	}

	data, err := json.Marshal(policy)
	if err != nil {
		return err
	}

	path := m.policyPath(sandboxID)
	tmp, err := os.CreateTemp(m.stateDir, ".egress-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func (m *Manager) policyPath(sandboxID string) string {
	return filepath.Join(m.stateDir, filepath.Base(sandboxID)+".json")
}

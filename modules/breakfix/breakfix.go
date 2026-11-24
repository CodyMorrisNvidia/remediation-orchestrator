// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package breakfix

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/workflow"

	"github.com/dsx-ai-factory/remediation-orchestrator/modules/orchestration"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/knowledge"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/scriptrt"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/worker"
)

// ModuleName is the namespace for repair admission bindings and workflows.
const ModuleName = "breakfix"

// ModuleConfig sets the polling and admission time limits. Zero uses the shared
// controller defaults; enabling the module requires an explicit configuration table.
type ModuleConfig struct {
	PollInterval     time.Duration `toml:"poll_interval" json:"poll_interval"`
	ActivityTimeout  time.Duration `toml:"activity_timeout" json:"activity_timeout"`
	IngestionTimeout time.Duration `toml:"ingestion_timeout" json:"ingestion_timeout"`
}

func (c ModuleConfig) Validate() error {
	if c.PollInterval < 0 || c.ActivityTimeout < 0 || c.IngestionTimeout < 0 {
		return fmt.Errorf("breakfix intervals and timeouts must not be negative")
	}
	return nil
}

// Module owns physical-asset admission. The shared controller owns registration,
// polling and Temporal launch; admission updates the shared orchestration run.
type Module struct {
	*orchestration.Controller
	pool *pgxpool.Pool
}

var (
	_ orchestration.Module          = (*Module)(nil)
	_ orchestration.LaunchLifecycle = (*Module)(nil)
)

// NewModule builds execution bindings, or metadata-only bindings when runtime is
// nil. Metadata workers capture handlers without executing database operations.
func NewModule(config *ModuleConfig, pool *pgxpool.Pool, w worker.Worker, runtime *orchestration.ControllerRuntime) (*Module, error) {
	if config == nil {
		return nil, fmt.Errorf("breakfix config is required")
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}
	if runtime != nil && pool == nil {
		return nil, fmt.Errorf("breakfix database pool is required")
	}
	m := &Module{pool: pool}
	controller, err := orchestration.NewController(ModuleName, m, w, orchestration.ControllerConfig{
		PollInterval:    config.PollInterval,
		ActivityTimeout: config.ActivityTimeout, IngestionTimeout: config.IngestionTimeout, Runtime: runtime,
	})
	if err != nil {
		return nil, err
	}
	m.Controller = controller
	return m, nil
}

func (m *Module) Doc() string { return "Admit physical-asset facts to repair workflows." }

func (m *Module) StarTypes() []scriptrt.StarType {
	return append(m.Controller.StarTypes(), scriptrt.MakeStarType("One fact-triggered repair admission.", &RepairContext{}))
}

func (m *Module) ToStarDict(s *scriptrt.Session, logger *slog.Logger) scriptrt.StarDict {
	bindings := maps.Clone(m.Controller.ToStarDict(s, logger))
	bindings["accept"] = scriptrt.MakeStarFn(
		"Accept this repair admission.",
		[]scriptrt.Param{{Name: "repair", Doc: "Repair context supplied to this workflow."}, {Name: "reason", Doc: "Why this asset is eligible for repair.", Optional: true, Default: "accepted by workflow"}},
		[]scriptrt.Return{{Name: "repair", Doc: "Repair context with its committed admission decision."}},
		func(ctx workflow.Context, repair *RepairContext, reason string) (*RepairContext, error) {
			return m.decide(ctx, repair, orchestration.Accepted, reason)
		},
	)
	bindings["skip"] = scriptrt.MakeStarFn(
		"Skip this repair admission.",
		[]scriptrt.Param{{Name: "repair", Doc: "Repair context supplied to this workflow."}, {Name: "reason", Doc: "Why this asset will not enter repair."}},
		[]scriptrt.Return{{Name: "repair", Doc: "Skipped repair context."}},
		func(ctx workflow.Context, repair *RepairContext, reason string) (*RepairContext, error) {
			return m.decide(ctx, repair, orchestration.Skipped, reason)
		},
	)
	return bindings
}

func (m *Module) decide(ctx workflow.Context, repair *RepairContext, state orchestration.IngestionState, reason string) (*RepairContext, error) {
	info := workflow.GetInfo(ctx)
	if repair == nil || repair.WorkflowID != info.WorkflowExecution.ID {
		return nil, fmt.Errorf("repair context must belong to the current workflow")
	}
	result, err := m.SetIngestionDecision(ctx, state, reason)
	if err != nil {
		return nil, err
	}
	return &RepairContext{Run: *result, Fact: repair.Fact}, nil
}

// PrepareFactLaunch reads the controller's authoritative run without changing
// module state, so a rejected launch needs no module cleanup.
func (m *Module) PrepareFactLaunch(ctx context.Context, _ *scriptrt.Entrypoint, _ orchestration.Trigger, fact *knowledge.Fact, workflowID string) (*orchestration.PreparedLaunch, error) {
	run, err := orchestration.NewRunStore(m.pool).Get(ctx, ModuleName, workflowID)
	if err != nil {
		return nil, err
	}
	repair := &RepairContext{Run: *run, Fact: fact}
	return &orchestration.PreparedLaunch{Args: map[string]any{"repair": repair}}, nil
}

// FactLaunchSucceeded needs no module bookkeeping: the controller records the
// Temporal execution and the workflow records admission on the shared run.
func (*Module) FactLaunchSucceeded(context.Context, *orchestration.PreparedLaunch, client.WorkflowRun) error {
	return nil
}

// FactLaunchFailed needs no module cleanup because preparation only reads the run.
func (*Module) FactLaunchFailed(context.Context, *orchestration.PreparedLaunch, error) error {
	return nil
}

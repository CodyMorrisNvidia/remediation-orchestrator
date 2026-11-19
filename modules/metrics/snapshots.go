// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"context"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/telemetry"
)

// ReplaceIntGaugeSnapshotArgs describes one complete successful evaluation.
// Scope is supplied by the module so callers cannot replace another tenant's data.
type ReplaceIntGaugeSnapshotArgs struct {
	GaugeName    string
	Observations []telemetry.IntGaugeObservation
	EvaluatedAt  time.Time
	MaxAge       time.Duration
}

// DefineIntGaugeSnapshot reserves both exported names across module reloads.
// It is Go-only; workflow activities keep their existing payload contracts.
func (m *Module) DefineIntGaugeSnapshot(name, description string) error {
	if m == nil || m.snapshots == nil {
		return fmt.Errorf("metric snapshot producer is not configured")
	}
	return m.snapshots.Define(name, description)
}

// ReplaceIntGaugeSnapshot publishes an atomic result, including an empty result.
func (m *Module) ReplaceIntGaugeSnapshot(ctx context.Context, args ReplaceIntGaugeSnapshotArgs) error {
	if m == nil || m.snapshots == nil {
		return fmt.Errorf("metric snapshot producer is not configured")
	}
	return m.snapshots.Replace(ctx, telemetry.IntGaugeSnapshot{
		GaugeName:    args.GaugeName,
		Scope:        attribute.NewSet(attribute.String("datacenter_name", m.datacenter), tenantAttr(ctx)),
		Observations: args.Observations, EvaluatedAt: args.EvaluatedAt, MaxAge: args.MaxAge,
	})
}

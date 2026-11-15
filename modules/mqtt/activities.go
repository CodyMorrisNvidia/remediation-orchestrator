// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.temporal.io/sdk/temporal"

	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/temporalutil"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/worker"
)

type collectorState struct {
	BrokerURL string
	ClientID  string
	Topics    []string
}

// These argument and result shapes are retained for recorded workflow commands.
// New executions of the former process-owned activities fail without broker I/O.
type registerArgs struct {
	Topic      string `json:"topic"`
	WorkflowID string `json:"workflow_id"`
	RunID      string `json:"run_id"`
	SignalName string `json:"signal_name"`
}
type (
	registerResult         struct{}
	deregisterWorkflowArgs struct {
		WorkflowID string `json:"workflow_id"`
		RunID      string `json:"run_id"`
	}
)

type (
	deregisterWorkflowResult struct{}
	ensureConnectedArgs      struct{}
	ensureConnectedResult    struct{}
)

func legacyMQTTActivity[A, R any](context.Context, A) (*R, error) {
	return nil, temporal.NewNonRetryableApplicationError("legacy MQTT activity cannot run after collector ownership", "LegacyMQTTActivity", nil)
}

func (m *Module) registerActivities(w worker.Worker) {
	legacyTimeout := temporalutil.Timeout{StartToClose: 10 * time.Second}
	m.registerFn = temporalutil.RegisterActivity(w, "mqtt", "register", legacyMQTTActivity[registerArgs, registerResult], legacyTimeout)
	m.deregisterWorkflowFn = temporalutil.RegisterActivity(w, "mqtt", "deregister-workflow", legacyMQTTActivity[deregisterWorkflowArgs, deregisterWorkflowResult], legacyTimeout)
	m.ensureConnectedFn = temporalutil.RegisterActivity(w, "mqtt", "ensure-connected", legacyMQTTActivity[ensureConnectedArgs, ensureConnectedResult], legacyTimeout)

	m.collectFn = temporalutil.RegisterActivity(w, "mqtt", "collect", m.collectActivity,
		temporalutil.Timeout{
			StartToClose:     365 * 24 * time.Hour,
			HeartbeatTimeout: 5 * time.Second,
		}, temporalutil.WithActivityRetryPolicy(&temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumInterval:    10 * time.Second,
		}))
}

func (m *Module) collectActivity(ctx context.Context, previous collectorState) (*collectorState, error) {
	current, err := m.runtime.collect(ctx, previous)
	outcome := "connected"
	if err != nil {
		outcome = "error"
	}
	m.consumerHealthChecks.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
	if err != nil {
		return nil, err
	}
	return &current, nil
}

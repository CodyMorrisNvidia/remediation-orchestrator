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

func (m *Module) registerActivities(w worker.Worker) {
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

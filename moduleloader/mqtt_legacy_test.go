// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package moduleloader

import (
	"context"
	"errors"
	"testing"

	"github.com/neilotoole/slogt"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/dsx-ai-factory/remediation-orchestrator/modules"
	_ "github.com/dsx-ai-factory/remediation-orchestrator/modules/mqtt"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/tenant"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/workflowexec"
)

type mqttRouteGetter struct{}

func (*mqttRouteGetter) GetDynamicConfigSnapshot(context.Context, string) (*tenant.ConfigSnapshot, error) {
	return &tenant.ConfigSnapshot{
		ConfigRef:  tenant.ConfigRef{ConfigID: 1, ConfigSHA: "mqtt"},
		ConfigTOML: "[modules.signalstore]\n[modules.mqtt]\nbroker_url = \"tcp://127.0.0.1:1\"\nauth_method = \"none\"\n",
	}, nil
}

func (*mqttRouteGetter) GetDynamicConfigSnapshotByRef(context.Context, string, tenant.ConfigRef) (*tenant.ConfigSnapshot, error) {
	panic("unexpected config pin")
}

func TestLegacyMQTTActivitiesRouteThroughDynamicLoader(t *testing.T) {
	infra := ModuleInfra{Infra: modules.Infra{Logger: slogt.New(t), TenantWorkflowExecutor: workflowexec.NewTenantExecutor(workflowexec.ModeSingle)}}
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	env.RegisterDynamicActivity(DynamicActivityDefinition(&mqttRouteGetter{}, infra), activity.DynamicRegisterOptions{})
	for _, tc := range []struct {
		name          string
		args          any
		wantErrorType string
	}{
		{"mqtt/register", map[string]string{"topic": "sensors/temp"}, "DynamicActivityRouting"},
		{"mqtt/deregister-workflow", map[string]string{"workflow_id": "workflow"}, ""},
		{"mqtt/ensure-connected", struct{}{}, "LegacyMQTTActivity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := env.ExecuteActivity(tc.name, tc.args)
			if tc.wantErrorType == "" {
				if err != nil {
					t.Fatalf("dynamic cleanup no-op: %v", err)
				}
				return
			}
			var app *temporal.ApplicationError
			if !errors.As(err, &app) || !app.NonRetryable() || app.Type() != tc.wantErrorType {
				t.Fatalf("dynamic activity error = %v, want non-retryable %s", err, tc.wantErrorType)
			}
		})
	}
}

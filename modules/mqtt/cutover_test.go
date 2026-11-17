// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"testing"
	"time"

	"github.com/neilotoole/slogt"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"github.com/dsx-ai-factory/remediation-orchestrator/modules/patterns"
	signalstoremod "github.com/dsx-ai-factory/remediation-orchestrator/modules/signalstore"
	"github.com/dsx-ai-factory/remediation-orchestrator/modules/workflows"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/scriptrt"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/worker"
)

func TestCleanupAtScriptLoadAndExecute(t *testing.T) {
	for _, tc := range []struct {
		name      string
		version   workflow.Version
		wantCalls int
	}{
		{name: "existing workflow", version: workflow.DefaultVersion, wantCalls: 2},
		{name: "new workflow", version: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Module{}
			m.registerActivities(worker.NewMockWorker())
			rt := scriptrt.NewRuntimeWithModules(slogt.New(t), scriptrt.NewModules(scriptrt.WithBuiltin(workflows.NewModule(nil)), scriptrt.WithModule("mqtt", m)))
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			env.OnGetVersion(cleanupVersion, workflow.DefaultVersion, 1).Return(tc.version)
			calls := 0
			env.RegisterActivityWithOptions(func(ctx context.Context, args deregisterWorkflowArgs) (*deregisterWorkflowResult, error) {
				calls++
				if args.WorkflowID == "" || args.RunID == "" {
					t.Fatal("cleanup did not identify the workflow run")
				}
				return noopDeregisterWorkflow(ctx, args)
			}, activity.RegisterOptions{Name: "mqtt/deregister-workflow"})
			env.ExecuteWorkflow(func(ctx workflow.Context) error {
				session, err := rt.LoadScript(&scriptrt.Script{Name: "mqtt.star", Contents: "def main():\n    return 'ok'\n"}, scriptrt.WithWorkflowContext(ctx))
				if err != nil {
					return err
				}
				main, err := session.GetGlobal("main")
				if err != nil {
					return err
				}
				_, err = session.Execute(main, &scriptrt.Args{}, scriptrt.WithTemporalThreadModifier(ctx))
				return err
			})
			if err := env.GetWorkflowError(); err != nil {
				t.Fatal(err)
			}
			if calls != tc.wantCalls {
				t.Fatalf("deregister activity calls = %d, want %d", calls, tc.wantCalls)
			}
			env.AssertExpectations(t)
		})
	}
}

func TestOnTopicWaitSchedulesOnlySignalstoreCreation(t *testing.T) {
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	created := 0
	env.RegisterActivityWithOptions(func(context.Context, any) (*signalstoremod.CreateSignalResult, error) {
		created++
		return &signalstoremod.CreateSignalResult{SignalName: "mqtt-signal"}, nil
	}, activity.RegisterOptions{Name: "signalstore/create_signal"})
	env.RegisterDelayedCallback(func() { env.SignalWorkflow("mqtt-signal", "payload") }, time.Second)
	env.ExecuteWorkflow(func(ctx workflow.Context) (any, error) {
		src := &OnTopicEventSource{topic: "sensors/temp"}
		return patterns.Select(ctx, []*patterns.Conditional{{When: patterns.NewConstant(src), Then: patterns.NewConstant("received")}}, &patterns.Options{Scenario: "mqtt"}).Value(ctx, nil)
	})
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := env.GetWorkflowResult(&got); err != nil || got != "received" || created != 1 {
		t.Fatalf("wait result=%q creation=%d err=%v", got, created, err)
	}
}

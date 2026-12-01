// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neilotoole/slogt"
	enums "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"github.com/dsx-ai-factory/remediation-orchestrator/modules/patterns"
	signalstoremod "github.com/dsx-ai-factory/remediation-orchestrator/modules/signalstore"
	"github.com/dsx-ai-factory/remediation-orchestrator/modules/workflows"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/scriptrt"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/worker"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/worker/workertest"
)

func newTestSignalstoreModule(w worker.Worker) *signalstoremod.Module {
	return signalstoremod.New(&signalstoremod.ModuleConfig{}, w, &mockSignalstoreClient{}, nil, "")
}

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

func TestOnTopicWaitReceivesSignal(t *testing.T) {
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

func TestLegacyMQTTRegistrationAndExecution(t *testing.T) {
	w := workertest.NewRecordingWorker()
	_, err := NewModule(&ModuleConfig{BrokerURL: "tcp://127.0.0.1:1"}, w, newTestSignalstoreModule(w), slogt.New(t))
	if err != nil {
		t.Fatal(err)
	}
	if w.Workflows[legacyWorkflowName] == nil || w.Activities["mqtt/deregister-workflow"] == nil || w.Activities["mqtt/ensure-connected"] == nil {
		t.Fatalf("missing registered legacy workflow or activities: workflows=%v activities=%v", w.Workflows, w.Activities)
	}
	if w.Activities["mqtt/register"] != nil {
		t.Fatal("removed registration activity is still registered")
	}

	env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
	env.RegisterActivityWithOptions(w.Activities["mqtt/deregister-workflow"], activity.RegisterOptions{Name: "mqtt/deregister-workflow"})
	result, err := env.ExecuteActivity("mqtt/deregister-workflow", deregisterWorkflowArgs{WorkflowID: "wf", RunID: "run"})
	if err != nil {
		t.Fatalf("legacy cleanup activity: %v", err)
	}
	var cleanup deregisterWorkflowResult
	err = result.Get(&cleanup)
	if err != nil {
		t.Fatal(err)
	}
	env.RegisterActivityWithOptions(w.Activities["mqtt/ensure-connected"], activity.RegisterOptions{Name: "mqtt/ensure-connected"})
	_, err = env.ExecuteActivity("mqtt/ensure-connected", ensureConnectedArgs{})
	assertLegacyFailure := func(err error) {
		t.Helper()
		var app *temporal.ApplicationError
		if !errors.As(err, &app) || !app.NonRetryable() || app.Type() != "LegacyMQTTActivity" {
			t.Fatalf("legacy connection error = %v, want nonretryable LegacyMQTTActivity", err)
		}
	}
	assertLegacyFailure(err)

	workflowEnv := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	workflowEnv.RegisterWorkflowWithOptions(w.Workflows[legacyWorkflowName], workflow.RegisterOptions{Name: legacyWorkflowName})
	workflowEnv.RegisterActivityWithOptions(w.Activities["mqtt/ensure-connected"], activity.RegisterOptions{Name: "mqtt/ensure-connected"})
	workflowEnv.ExecuteWorkflow(legacyWorkflowName)
	assertLegacyFailure(workflowEnv.GetWorkflowError())
}

func TestNewModuleNoSideEffects(t *testing.T) {
	cfg := &ModuleConfig{BrokerURL: "tcp://test:1883"}
	w := worker.NewMockWorker()
	m, err := NewModule(cfg, w, newTestSignalstoreModule(w), slogt.New(t))
	if err != nil {
		t.Fatalf("NewModule failed: %v", err)
	}
	if m.runtime == nil {
		t.Fatal("expected runtime after NewModule")
	}
}

func TestCollectorActivityRetryDelayIsBoundedAcrossAttempts(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	m := &Module{}
	m.registerActivities(worker.NewMockWorker())

	var attempts atomic.Int32
	env.RegisterActivityWithOptions(func(context.Context, collectorState) (*collectorState, error) {
		if attempts.Add(1) <= 8 {
			return nil, errors.New("broker unavailable")
		}
		return &collectorState{}, nil
	}, activity.RegisterOptions{Name: collectActivityName})
	workflowFn := func(ctx workflow.Context) (time.Duration, error) {
		start := workflow.Now(ctx)
		_, err := m.collectFn(ctx, collectorState{}).Get(ctx)
		return workflow.Now(ctx).Sub(start), err
	}
	env.RegisterWorkflow(workflowFn)
	env.ExecuteWorkflow(workflowFn)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	var elapsed time.Duration
	if err := env.GetWorkflowResult(&elapsed); err != nil {
		t.Fatal(err)
	}
	if got := attempts.Load(); got != 9 {
		t.Fatalf("collector attempts = %d, want 9", got)
	}
	// The registered cap prevents default backoff from stretching a broker
	// outage into minutes between attempts.
	if elapsed >= 100*time.Second {
		t.Fatalf("collector retry time = %s, want less than 100s", elapsed)
	}
}

func TestNewModuleRequiresSignalstore(t *testing.T) {
	cfg := &ModuleConfig{BrokerURL: "tcp://test:1883"}
	if _, err := NewModule(cfg, worker.NewMockWorker(), nil, slogt.New(t)); err == nil {
		t.Fatal("expected NewModule to fail without a signalstore module")
	}
}

func TestScheduleSpecs(t *testing.T) {
	cfg := &ModuleConfig{BrokerURL: "tcp://test:1883"}
	w := worker.NewMockWorker()
	m, err := NewModule(cfg, w, newTestSignalstoreModule(w), slogt.New(t))
	if err != nil {
		t.Fatalf("NewModule failed: %v", err)
	}

	specs := m.ScheduleSpecs("test-queue")
	if len(specs) != 1 {
		t.Fatalf("expected 1 schedule spec, got %d", len(specs))
	}

	spec := specs[0]
	if spec.ID != collectScheduleID {
		t.Errorf("expected schedule ID %q, got %q", collectScheduleID, spec.ID)
	}
	if spec.Overlap != enums.SCHEDULE_OVERLAP_POLICY_SKIP {
		t.Errorf("overlap = %v, want SKIP", spec.Overlap)
	}

	action, ok := spec.Action.(*client.ScheduleWorkflowAction)
	if !ok {
		t.Fatal("expected ScheduleWorkflowAction")
	}
	if action.Workflow != collectLauncherWorkflowName {
		t.Errorf("expected workflow %q, got %q", collectLauncherWorkflowName, action.Workflow)
	}
	if len(action.Args) != 0 {
		t.Errorf("launcher arguments = %v, want none", action.Args)
	}
	if action.TaskQueue != "test-queue" {
		t.Errorf("expected task queue %q, got %q", "test-queue", action.TaskQueue)
	}
}

func TestOnMachineStateRegisters(t *testing.T) {
	if !strings.Contains(onMachineStateDoc, "Example:") || !strings.Contains(onMachineStateDoc, "mqtt.on_machine_state") {
		t.Fatal("on_machine_state documentation is missing its Starlark usage example")
	}

	m := &Module{}
	modules := scriptrt.NewModules(
		scriptrt.WithBuiltin(workflows.NewModule(nil)),
		scriptrt.WithModule("mqtt", scriptrt.ModuleFunc(
			"mqtt module",
			func(s *scriptrt.Session, logger *slog.Logger) scriptrt.StarDict {
				return m.ToStarDict(s, logger)
			},
			m.StarTypes()...,
		)),
	)
	rt := scriptrt.NewRuntimeWithModules(slogt.New(t), modules)

	script := `
def handle_machine(machine_id):
    """Handle a machine-state incident.

    Args:
        machine_id: string, the component machine ID.
    """
    pass

wf = register_workflow(handle_machine)
mqtt.on_machine_state("breakfix_machine_state", wf)
`
	session, err := rt.LoadScript(&scriptrt.Script{Name: "test.star", Contents: script})
	if err != nil {
		t.Fatalf("LoadScript() error = %v", err)
	}

	entrypoint, err := session.GetEntrypoint(EntrypointTypeOnMachineState, "breakfix_machine_state")
	if err != nil {
		t.Fatalf("GetEntrypoint() error = %v", err)
	}
	topic, err := scriptrt.GetOptionalEntrypointOpt[string](entrypoint, machineStateTopicOptKey)
	if err != nil {
		t.Fatalf("GetOptionalEntrypointOpt() error = %v", err)
	}
	if topic == nil || *topic != NICOMachineStateTopic {
		t.Fatalf("topic = %v, want %q", topic, NICOMachineStateTopic)
	}
}

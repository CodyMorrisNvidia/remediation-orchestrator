// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neilotoole/slogt"
	"go.opentelemetry.io/otel"
	enums "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"
	sdkworker "go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	signalstoremod "github.com/dsx-ai-factory/remediation-orchestrator/modules/signalstore"
	"github.com/dsx-ai-factory/remediation-orchestrator/modules/workflows"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/scriptrt"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/temporalutil"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/worker"
)

func newTestSignalstoreModule(w worker.Worker) *signalstoremod.Module {
	return signalstoremod.New(&signalstoremod.ModuleConfig{}, w, &mockSignalstoreClient{}, nil, "")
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

func TestCollectorActivityPreservesCheckpointBeforeSessionReconcile(t *testing.T) {
	counter, err := otel.GetMeterProvider().Meter("mqtt-test").Int64Counter("mqtt-collector-health-checks")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		previous collectorState
	}{
		{name: "matching session", previous: collectorState{BrokerURL: "tcp://test:1883", ClientID: "maestro-mqtt", Topics: []string{"obsolete/filter"}}},
		{name: "different client", previous: collectorState{BrokerURL: "tcp://test:1883", ClientID: "another-client", Topics: []string{"obsolete/filter"}}},
		{name: "fresh activity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			heartbeat := make(chan struct{}, 1)
			sc := &mockSignalstoreClient{
				getErr: errors.New("store unavailable"),
				onGet: func(ctx context.Context) {
					select {
					case <-heartbeat:
					case <-ctx.Done():
					}
				},
			}
			m := &Module{runtime: newRuntime(&ModuleConfig{BrokerURL: "tcp://test:1883"}, sc, slogt.New(t)), consumerHealthChecks: counter}
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestActivityEnvironment()
			env.SetWorkerOptions(sdkworker.Options{BackgroundActivityContext: temporalutil.WithClient(context.Background(), &mockTemporalClient{})})
			env.RegisterActivity(m.collectActivity)
			env.SetHeartbeatDetails(tc.previous)
			var checkpoints []collectorState
			env.SetOnActivityHeartbeatListener(func(_ *activity.Info, details converter.EncodedValues) {
				var state collectorState
				if err := details.Get(&state); err != nil {
					t.Errorf("decode heartbeat: %v", err)
				}
				checkpoints = append(checkpoints, state)
				select {
				case heartbeat <- struct{}{}:
				default:
				}
			})
			if _, err := env.ExecuteActivity(m.collectActivity, collectorState{}); err == nil {
				t.Fatal("discovery failure should end the activity")
			}
			if len(checkpoints) == 0 {
				t.Fatal("no heartbeat before discovery failed")
			}
			if got := checkpoints[len(checkpoints)-1]; got.BrokerURL != tc.previous.BrokerURL || got.ClientID != tc.previous.ClientID || !slices.Equal(got.Topics, tc.previous.Topics) {
				t.Fatalf("pre-connect checkpoint = %+v, want restored %+v", got, tc.previous)
			}
		})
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
	if action.Workflow != collectWorkflowName {
		t.Errorf("expected workflow %q, got %q", collectWorkflowName, action.Workflow)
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

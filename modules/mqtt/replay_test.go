// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/neilotoole/slogt"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	temporallog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	temporalworker "go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/dsx-ai-factory/remediation-orchestrator/modules/patterns"
	signalstoremod "github.com/dsx-ai-factory/remediation-orchestrator/modules/signalstore"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/worker"
)

func mqttHistory(t *testing.T, name string) (*historypb.History, func() int64, func(string, any), func(string)) {
	t.Helper()
	h := &historypb.History{}
	add := func(e *historypb.HistoryEvent) int64 {
		e.EventId = int64(len(h.Events) + 1)
		h.Events = append(h.Events, e)
		return e.EventId
	}
	payload := func(v any) *commonpb.Payloads {
		p, err := converter.GetDefaultDataConverter().ToPayloads(v)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED, Attributes: &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{WorkflowExecutionStartedEventAttributes: &historypb.WorkflowExecutionStartedEventAttributes{WorkflowType: &commonpb.WorkflowType{Name: name}, TaskQueue: &taskqueuepb.TaskQueue{Name: "test"}}}})
	var completed int64
	task := func() int64 {
		scheduled := add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED, Attributes: &historypb.HistoryEvent_WorkflowTaskScheduledEventAttributes{WorkflowTaskScheduledEventAttributes: &historypb.WorkflowTaskScheduledEventAttributes{}}})
		started := add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED})
		completed = add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED, Attributes: &historypb.HistoryEvent_WorkflowTaskCompletedEventAttributes{WorkflowTaskCompletedEventAttributes: &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: scheduled, StartedEventId: started}}})
		return completed
	}
	activity := func(activityName string, value any) {
		id := add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED, Attributes: &historypb.HistoryEvent_ActivityTaskScheduledEventAttributes{ActivityTaskScheduledEventAttributes: &historypb.ActivityTaskScheduledEventAttributes{ActivityId: fmt.Sprint(len(h.Events) + 1), ActivityType: &commonpb.ActivityType{Name: activityName}, TaskQueue: &taskqueuepb.TaskQueue{Name: "test"}, StartToCloseTimeout: durationpb.New(10 * time.Second), WorkflowTaskCompletedEventId: completed}}})
		started := add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_ACTIVITY_TASK_STARTED, Attributes: &historypb.HistoryEvent_ActivityTaskStartedEventAttributes{ActivityTaskStartedEventAttributes: &historypb.ActivityTaskStartedEventAttributes{ScheduledEventId: id}}})
		add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_ACTIVITY_TASK_COMPLETED, Attributes: &historypb.HistoryEvent_ActivityTaskCompletedEventAttributes{ActivityTaskCompletedEventAttributes: &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: id, StartedEventId: started, Result: payload(value)}}})
	}
	signal := func(name string) {
		add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED, Attributes: &historypb.HistoryEvent_WorkflowExecutionSignaledEventAttributes{WorkflowExecutionSignaledEventAttributes: &historypb.WorkflowExecutionSignaledEventAttributes{SignalName: name, Input: payload("payload")}}})
	}
	return h, task, activity, signal
}

type recordingMQTTWorker struct {
	worker.Worker
	activities map[string]any
}

func (w *recordingMQTTWorker) RegisterActivity(name string, fn any) { w.activities[name] = fn }

func TestLegacyMQTTActivityFailsWithoutExternalIO(t *testing.T) {
	w := &recordingMQTTWorker{Worker: worker.NewMockWorker(), activities: make(map[string]any)}
	(&Module{}).registerActivities(w)
	for _, tc := range []struct {
		name string
		args any
	}{
		{"mqtt/register", registerArgs{Topic: "sensors/temp"}},
		{"mqtt/deregister-workflow", deregisterWorkflowArgs{WorkflowID: "workflow"}},
		{"mqtt/ensure-connected", ensureConnectedArgs{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fn, ok := w.activities[tc.name]
			if !ok {
				t.Fatalf("activity %s was not registered", tc.name)
			}
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestActivityEnvironment()
			env.RegisterActivityWithOptions(fn, activity.RegisterOptions{Name: tc.name})
			_, err := env.ExecuteActivity(tc.name, tc.args)
			var app *temporal.ApplicationError
			if !errors.As(err, &app) || !app.NonRetryable() || app.Type() != "LegacyMQTTActivity" {
				t.Fatalf("registered activity error = %v, want non-retryable LegacyMQTTActivity", err)
			}
		})
	}
}

func TestOldWorkflowCanRegisterNewTopicAfterUpgrade(t *testing.T) {
	m := &Module{}
	m.registerActivities(worker.NewMockWorker())
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	var creates, legacyCalls int
	env.RegisterActivityWithOptions(func(context.Context, signalstoremod.CreatePollerSignalArgs) (*signalstoremod.CreateSignalResult, error) {
		creates++
		return &signalstoremod.CreateSignalResult{SignalName: fmt.Sprintf("mqtt-%d", creates)}, nil
	}, activity.RegisterOptions{Name: "signalstore/create_signal"})
	env.RegisterActivityWithOptions(func(context.Context, registerArgs) (*registerResult, error) {
		legacyCalls++
		return &registerResult{}, nil
	}, activity.RegisterOptions{Name: "mqtt/register"})
	env.OnGetVersion(registrationVersion, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
	env.OnGetVersion(registrationVersion+"/mqtt-1", workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
	env.OnGetVersion(registrationVersion+"/mqtt-2", workflow.DefaultVersion, 1).Return(workflow.Version(1))
	wf := func(ctx workflow.Context) error {
		for range 2 {
			src := &OnTopicEventSource{topic: "sensors/temp", registerFn: m.registerFn}
			if _, err := patterns.Select(ctx, []*patterns.Conditional{{When: patterns.NewConstant(src), Then: patterns.NewConstant("received")}}, &patterns.Options{Scenario: "mqtt"}).Value(ctx, nil); err != nil {
				return err
			}
		}
		return nil
	}
	env.RegisterWorkflow(wf)
	env.RegisterDelayedCallback(func() { env.SignalWorkflow("mqtt-1", "first") }, time.Second)
	env.RegisterDelayedCallback(func() { env.SignalWorkflow("mqtt-2", "second") }, 2*time.Second)
	env.ExecuteWorkflow(wf)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	if creates != 2 || legacyCalls != 1 {
		t.Fatalf("create calls=%d legacy registrations=%d, want 2 and 1", creates, legacyCalls)
	}
}

func TestOldMQTTRegistrationThenNewTopicReplays(t *testing.T) {
	const name = "mqtt-old-then-new"
	h, task, recordedActivity, signal := mqttHistory(t, name)
	m := &Module{}
	m.registerActivities(worker.NewMockWorker())
	replayer := temporalworker.NewWorkflowReplayer()
	replayer.RegisterWorkflowWithOptions(func(ctx workflow.Context) error {
		for range 2 {
			src := &OnTopicEventSource{topic: "sensors/temp", registerFn: m.registerFn}
			if _, err := patterns.Select(ctx, []*patterns.Conditional{{When: patterns.NewConstant(src), Then: patterns.NewConstant("received")}}, &patterns.Options{Scenario: "mqtt"}).Value(ctx, nil); err != nil {
				return err
			}
		}
		return nil
	}, workflow.RegisterOptions{Name: name})
	// The first call belongs to a pre-upgrade workflow and records registration.
	task()
	recordedActivity("signalstore/create_signal", &signalstoremod.CreateSignalResult{SignalName: "mqtt-1"})
	task()
	recordedActivity("mqtt/register", registerResult{})
	task()
	signal("mqtt-1")
	task()
	recordedActivity("signalstore/create_signal", &signalstoremod.CreateSignalResult{SignalName: "mqtt-2"})
	completed := task()
	payload := func(value any) *commonpb.Payloads {
		result, err := converter.GetDefaultDataConverter().ToPayloads(value)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	add := func(event *historypb.HistoryEvent) {
		event.EventId = int64(len(h.Events) + 1)
		h.Events = append(h.Events, event)
	}
	changeID := registrationVersion + "/mqtt-2"
	add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_MARKER_RECORDED, Attributes: &historypb.HistoryEvent_MarkerRecordedEventAttributes{MarkerRecordedEventAttributes: &historypb.MarkerRecordedEventAttributes{
		MarkerName: "Version", WorkflowTaskCompletedEventId: completed,
		Details: map[string]*commonpb.Payloads{"change-id": payload(changeID), "version": payload(workflow.Version(1))},
	}}})
	add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES, Attributes: &historypb.HistoryEvent_UpsertWorkflowSearchAttributesEventAttributes{UpsertWorkflowSearchAttributesEventAttributes: &historypb.UpsertWorkflowSearchAttributesEventAttributes{
		WorkflowTaskCompletedEventId: completed,
		SearchAttributes:             &commonpb.SearchAttributes{IndexedFields: map[string]*commonpb.Payload{"TemporalChangeVersion": payload([]string{changeID + "-1"}).Payloads[0]}},
	}}})
	signal("mqtt-2")
	last := task()
	add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED, Attributes: &historypb.HistoryEvent_WorkflowExecutionCompletedEventAttributes{WorkflowExecutionCompletedEventAttributes: &historypb.WorkflowExecutionCompletedEventAttributes{WorkflowTaskCompletedEventId: last}}})
	if err := replayer.ReplayWorkflowHistory(temporallog.NewStructuredLogger(slogt.New(t)), h); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyMQTTCommandsReplay(t *testing.T) {
	for _, name := range []string{"on_topic", "cleanup", "ensure_connected"} {
		t.Run(name, func(t *testing.T) {
			h, task, activity, signal := mqttHistory(t, name)
			m := &Module{}
			m.registerActivities(worker.NewMockWorker())
			replayer := temporalworker.NewWorkflowReplayer()
			switch name {
			case "on_topic":
				replayer.RegisterWorkflowWithOptions(func(ctx workflow.Context) error {
					src := &OnTopicEventSource{topic: "sensors/temp", registerFn: m.registerFn}
					_, err := patterns.Select(ctx, []*patterns.Conditional{{When: patterns.NewConstant(src), Then: patterns.NewConstant("delivered")}}, &patterns.Options{Scenario: "mqtt"}).Value(ctx, nil)
					return err
				}, workflow.RegisterOptions{Name: name})
				task()
				activity("signalstore/create_signal", &signalstoremod.CreateSignalResult{SignalName: "mqtt-signal"})
				task()
				activity("mqtt/register", registerResult{})
				task()
				signal("mqtt-signal")
				task()
			case "cleanup":
				replayer.RegisterWorkflowWithOptions(m.CleanupWorkflow, workflow.RegisterOptions{Name: name})
				task()
				activity("mqtt/deregister-workflow", deregisterWorkflowResult{})
				task()
			case "ensure_connected":
				replayer.RegisterWorkflowWithOptions(m.ensureConnectedWorkflow, workflow.RegisterOptions{Name: name})
				task()
				activity("mqtt/ensure-connected", ensureConnectedResult{})
				task()
			}
			// The history records completed base commands; their failing activity
			// implementations must never be invoked during deterministic replay.
			h.Events = append(h.Events, &historypb.HistoryEvent{EventId: int64(len(h.Events) + 1), EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED, Attributes: &historypb.HistoryEvent_WorkflowExecutionCompletedEventAttributes{WorkflowExecutionCompletedEventAttributes: &historypb.WorkflowExecutionCompletedEventAttributes{WorkflowTaskCompletedEventId: int64(len(h.Events))}}})
			if err := replayer.ReplayWorkflowHistory(temporallog.NewStructuredLogger(slogt.New(t)), h); err != nil {
				t.Fatal(err)
			}
		})
	}
}

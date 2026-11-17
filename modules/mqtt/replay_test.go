// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"fmt"
	"testing"
	"time"

	"github.com/neilotoole/slogt"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/sdk/converter"
	temporallog "go.temporal.io/sdk/log"
	temporalworker "go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/worker"
)

func mqttHistory(t *testing.T, name string) (*historypb.History, func() int64, func(string, any)) {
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
	return h, task, activity
}

func TestLegacyMQTTCommandsReplay(t *testing.T) {
	for _, name := range []string{"cleanup", "ensure_connected"} {
		t.Run(name, func(t *testing.T) {
			h, task, activity := mqttHistory(t, name)
			m := &Module{}
			m.registerActivities(worker.NewMockWorker())
			replayer := temporalworker.NewWorkflowReplayer()
			switch name {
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
			last := int64(len(h.Events))
			h.Events = append(h.Events, &historypb.HistoryEvent{EventId: last + 1, EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED, Attributes: &historypb.HistoryEvent_WorkflowExecutionCompletedEventAttributes{WorkflowExecutionCompletedEventAttributes: &historypb.WorkflowExecutionCompletedEventAttributes{WorkflowTaskCompletedEventId: last}}})
			if err := replayer.ReplayWorkflowHistory(temporallog.NewStructuredLogger(slogt.New(t)), h); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/neilotoole/slogt"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/sdk/activity"
	temporallog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/testsuite"
	temporalworker "go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/telemetry"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/worker"
)

func TestSnapshotConflictsDoNotChangeWorkflowResults(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(fmt.Sprint(conflict), func(t *testing.T) {
			now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
			producer := telemetry.NewIntGaugeSnapshotProducer(func() time.Time { return now })
			reader := sdkmetric.NewManualReader(sdkmetric.WithProducer(producer))
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
			m := NewModule(worker.NewMockWorker(), telemetry.WithGaugeSnapshots(provider, producer), "datacenter-a", slogt.New(t))
			for _, err := range []error{
				m.DefineIntGauge("test_gauge", "Test gauge"),
				m.DefineIntCounter("test_counter", "Test counter"),
				m.DefineFloatHistogram("test_histogram", "Test histogram", []float64{1}),
			} {
				if err != nil {
					t.Fatal(err)
				}
			}
			if conflict {
				for _, name := range []string{"test_gauge", "test_counter", "test_histogram"} {
					if err := m.DefineIntGaugeSnapshot(name, "Test snapshot"); err != nil {
						t.Fatal(err)
					}
					if err := m.ReplaceIntGaugeSnapshot(t.Context(), ReplaceIntGaugeSnapshotArgs{
						GaugeName: name, EvaluatedAt: now, MaxAge: time.Minute,
						Observations: []telemetry.IntGaugeObservation{{Value: 3, AttributeValues: map[string]string{"hostname": "node-a"}}},
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			wf := func(ctx workflow.Context) error {
				g, err := m.setIntGaugeBypass(ctx, SetIntGaugeArgs{GaugeName: "test_gauge", GaugeValue: 9})
				if err != nil {
					return err
				}
				c, err := m.incrementIntCounterBypass(ctx, IncrementIntCounterArgs{CounterName: "test_counter", IncrementValue: 9})
				if err != nil {
					return err
				}
				h, err := m.recordFloatHistogramBypass(ctx, RecordFloatHistogramArgs{HistogramName: "test_histogram", Value: 9})
				if err != nil {
					return err
				}
				if g.Count != 9 || c.Count != 9 || h.Value != 9 {
					return fmt.Errorf("metric result changed")
				}
				ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute})
				return workflow.ExecuteActivity(ctx, "continue-after-metrics").Get(ctx, nil)
			}
			// The same recorded continuation must replay with either registry state.
			replayer := temporalworker.NewWorkflowReplayer()
			replayer.RegisterWorkflowWithOptions(wf, workflow.RegisterOptions{Name: "snapshot-conflict-replay"})
			if err := replayer.ReplayWorkflowHistory(temporallog.NewStructuredLogger(slogt.New(t)), snapshotConflictHistory()); err != nil {
				t.Fatal(err)
			}
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			env.RegisterActivityWithOptions(func(context.Context) error { return nil }, activity.RegisterOptions{Name: "continue-after-metrics"})
			env.ExecuteWorkflow(wf)
			if err := env.GetWorkflowError(); err != nil {
				t.Fatal(err)
			}
			if conflict {
				var data metricdata.ResourceMetrics
				if err := reader.Collect(t.Context(), &data); err != nil {
					t.Fatal(err)
				}
				var hosts int
				for _, scope := range data.ScopeMetrics {
					for _, metric := range scope.Metrics {
						if g, ok := metric.Data.(metricdata.Gauge[int64]); ok {
							for _, point := range g.DataPoints {
								hosts++
								if point.Value != 3 {
									t.Errorf("conflicting write replaced snapshot: %+v", point)
								}
							}
						} else if _, ok := metric.Data.(metricdata.Gauge[float64]); !ok {
							t.Errorf("conflicting synchronous instrument exported: %s", metric.Name)
						}
					}
				}
				if hosts != 3 {
					t.Fatalf("snapshot observations = %d, want 3", hosts)
				}
			}
		})
	}
}

func snapshotConflictHistory() *historypb.History {
	history := &historypb.History{}
	add := func(event *historypb.HistoryEvent) int64 {
		event.EventId = int64(len(history.Events) + 1)
		history.Events = append(history.Events, event)
		return event.EventId
	}
	add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED, Attributes: &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{WorkflowExecutionStartedEventAttributes: &historypb.WorkflowExecutionStartedEventAttributes{
		WorkflowType: &commonpb.WorkflowType{Name: "snapshot-conflict-replay"}, TaskQueue: &taskqueuepb.TaskQueue{Name: "metrics-replay"},
	}}})
	add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED, Attributes: &historypb.HistoryEvent_WorkflowTaskScheduledEventAttributes{WorkflowTaskScheduledEventAttributes: &historypb.WorkflowTaskScheduledEventAttributes{}}})
	add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED})
	add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED, Attributes: &historypb.HistoryEvent_WorkflowTaskCompletedEventAttributes{WorkflowTaskCompletedEventAttributes: &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2, StartedEventId: 3}}})
	add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED, Attributes: &historypb.HistoryEvent_ActivityTaskScheduledEventAttributes{ActivityTaskScheduledEventAttributes: &historypb.ActivityTaskScheduledEventAttributes{
		ActivityId: "5", ActivityType: &commonpb.ActivityType{Name: "continue-after-metrics"}, TaskQueue: &taskqueuepb.TaskQueue{Name: "metrics-replay"}, StartToCloseTimeout: durationpb.New(time.Minute), WorkflowTaskCompletedEventId: 4,
	}}})
	add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_ACTIVITY_TASK_STARTED, Attributes: &historypb.HistoryEvent_ActivityTaskStartedEventAttributes{ActivityTaskStartedEventAttributes: &historypb.ActivityTaskStartedEventAttributes{ScheduledEventId: 5}}})
	add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_ACTIVITY_TASK_COMPLETED, Attributes: &historypb.HistoryEvent_ActivityTaskCompletedEventAttributes{ActivityTaskCompletedEventAttributes: &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: 5, StartedEventId: 6}}})
	add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED, Attributes: &historypb.HistoryEvent_WorkflowTaskScheduledEventAttributes{WorkflowTaskScheduledEventAttributes: &historypb.WorkflowTaskScheduledEventAttributes{}}})
	add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED})
	add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED, Attributes: &historypb.HistoryEvent_WorkflowTaskCompletedEventAttributes{WorkflowTaskCompletedEventAttributes: &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 8, StartedEventId: 9}}})
	add(&historypb.HistoryEvent{EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED, Attributes: &historypb.HistoryEvent_WorkflowExecutionCompletedEventAttributes{WorkflowExecutionCompletedEventAttributes: &historypb.WorkflowExecutionCompletedEventAttributes{WorkflowTaskCompletedEventId: 10}}})
	return history
}

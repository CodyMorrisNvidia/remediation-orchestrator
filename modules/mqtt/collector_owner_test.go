// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/neilotoole/slogt"
	enums "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"

	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/temporaltest"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/tenantcontext"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/worker"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/workflowexec"
)

func TestCollectorScheduleRecreationKeepsOneTenantOwner(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	tc := temporaltest.GetSharedTemporal(t, temporaltest.WithContextPropagators(tenantcontext.NewPropagator())).GetClient()
	queue := "mqtt-owner-" + uuid.NewString()
	tenantUUIDs := map[string]string{"alpha": uuid.NewString(), "beta": uuid.NewString()}
	executor := workflowexec.NewTenantExecutor(workflowexec.ModeMulti)
	m, err := NewModule(&ModuleConfig{BrokerURL: "tcp://127.0.0.1:1"}, worker.NewMockWorker(), newTestSignalstoreModule(worker.NewMockWorker()), slogt.New(t), WithTenantWorkflowExecutor(executor))
	if err != nil {
		t.Fatal(err)
	}
	w := worker.NewTemporalWorker(tc, queue)
	w.RegisterWorkflow(collectLauncherWorkflowName, m.collectLauncherWorkflow)
	w.RegisterWorkflow(collectWorkflowName, m.collectWorkflow)
	type collection struct {
		tenant, workflowID, runID string
		previous                  collectorState
	}
	collected := make(chan collection, 8)
	w.RegisterActivity(collectActivityName, func(ctx context.Context, previous collectorState) (*collectorState, error) {
		info := activity.GetInfo(ctx)
		tenant := tenantcontext.TenantIDFromActivityContext(ctx)
		collected <- collection{tenant: tenant, workflowID: info.WorkflowExecution.ID, runID: info.WorkflowExecution.RunID, previous: previous}
		if tenant == "alpha" && len(previous.Topics) == 0 {
			return &collectorState{Topics: []string{"checkpoint"}}, nil
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	stop, err := w.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	newSchedule := func(tenantID string) (string, client.ScheduleHandle) {
		t.Helper()
		tenantCtx := tenantcontext.WithTenantIDInContext(tenantcontext.WithTenantUUIDInContext(ctx, tenantUUIDs[tenantID]), tenantID)
		spec := m.ScheduleSpecs(queue)[0]
		spec.ID = ""
		action := *spec.Action.(*client.ScheduleWorkflowAction)
		action.ID = ""
		spec.Action = &action
		id, createErr := executor.CreateOrUpdateSchedule(tenantCtx, tc, workflowexec.TenantScheduleRequest{
			ID: workflowexec.LogicalID(collectScheduleID), ActionID: workflowexec.LogicalID(collectScheduleID), Options: spec,
		})
		if createErr != nil {
			t.Fatal(createErr)
		}
		h := tc.ScheduleClient().GetHandle(tenantCtx, id)
		t.Cleanup(func() {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cleanupCancel()
			_ = h.Delete(cleanupCtx)
		})
		return id, h
	}
	trigger := func(h client.ScheduleHandle) {
		t.Helper()
		if triggerErr := h.Trigger(ctx, client.ScheduleTriggerOptions{}); triggerErr != nil {
			t.Fatal(triggerErr)
		}
	}
	waitCollection := func(tenant string) collection {
		t.Helper()
		select {
		case got := <-collected:
			if got.tenant != tenant {
				t.Fatalf("collector tenant = %q, want %q", got.tenant, tenant)
			}
			return got
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return collection{}
		}
	}
	parentRun := func(h client.ScheduleHandle) client.WorkflowRun {
		t.Helper()
		for ctx.Err() == nil {
			desc, describeErr := h.Describe(ctx)
			if describeErr != nil {
				t.Fatal(describeErr)
			}
			for _, action := range desc.Info.RecentActions {
				if result := action.StartWorkflowResult; result != nil {
					return tc.GetWorkflow(ctx, result.WorkflowID, result.FirstExecutionRunID)
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal(ctx.Err())
		return nil
	}

	id, schedule := newSchedule("alpha")
	trigger(schedule)
	first := waitCollection("alpha")
	successor := waitCollection("alpha")
	if first.workflowID != successor.workflowID || first.runID == successor.runID || len(successor.previous.Topics) != 1 || successor.previous.Topics[0] != "checkpoint" {
		t.Fatalf("collector Continue-As-New state: first=%+v successor=%+v", first, successor)
	}
	originalParent := parentRun(schedule)
	if deleteErr := schedule.Delete(ctx); deleteErr != nil {
		t.Fatal(deleteErr)
	}
	owner, err := tc.DescribeWorkflowExecution(ctx, first.workflowID, "")
	if err != nil || owner.WorkflowExecutionInfo.Status != enums.WORKFLOW_EXECUTION_STATUS_RUNNING {
		t.Fatalf("schedule deletion stopped the collector: status=%v err=%v", owner.GetWorkflowExecutionInfo().GetStatus(), err)
	}

	recreatedID, recreated := newSchedule("alpha")
	if recreatedID != id {
		t.Fatalf("recreated schedule ID = %q, want %q", recreatedID, id)
	}
	trigger(recreated)
	duplicateParent := parentRun(recreated)
	if resultErr := duplicateParent.Get(ctx, nil); resultErr != nil {
		t.Fatalf("duplicate schedule failed instead of yielding: %v", resultErr)
	}
	select {
	case unexpected := <-collected:
		t.Fatalf("duplicate schedule started another collector: %+v", unexpected)
	default:
	}
	if pauseErr := recreated.Pause(ctx, client.SchedulePauseOptions{}); pauseErr != nil {
		t.Fatal(pauseErr)
	}
	owner, err = tc.DescribeWorkflowExecution(ctx, first.workflowID, "")
	if err != nil || owner.WorkflowExecutionInfo.Status != enums.WORKFLOW_EXECUTION_STATUS_RUNNING {
		t.Fatalf("schedule pause stopped the collector: status=%v err=%v", owner.GetWorkflowExecutionInfo().GetStatus(), err)
	}
	_, otherSchedule := newSchedule("beta")
	trigger(otherSchedule)
	other := waitCollection("beta")
	if other.workflowID == first.workflowID || other.workflowID != fmt.Sprintf("beta:%s:%s", tenantUUIDs["beta"], collectOwnerID) {
		t.Fatalf("other tenant collector ID = %q, alpha ID = %q", other.workflowID, first.workflowID)
	}
	if first.workflowID != fmt.Sprintf("alpha:%s:%s", tenantUUIDs["alpha"], collectOwnerID) {
		t.Fatalf("alpha collector ID = %q", first.workflowID)
	}
	if cancelErr := tc.CancelWorkflow(ctx, originalParent.GetID(), originalParent.GetRunID()); cancelErr != nil {
		t.Fatal(cancelErr)
	}
	for ctx.Err() == nil {
		owner, err = tc.DescribeWorkflowExecution(ctx, first.workflowID, "")
		if err == nil && owner.WorkflowExecutionInfo.Status != enums.WORKFLOW_EXECUTION_STATUS_RUNNING {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if ctx.Err() != nil {
		t.Fatal("collector child remained active after cancelling its attached parent")
	}
	if owner.WorkflowExecutionInfo.Status != enums.WORKFLOW_EXECUTION_STATUS_TERMINATED && owner.WorkflowExecutionInfo.Status != enums.WORKFLOW_EXECUTION_STATUS_CANCELED {
		t.Fatalf("collector child status after parent cancellation = %s", owner.WorkflowExecutionInfo.Status)
	}
	// The other tenant's owner remains independent of this cancellation.
	otherOwner, err := tc.DescribeWorkflowExecution(ctx, other.workflowID, "")
	if err != nil || otherOwner.WorkflowExecutionInfo.Status != enums.WORKFLOW_EXECUTION_STATUS_RUNNING {
		t.Fatalf("other tenant collector stopped: status=%v err=%v", otherOwner.GetWorkflowExecutionInfo().GetStatus(), err)
	}
	if cancelErr := tc.CancelWorkflow(ctx, parentRun(otherSchedule).GetID(), ""); cancelErr != nil {
		t.Fatal(cancelErr)
	}
}

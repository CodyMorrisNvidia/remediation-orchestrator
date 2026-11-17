// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package breakfix

import (
	"errors"
	"net/http"
	"reflect"
	"testing"

	"github.com/neilotoole/slogt"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"

	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/scriptworkflow"
	"github.com/dsx-ai-factory/remediation-orchestrator/testenv"
)

func TestExampleRemediationCancellationBeforeResume(t *testing.T) {
	gate := newValidationGate("bcm_example/get_node_status", false)
	t.Cleanup(gate.release)
	f := newRemediationFixture(t, fixtureOptions{turns: repairTurns(true), hook: gate.hook})
	f.submit(t)
	run := f.remediate(t)
	gate.wait(t, run)
	if err := checkRecordedRepair(f.history(t, run), exampleHost); err != nil {
		t.Fatal(err)
	}
	f.assertDrained(t)
	before := f.request(t)
	assertRequestFields(t, before, map[string]any{"status": "remediating", "remediation_applied": true})
	if err := f.env.TemporalService.GetClient().CancelWorkflow(f.env.Context(), run.GetID(), run.GetRunID()); err != nil {
		t.Fatal(err)
	}
	eventually(t, "cancellation request in exact run history", func() (bool, error) {
		for _, event := range f.history(t, run).Root.Events {
			if event.GetWorkflowExecutionCancelRequestedEventAttributes() != nil {
				return true, nil
			}
		}
		return false, errors.New("cancellation event absent")
	})
	gate.release()
	if err := run.Get(f.env.Context(), nil); err != nil && !temporal.IsCanceledError(err) {
		t.Fatal(err)
	}
	request := f.request(t)
	assertRequestFields(t, request, map[string]any{"status": "failed", "error": "remediation workflow canceled", "remediation_applied": true})
	before["status"], before["error"] = "failed", "remediation workflow canceled"
	if !reflect.DeepEqual(before, request) {
		t.Fatalf("cancellation changed existing request fields: want=%v got=%v", before, request)
	}
	assertAbsent(t, request, "validated", "validated_slurm_states", "validated_bcm_status")
	f.assertDrained(t)
	f.assertBCM(t, "UP")
	f.assertPowerCalls(t, 1, http.StatusOK)
	assertNoResume(t, f.history(t, run))
	assertNoResolution(t, f.history(t, run))
}

func TestExampleRemediationTerminationBeforeResume(t *testing.T) {
	gate := newValidationGate("bcm_example/get_node_status", false)
	t.Cleanup(gate.release)
	f := newRemediationFixture(t, fixtureOptions{turns: repairTurns(true), hook: gate.hook})
	f.submit(t)
	run := f.remediate(t)
	gate.wait(t, run)
	if err := checkRecordedRepair(f.history(t, run), exampleHost); err != nil {
		t.Fatal(err)
	}
	before := f.request(t)
	if err := f.env.TemporalService.GetClient().TerminateWorkflow(f.env.Context(), run.GetID(), run.GetRunID(), "composition test interruption"); err != nil {
		t.Fatal(err)
	}
	var terminated *temporal.TerminatedError
	if err := run.Get(f.env.Context(), nil); !errors.As(err, &terminated) {
		t.Fatalf("termination result: %v", err)
	}
	gate.release()
	description, err := f.env.TemporalService.GetClient().DescribeWorkflowExecution(f.env.Context(), run.GetID(), run.GetRunID())
	if err != nil {
		t.Fatal(err)
	}
	if description.WorkflowExecutionInfo.Status != enums.WORKFLOW_EXECUTION_STATUS_TERMINATED {
		t.Fatal("workflow did not terminate")
	}
	if after := f.request(t); !reflect.DeepEqual(before, after) {
		t.Fatalf("termination changed request: before=%v after=%v", before, after)
	}
	f.assertDrained(t)
	f.assertBCM(t, "UP")
	f.assertPowerCalls(t, 1, http.StatusOK)
	assertNoResume(t, f.history(t, run))
	assertNoResolution(t, f.history(t, run))
}

func TestExampleRemediationRecoversAfterWorkerReplacement(t *testing.T) {
	gate := newValidationGate("bcm_example/get_node_status", true)
	t.Cleanup(gate.release)
	f := newRemediationFixture(t, fixtureOptions{turns: repairTurns(true), hook: gate.hook})
	f.submit(t)
	run := f.remediate(t)
	gate.waitRetry(t, f, run)
	before := f.history(t, run)
	if err := checkRecordedRepair(before, exampleHost); err != nil {
		t.Fatal(err)
	}
	assertNoResume(t, before)
	f.assertDrained(t)
	f.assertPowerCalls(t, 1, http.StatusOK)
	beforeCalls := f.llm.callCount()
	oldIdentities := map[string]bool{}
	for _, event := range before.Root.Events {
		if started := event.GetWorkflowTaskStartedEventAttributes(); started != nil {
			oldIdentities[started.Identity] = true
		}
	}
	f.env.TemporalWorker.Stop()
	gate.release()
	if err := f.env.RestartTemporalWorker(); err != nil {
		t.Fatal(err)
	}
	f.await(t, run)
	f.assertResolved(t)
	after := f.history(t, run)
	if after.Root.WorkflowID != before.Root.WorkflowID || after.Root.RunID != before.Root.RunID {
		t.Fatal("worker replacement started a different workflow run")
	}
	newWorker := false
	for _, event := range after.Root.Events {
		if started := event.GetWorkflowTaskStartedEventAttributes(); started != nil && started.Identity != "" && !oldIdentities[started.Identity] {
			newWorker = true
		}
		if event.GetWorkflowExecutionCancelRequestedEventAttributes() != nil || event.GetWorkflowExecutionTerminatedEventAttributes() != nil {
			t.Fatal("worker replacement canceled or terminated the run")
		}
	}
	if !newWorker {
		t.Fatal("no workflow task was processed by a fresh worker identity")
	}
	if len(after.Descendants) != len(before.Descendants) {
		t.Fatal("worker replacement launched another agent child")
	}
	f.assertPowerCalls(t, 1, http.StatusOK)
	if f.llm.callCount() != beforeCalls {
		t.Fatal("worker replacement repeated agent execution")
	}
	if err := checkExampleResumeAfterValidation(after, exampleHost); err != nil {
		t.Fatal(err)
	}
	request := f.request(t)
	node := f.node(t)
	powerCalls := f.bcm.powerCalls()
	var replayOptions []scriptworkflow.ReplayerOption
	if builder := f.env.RuntimeBuilder(); builder != nil {
		replayOptions = append(replayOptions, scriptworkflow.WithReplayRuntimeBuilder(builder))
	}
	if _, err := scriptworkflow.Replay(f.env.Context(), f.env.TemporalService.GetClient(), log.NewStructuredLogger(slogt.New(t)), f.env.Runtime, run.GetID(), run.GetRunID(), replayOptions...); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(request, f.request(t)) || !reflect.DeepEqual(node, f.node(t)) || !reflect.DeepEqual(powerCalls, f.bcm.powerCalls()) || f.llm.callCount() != beforeCalls {
		t.Fatal("replay changed recorded request or external effects")
	}
}

func TestExampleRemediationCancellationPreservesAbsentAndResolvedRequests(t *testing.T) {
	f := newRemediationFixture(t, fixtureOptions{})
	for _, state := range []string{"absent", "resolved"} {
		t.Run(state, func(t *testing.T) {
			if state == "resolved" {
				f.seedRequest(t, map[string]any{"hostname": exampleHost, "status": "resolved", "validated": true, "marker": "preserve"})
			}
			before := f.request(t)
			_, _, err := testenv.ExecuteStarlarkFunction[any](f.env, "example_remediation.star", "remediation_cancel_handler", map[string]any{"hostname": exampleHost})
			if err != nil {
				t.Fatal(err)
			}
			if after := f.request(t); !reflect.DeepEqual(before, after) {
				t.Fatalf("cancellation overwrote %s request: %v", state, after)
			}
		})
	}
	f.assertPowerCalls(t, 0, 0)
}

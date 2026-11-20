// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"bytes"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/converter"
	temporallog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

func TestForwardWorkflowTargetsCapturedRunsWithoutRetryingRejectedSignals(t *testing.T) {
	var logs bytes.Buffer
	suite := &testsuite.WorkflowTestSuite{}
	suite.SetLogger(temporallog.NewStructuredLogger(slog.New(slog.NewJSONHandler(&logs, nil))))
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(ForwardWorkflow)
	var calls []string
	first := forwardingRecipient{"first", "run-1", "signal-1"}
	second := forwardingRecipient{"second", "run-2", "signal-2"}
	third := forwardingRecipient{"third", "run-3", "signal-3"}
	env.OnSignalExternalWorkflow("default-test-namespace", first.WorkflowID, first.RunID, first.SignalName, "café").Return(nil).Run(func(mock.Arguments) { calls = append(calls, "first:café") }).Once()
	env.OnSignalExternalWorkflow("default-test-namespace", second.WorkflowID, second.RunID, second.SignalName, "café").Return(errors.New("signal count exceeded")).Run(func(mock.Arguments) { calls = append(calls, "second:rejected") }).Once()
	env.OnSignalExternalWorkflow("default-test-namespace", first.WorkflowID, first.RunID, first.SignalName, "two").Return(nil).Run(func(mock.Arguments) { calls = append(calls, "first:two") }).Once()
	env.OnSignalExternalWorkflow("default-test-namespace", third.WorkflowID, third.RunID, third.SignalName, "two").Return(nil).Run(func(mock.Arguments) {
		calls = append(calls, "third:two")
		env.SetContinueAsNewSuggested(true)
	}).Once()
	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflowNoRejection(forwarderUpdateName, "first-update", t, forwardingMessage{Topic: "events", Payload: "café", Recipients: []forwardingRecipient{first, second}})
		env.UpdateWorkflowNoRejection(forwarderUpdateName, "second-update", t, forwardingMessage{Topic: "events", Payload: "two", Recipients: []forwardingRecipient{first, third}})
	}, 0)
	env.ExecuteWorkflow(ForwardWorkflow, []forwardingMessage(nil))
	var continued *workflow.ContinueAsNewError
	if err := env.GetWorkflowError(); !errors.As(err, &continued) {
		t.Fatalf("workflow error = %v, want continue-as-new", err)
	}
	var pending []forwardingMessage
	if err := converter.GetDefaultDataConverter().FromPayloads(continued.Input, &pending); err != nil || len(pending) != 0 {
		t.Fatalf("rollover carried unfinished messages = %+v, err = %v", pending, err)
	}
	want := []string{"first:café", "second:rejected", "first:two", "third:two"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("native signal commands = %v, want %v", calls, want)
	}
	for _, want := range []struct {
		message, workflowID, payload string
	}{
		{"MQTT signal delivered", "first", "café"},
		{"MQTT subscriber signal rejected", "second", "café"},
	} {
		record := mqttLogRecord(t, &logs, want.message)
		if record["topic"] != "events" || record["payload_bytes"] != float64(len(want.payload)) || record["workflow_id"] != want.workflowID || record["run_id"] == nil || record["signal_name"] == nil {
			t.Fatalf("forwarder log missing delivery context: %v", record)
		}
		if _, present := record["payload"]; present {
			t.Fatalf("forwarder log contains raw payload: %v", record)
		}
	}
	env.AssertExpectations(t)
}

func TestForwardWorkflowMissingRunIsTerminalForOneRecipient(t *testing.T) {
	var logs bytes.Buffer
	suite := &testsuite.WorkflowTestSuite{}
	suite.SetLogger(temporallog.NewStructuredLogger(slog.New(slog.NewJSONHandler(&logs, nil))))
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(ForwardWorkflow)
	env.OnSignalExternalWorkflow("default-test-namespace", "gone", "captured-run", "signal", "opaque").Return(&temporal.UnknownExternalWorkflowExecutionError{}).Once()
	env.OnSignalExternalWorkflow("default-test-namespace", "live", "other-run", "signal", "opaque").Return(nil).Run(func(mock.Arguments) { env.SetContinueAsNewSuggested(true) }).Once()
	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflowNoRejection(forwarderUpdateName, "update", t, forwardingMessage{Topic: "events", Payload: "opaque", Recipients: []forwardingRecipient{{"gone", "captured-run", "signal"}, {"live", "other-run", "signal"}}})
	}, 0)
	env.ExecuteWorkflow(ForwardWorkflow, []forwardingMessage(nil))
	var continued *workflow.ContinueAsNewError
	if err := env.GetWorkflowError(); !errors.As(err, &continued) {
		t.Fatalf("workflow error = %v, want continue-as-new", err)
	}
	record := mqttLogRecord(t, &logs, "MQTT subscriber workflow not found; delivery skipped")
	if record["topic"] != "events" || record["payload_bytes"] != float64(len("opaque")) || record["workflow_id"] != "gone" || record["run_id"] != "captured-run" || record["signal_name"] != "signal" || record["error"] == nil {
		t.Fatalf("missing-run log missing delivery context: %v", record)
	}
	if _, present := record["payload"]; present {
		t.Fatalf("missing-run log contains raw payload: %v", record)
	}
	env.AssertExpectations(t)
}

func TestForwardWorkflowRejectsOversizedCheckpointBeforeAcceptance(t *testing.T) {
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.RegisterWorkflow(ForwardWorkflow)
	rejected := false
	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflow(forwarderUpdateName, "oversized", &testsuite.TestUpdateCallback{
			OnReject:   func(err error) { rejected = strings.Contains(err.Error(), "checkpoint exceeds") },
			OnAccept:   func() { t.Error("oversized checkpoint accepted") },
			OnComplete: func(any, error) { t.Error("oversized checkpoint completed") },
		}, forwardingMessage{Payload: strings.Repeat("x", maxForwardingCheckpointBytes), Recipients: []forwardingRecipient{{"id", "run", "name"}}})
		env.UpdateWorkflowNoRejection(forwarderUpdateName, "accepted", t, forwardingMessage{Payload: "small", Recipients: []forwardingRecipient{{"id", "run", "name"}}})
	}, 0)
	env.OnSignalExternalWorkflow("default-test-namespace", "id", "run", "name", "small").Return(nil).Run(func(mock.Arguments) { env.SetContinueAsNewSuggested(true) }).Once()
	env.ExecuteWorkflow(ForwardWorkflow, []forwardingMessage(nil))
	if !rejected {
		t.Fatal("oversized update was not rejected by the validator")
	}
	var continued *workflow.ContinueAsNewError
	if err := env.GetWorkflowError(); !errors.As(err, &continued) {
		t.Fatalf("workflow error = %v, want continue-as-new", err)
	}
	env.AssertExpectations(t)
}

func TestForwardWorkflowRollsOverWithUnfinishedRecipientsAndQueuedUpdates(t *testing.T) {
	first := forwardingRecipient{"first", "run-1", "signal"}
	second := forwardingRecipient{"second", "run-2", "signal"}
	third := forwardingRecipient{"third", "run-3", "signal"}
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.RegisterWorkflow(ForwardWorkflow)
	env.OnSignalExternalWorkflow("default-test-namespace", first.WorkflowID, first.RunID, first.SignalName, "one").Return(nil).Run(func(mock.Arguments) {
		env.SetContinueAsNewSuggested(true)
	}).Once()
	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflowNoRejection(forwarderUpdateName, "first", t, forwardingMessage{Payload: "one", Recipients: []forwardingRecipient{first, second}})
		env.UpdateWorkflowNoRejection(forwarderUpdateName, "second", t, forwardingMessage{Payload: "two", Recipients: []forwardingRecipient{third}})
	}, 0)
	env.ExecuteWorkflow(ForwardWorkflow, []forwardingMessage(nil))
	var continued *workflow.ContinueAsNewError
	if err := env.GetWorkflowError(); !errors.As(err, &continued) {
		t.Fatalf("first run error = %v", err)
	}
	var pending []forwardingMessage
	if err := converter.GetDefaultDataConverter().FromPayloads(continued.Input, &pending); err != nil {
		t.Fatal(err)
	}
	want := []forwardingMessage{{Payload: "one", Recipients: []forwardingRecipient{second}}, {Payload: "two", Recipients: []forwardingRecipient{third}}}
	if !reflect.DeepEqual(pending, want) {
		t.Fatalf("rollover checkpoint = %+v, want %+v", pending, want)
	}
	env.AssertExpectations(t)

	successor := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	successor.RegisterWorkflow(ForwardWorkflow)
	successor.OnSignalExternalWorkflow("default-test-namespace", second.WorkflowID, second.RunID, second.SignalName, "one").Return(nil).Once()
	successor.OnSignalExternalWorkflow("default-test-namespace", third.WorkflowID, third.RunID, third.SignalName, "two").Return(nil).Run(func(mock.Arguments) { successor.SetContinueAsNewSuggested(true) }).Once()
	successor.ExecuteWorkflow(ForwardWorkflow, pending)
	if err := successor.GetWorkflowError(); !errors.As(err, &continued) {
		t.Fatalf("successor error = %v", err)
	}
	successor.AssertExpectations(t)
}

func TestForwardWorkflowUpdateDuringOutstandingSignalPreservesRecipientProgress(t *testing.T) {
	a := forwardingRecipient{"a", "run-a", "signal"}
	b := forwardingRecipient{"b", "run-b", "signal"}
	c := forwardingRecipient{"c", "run-c", "signal"}
	var calls []string
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.RegisterWorkflow(ForwardWorkflow)
	env.OnSignalExternalWorkflow("default-test-namespace", a.WorkflowID, a.RunID, a.SignalName, "first").After(200 * time.Millisecond).Return(nil).Run(func(mock.Arguments) {
		calls = append(calls, "a")
		env.SetContinueAsNewSuggested(true)
	}).Once()
	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflowNoRejection(forwarderUpdateName, "first", t, forwardingMessage{Payload: "first", Recipients: []forwardingRecipient{a, b}})
	}, 0)
	env.RegisterDelayedCallback(func() {
		env.UpdateWorkflowNoRejection(forwarderUpdateName, "second", t, forwardingMessage{Payload: "second", Recipients: []forwardingRecipient{c}})
	}, 10*time.Millisecond)
	env.ExecuteWorkflow(ForwardWorkflow, []forwardingMessage(nil))
	var continued *workflow.ContinueAsNewError
	if err := env.GetWorkflowError(); !errors.As(err, &continued) {
		t.Fatalf("first run error = %v, want continue-as-new", err)
	}
	var pending []forwardingMessage
	if err := converter.GetDefaultDataConverter().FromPayloads(continued.Input, &pending); err != nil {
		t.Fatal(err)
	}
	want := []forwardingMessage{{Payload: "first", Recipients: []forwardingRecipient{b}}, {Payload: "second", Recipients: []forwardingRecipient{c}}}
	if !reflect.DeepEqual(pending, want) {
		t.Fatalf("checkpoint after a and concurrent update = %+v, want %+v", pending, want)
	}
	env.AssertExpectations(t)

	successor := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	successor.RegisterWorkflow(ForwardWorkflow)
	successor.OnSignalExternalWorkflow("default-test-namespace", b.WorkflowID, b.RunID, b.SignalName, "first").Return(nil).Run(func(mock.Arguments) { calls = append(calls, "b") }).Once()
	successor.OnSignalExternalWorkflow("default-test-namespace", c.WorkflowID, c.RunID, c.SignalName, "second").Return(nil).Run(func(mock.Arguments) {
		calls = append(calls, "c")
		successor.SetContinueAsNewSuggested(true)
	}).Once()
	successor.ExecuteWorkflow(ForwardWorkflow, pending)
	if err := successor.GetWorkflowError(); !errors.As(err, &continued) {
		t.Fatalf("successor error = %v, want continue-as-new", err)
	}
	if !reflect.DeepEqual(calls, []string{"a", "b", "c"}) {
		t.Fatalf("signal order = %v, want a once followed by b, c", calls)
	}
	successor.AssertExpectations(t)
}

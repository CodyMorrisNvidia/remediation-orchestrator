// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/neilotoole/slogt"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/workflow"

	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/signalstore"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/temporaltest"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/worker"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/workflowexec"
)

func TestForwarderUpdateNeedsWorkerBeforeBrokerAck(t *testing.T) {
	server, err := temporaltest.GetSharedServer(t.Context(), slogt.New(t))
	if err != nil {
		t.Fatal(err)
	}
	instance, err := server.NewNamespace(t.Context(), slogt.New(t), t.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Shutdown()
	tc := instance.GetClient()
	const queue = "mqtt-forwarder-test"
	firstSignal, secondSignal := uuid.New(), uuid.New()
	recipient := func(ctx workflow.Context, signalName string) (string, error) {
		var payload string
		workflow.GetSignalChannel(ctx, signalName).Receive(ctx, &payload)
		return payload, nil
	}
	first := worker.NewTemporalWorker(tc, queue)
	first.RegisterWorkflow("test/recipient", recipient)
	RegisterForwarder(first)
	stop, err := first.Start()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
	defer cancel()
	run, err := tc.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: "recipient", TaskQueue: queue}, "test/recipient", firstSignal.String())
	if err != nil {
		stop()
		t.Fatal(err)
	}
	stop()
	store := &mockSignalstoreClient{signals: []signalstore.Signal{{
		ID: firstSignal, Kind: signalKind, WorkflowID: run.GetID(), RunID: run.GetRunID(),
		Metadata: map[string]any{"topic": "topic"},
	}}}
	registry, err := newTopicRegistry(nil, tc, store, slogt.New(t))
	if err != nil {
		t.Fatal(err)
	}
	registry.taskQueue = queue
	registry.tenantExecutor = workflowexec.NewTenantExecutor(workflowexec.ModeSingle)
	registry.register("topic", run.GetID(), run.GetRunID(), firstSignal.String())
	attemptCtx, stopAttempt := context.WithTimeout(ctx, 500*time.Millisecond)
	brokerHandler, _, drain := newCollectorCallbacks(attemptCtx, registry)
	message := &mockMessage{topic: "topic", payload: []byte("opaque payload")}
	brokerHandler(nil, message)
	drain()
	stopAttempt()
	if message.isAcknowledged() {
		t.Fatal("broker message ACKed without a forwarder worker")
	}
	successor := worker.NewTemporalWorker(tc, queue)
	successor.RegisterWorkflow("test/recipient", recipient)
	RegisterForwarder(successor)
	stopSuccessor, err := successor.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer stopSuccessor()
	second, err := tc.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: "second-recipient", TaskQueue: queue}, "test/recipient", secondSignal.String())
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.acceptForwarding(ctx, forwardingMessage{
		Topic: "topic", Payload: "accepted",
		Recipients: []forwardingRecipient{{WorkflowID: second.GetID(), RunID: second.GetRunID(), SignalName: secondSignal.String()}},
	}); err != nil {
		t.Fatalf("update admission with worker: %v", err)
	}
	var got string
	if err := second.Get(ctx, &got); err != nil || got != "accepted" {
		t.Fatalf("admitted update delivery = %q, error %v", got, err)
	}
}

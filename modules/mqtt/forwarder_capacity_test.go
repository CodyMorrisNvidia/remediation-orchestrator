// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"fmt"
	"strings"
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

func TestForwarderUpdateAdmissionBoundsFanoutAndRollover(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	logger := slogt.New(t)
	server, err := temporaltest.GetSharedServer(ctx, logger)
	if err != nil {
		t.Fatal(err)
	}
	instance, err := server.NewNamespace(ctx, logger, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Shutdown()
	tc := instance.GetClient()
	const queue = "mqtt-capacity-test"
	const recipients = 16
	signalIDs := make([]uuid.UUID, recipients)
	for i := range signalIDs {
		signalIDs[i] = uuid.New()
	}
	raceID := uuid.New()
	receiver := func(ctx workflow.Context) (int, error) {
		for i := range recipients {
			var payload string
			workflow.GetSignalChannel(ctx, signalIDs[i].String()).Receive(ctx, &payload)
			if len(payload) != 380*1024 {
				return 0, fmt.Errorf("signal %d payload length = %d", i, len(payload))
			}
		}
		return recipients, nil
	}
	raceReceiver := func(ctx workflow.Context) (string, error) {
		var payload string
		workflow.GetSignalChannel(ctx, raceID.String()).Receive(ctx, &payload)
		return payload, nil
	}
	w := worker.NewTemporalWorker(tc, queue)
	w.RegisterWorkflow("test/receiver", receiver)
	w.RegisterWorkflow("test/race-receiver", raceReceiver)
	RegisterForwarder(w)
	stop, err := w.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	recipient, err := tc.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: "receiver", TaskQueue: queue}, "test/receiver")
	if err != nil {
		t.Fatal(err)
	}
	forwarder, err := tc.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: "mqtt-forward", TaskQueue: queue}, forwarderWorkflowName, []forwardingMessage(nil))
	if err != nil {
		t.Fatal(err)
	}
	mqttClient := newMockMQTTClient()
	store := &mockSignalstoreClient{}
	registry, err := newTopicRegistry(mqttClient, tc, store, logger)
	if err != nil {
		t.Fatal(err)
	}
	registry.taskQueue = queue
	registry.tenantExecutor = workflowexec.NewTenantExecutor(workflowexec.ModeSingle)
	for _, id := range signalIDs {
		store.signals = append(store.signals, signalstore.Signal{
			ID: id, Kind: signalKind, WorkflowID: recipient.GetID(), RunID: recipient.GetRunID(),
			Metadata: map[string]any{"topic": "topic"},
		})
		registry.register("topic", recipient.GetID(), recipient.GetRunID(), id.String())
	}
	if err = registry.reconcileBrokerSession(ctx, nil, true); err != nil {
		t.Fatal(err)
	}
	handler, reconnect, drain := newCollectorCallbacks(ctx, registry)
	mqttClient.defaultHandler = handler
	tooLarge := mqttClient.simulateMessage("topic", strings.Repeat("x", maxForwardingCheckpointBytes))
	if tooLarge.isAcknowledged() {
		t.Fatal("broker acknowledged update rejected by capacity validator")
	}
	select {
	case <-reconnect:
	default:
		t.Fatal("rejected update did not request broker redelivery")
	}
	drain()

	acceptedHandler, _, drainAccepted := newCollectorCallbacks(ctx, registry)
	mqttClient.defaultHandler = acceptedHandler
	defer drainAccepted()
	accepted := mqttClient.simulateMessage("topic", strings.Repeat("p", 380*1024))
	if !accepted.isAcknowledged() {
		t.Fatal("broker did not acknowledge completed update admission")
	}
	// This update can meet the previous run while it is forwarding the large
	// fanout or while its Continue-As-New is closing. ACK means the handler
	// finished; an error leaves the broker message for redelivery.
	raceRun, err := tc.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: "race-receiver", TaskQueue: queue}, "test/race-receiver")
	if err != nil {
		t.Fatal(err)
	}
	raceClient := newMockMQTTClient()
	raceStore := &mockSignalstoreClient{signals: []signalstore.Signal{{
		ID: raceID, Kind: signalKind, WorkflowID: raceRun.GetID(), RunID: raceRun.GetRunID(),
		Metadata: map[string]any{"topic": "race"},
	}}}
	raceRegistry, err := newTopicRegistry(raceClient, tc, raceStore, logger)
	if err != nil {
		t.Fatal(err)
	}
	raceRegistry.taskQueue = queue
	raceRegistry.tenantExecutor = workflowexec.NewTenantExecutor(workflowexec.ModeSingle)
	raceRegistry.register("race", raceRun.GetID(), raceRun.GetRunID(), raceID.String())
	if err = raceRegistry.reconcileBrokerSession(ctx, nil, true); err != nil {
		t.Fatal(err)
	}
	raceHandler, _, drainRace := newCollectorCallbacks(ctx, raceRegistry)
	raceClient.defaultHandler = raceHandler
	defer drainRace()
	raceDone := make(chan *mockMessage, 1)
	go func() { raceDone <- raceClient.simulateMessage("race", "during-rollover") }()

	var got int
	if err := recipient.Get(ctx, &got); err != nil || got != recipients {
		t.Fatalf("fanout delivered %d of %d signals: %v", got, recipients, err)
	}
	raceMessage := <-raceDone
	t.Logf("concurrent update broker ACK=%t", raceMessage.isAcknowledged())
	if raceMessage.isAcknowledged() {
		var raceValue string
		if err := raceRun.Get(ctx, &raceValue); err != nil || raceValue != "during-rollover" {
			t.Fatalf("acknowledged racing update delivered %q: %v", raceValue, err)
		}
	}
	for {
		desc, err := tc.DescribeWorkflowExecution(ctx, forwarder.GetID(), "")
		if err != nil {
			t.Fatal(err)
		}
		if desc.WorkflowExecutionInfo.Execution.RunId != forwarder.GetRunID() {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("fanout did not roll over before history limit: %v", ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

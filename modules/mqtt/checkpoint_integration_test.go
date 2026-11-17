// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"slices"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
	"github.com/google/uuid"
	broker "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/hooks/auth"
	"github.com/mochi-mqtt/server/v2/listeners"
	"github.com/mochi-mqtt/server/v2/packets"
	"github.com/neilotoole/slogt"
	"go.opentelemetry.io/otel"
	enums "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"
	sdkworker "go.temporal.io/sdk/worker"

	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/signalstore"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/temporalutil"
)

type missingGrantHook struct{ broker.HookBase }

func (*missingGrantHook) ID() string              { return "missing-grant-test" }
func (*missingGrantHook) Provides(code byte) bool { return code == broker.OnSubscribe }
func (*missingGrantHook) OnSubscribe(_ *broker.Client, pk packets.Packet) packets.Packet {
	if len(pk.Filters) == 1 && pk.Filters[0].Filter == "z/failing" {
		// The client sees a SUBACK with no matching grant after sending the
		// filter. This models an uncertain broker outcome, not a denial.
		pk.Filters = nil
	}
	return pk
}

func TestCollectorPartialInitialReconcileHeartbeatsHints(t *testing.T) {
	server := broker.New(nil)
	if err := server.AddHook(new(auth.AllowHook), nil); err != nil {
		t.Fatal(err)
	}
	if err := server.AddHook(new(missingGrantHook), nil); err != nil {
		t.Fatal(err)
	}
	listener := listeners.NewTCP(listeners.Config{ID: "checkpoint", Address: "127.0.0.1:0"})
	if err := server.AddListener(listener); err != nil {
		t.Fatal(err)
	}
	if err := server.Serve(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := server.Close(); err != nil {
			t.Error(err)
		}
	})
	address := "tcp://" + listener.Address()
	primer := paho.NewClient(paho.NewClientOptions().AddBroker(address).SetClientID("maestro-mqtt").SetCleanSession(false).SetAutoReconnect(false))
	if token := primer.Connect(); !token.WaitTimeout(5*time.Second) || token.Error() != nil {
		t.Fatalf("prime persistent broker session: %v", token.Error())
	}
	primer.Disconnect(0)

	sc := &mockSignalstoreClient{}
	for _, topic := range []string{"a/old", "b/healthy", "z/failing"} {
		sc.signals = append(sc.signals, signalstore.Signal{ID: uuid.New(), WorkflowID: "workflow", RunID: "run", Metadata: map[string]any{"topic": topic}})
	}
	tc := &mockTemporalClient{DescribeWorkflowExecutionFunc: func(context.Context, string, string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
		return &workflowservice.DescribeWorkflowExecutionResponse{WorkflowExecutionInfo: &workflow.WorkflowExecutionInfo{Status: enums.WORKFLOW_EXECUTION_STATUS_RUNNING}}, nil
	}}
	counter, err := otel.GetMeterProvider().Meter("mqtt-checkpoint-test").Int64Counter("mqtt_checkpoint_test_completions")
	if err != nil {
		t.Fatal(err)
	}
	m := &Module{runtime: newRuntime(&ModuleConfig{BrokerURL: address}, sc, slogt.New(t)), consumerHealthChecks: counter}
	env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
	env.SetTestTimeout(15 * time.Second)
	env.SetWorkerOptions(sdkworker.Options{BackgroundActivityContext: temporalutil.WithClient(context.Background(), tc)})
	env.RegisterActivity(m.collectActivity)
	env.SetHeartbeatDetails(collectorState{BrokerURL: address, ClientID: "maestro-mqtt", Topics: []string{"a/old"}})
	var checkpoints []collectorState
	env.SetOnActivityHeartbeatListener(func(_ *activity.Info, details converter.EncodedValues) {
		var state collectorState
		if err := details.Get(&state); err != nil {
			t.Errorf("decode checkpoint: %v", err)
		}
		checkpoints = append(checkpoints, state)
	})
	if _, err := env.ExecuteActivity(m.collectActivity, collectorState{}); err == nil {
		t.Fatal("missing SUBACK grant did not end initial reconciliation")
	}
	if len(checkpoints) == 0 {
		t.Fatal("initial reconciliation recorded no heartbeat")
	}
	got := checkpoints[len(checkpoints)-1]
	if got.BrokerURL != address || got.ClientID != "maestro-mqtt" || !slices.Equal(got.Topics, []string{"a/old", "b/healthy", "z/failing"}) {
		t.Fatalf("checkpoint after partial initial reconcile = %+v", got)
	}
}

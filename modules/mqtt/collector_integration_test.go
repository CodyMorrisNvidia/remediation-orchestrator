// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"errors"
	"sync/atomic"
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
	"go.temporal.io/sdk/testsuite"
	sdkworker "go.temporal.io/sdk/worker"

	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/signalstore"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/temporalutil"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/tenant"
)

type collectorBrokerHook struct {
	broker.HookBase
	subscribed chan struct{}
	acked      chan struct{}
}

func (*collectorBrokerHook) ID() string { return "collector-test" }
func (*collectorBrokerHook) Provides(b byte) bool {
	return b == broker.OnSubscribed || b == broker.OnQosComplete
}

func (h *collectorBrokerHook) OnSubscribed(cl *broker.Client, _ packets.Packet, _ []byte) {
	if cl.ID == "maestro-mqtt" {
		select {
		case h.subscribed <- struct{}{}:
		default:
		}
	}
}

func (h *collectorBrokerHook) OnQosComplete(cl *broker.Client, _ packets.Packet) {
	if cl.ID == "maestro-mqtt" {
		select {
		case h.acked <- struct{}{}:
		default:
		}
	}
}

func TestCollectorActivityBrokerDeliveryAndRedelivery(t *testing.T) {
	server := broker.New(nil)
	if err := server.AddHook(new(auth.AllowHook), nil); err != nil {
		t.Fatal(err)
	}
	hook := &collectorBrokerHook{subscribed: make(chan struct{}, 4), acked: make(chan struct{}, 4)}
	if err := server.AddHook(hook, nil); err != nil {
		t.Fatal(err)
	}
	listener := listeners.NewTCP(listeners.Config{ID: "collector", Address: "127.0.0.1:0"})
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

	publisher := paho.NewClient(paho.NewClientOptions().AddBroker(address).SetClientID("publisher").SetAutoReconnect(false))
	if token := publisher.Connect(); !token.WaitTimeout(5*time.Second) || token.Error() != nil {
		t.Fatalf("publisher connect: %v", token.Error())
	}
	defer publisher.Disconnect(0)

	var failLookup, changeConfig, blockHandoff atomic.Bool
	handoffPending := make(chan struct{}, 1)
	delivered := make(chan string, 4)
	sc := &mockSignalstoreClient{signals: []signalstore.Signal{{ID: uuid.New(), WorkflowID: "recipient", RunID: "run", Metadata: map[string]any{"topic": "sensors/temp"}}}, getErrFor: func() error {
		if failLookup.Load() {
			return errors.New("store unavailable")
		}
		return nil
	}}
	tc := &mockTemporalClient{
		DescribeWorkflowExecutionFunc: func(context.Context, string, string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			return &workflowservice.DescribeWorkflowExecutionResponse{WorkflowExecutionInfo: &workflow.WorkflowExecutionInfo{Status: enums.WORKFLOW_EXECUTION_STATUS_RUNNING}}, nil
		},
		SignalWorkflowFunc: func(ctx context.Context, _, _, _ string, arg interface{}) error {
			if blockHandoff.Load() {
				handoffPending <- struct{}{}
				<-ctx.Done()
				return ctx.Err()
			}
			delivered <- arg.(string)
			return nil
		},
	}
	counter, err := otel.GetMeterProvider().Meter("mqtt-broker-test").Int64Counter("mqtt_broker_test_completions")
	if err != nil {
		t.Fatal(err)
	}
	m := &Module{runtime: newRuntime(&ModuleConfig{BrokerURL: address}, sc, slogt.New(t)), consumerHealthChecks: counter}
	type outcome struct {
		state collectorState
		err   error
	}
	start := func(previous collectorState) (<-chan outcome, context.CancelFunc) {
		ctx, cancel := context.WithCancel(temporalutil.WithClient(context.Background(), tc))
		ctx = tenant.WithConfigRefChangeProbe(ctx, func(context.Context) (bool, error) { return changeConfig.Load(), nil })
		var suite testsuite.WorkflowTestSuite
		env := suite.NewTestActivityEnvironment()
		env.SetTestTimeout(12 * time.Second)
		env.SetWorkerOptions(sdkworker.Options{BackgroundActivityContext: ctx})
		env.RegisterActivity(m.collectActivity)
		done := make(chan outcome, 1)
		go func() {
			result, err := env.ExecuteActivity(m.collectActivity, previous)
			var state collectorState
			if err == nil {
				err = result.Get(&state)
			}
			done <- outcome{state: state, err: err}
		}()
		return done, cancel
	}
	await := func(ch <-chan struct{}, label string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for %s", label)
		}
	}
	drainSubscriptions := func() {
		for {
			select {
			case <-hook.subscribed:
			default:
				return
			}
		}
	}
	awaitSubscription := func(done <-chan outcome, label string) {
		t.Helper()
		select {
		case <-hook.subscribed:
		case result := <-done:
			t.Fatalf("collector ended before %s: %v", label, result.err)
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for %s", label)
		}
	}
	awaitDelivery := func(done <-chan outcome, want string) {
		t.Helper()
		select {
		case got := <-delivered:
			if got != want {
				t.Fatalf("signal = %q, want %q", got, want)
			}
		case result := <-done:
			t.Fatalf("collector ended before delivery of %q: %v", want, result.err)
		case <-time.After(10 * time.Second):
			t.Fatalf("broker did not deliver %q", want)
		}
	}
	publish := func(body string) {
		t.Helper()
		token := publisher.Publish("sensors/temp", 1, false, body)
		if !token.WaitTimeout(5*time.Second) || token.Error() != nil {
			t.Fatalf("publish: %v", token.Error())
		}
	}
	waitOutcome := func(done <-chan outcome) outcome {
		t.Helper()
		select {
		case result := <-done:
			return result
		case <-time.After(12 * time.Second):
			t.Fatal("collector did not return")
			return outcome{}
		}
	}

	drainSubscriptions()
	first, stopFirst := start(collectorState{})
	defer stopFirst()
	awaitSubscription(first, "first subscription")
	publish("delivered")
	awaitDelivery(first, "delivered")
	await(hook.acked, "broker PUBACK after signal")
	changeConfig.Store(true)
	firstResult := waitOutcome(first)
	if firstResult.err != nil || len(firstResult.state.Topics) != 1 || firstResult.state.Topics[0] != "sensors/temp" {
		t.Fatalf("config-change checkpoint = %+v, error = %v", firstResult.state, firstResult.err)
	}
	changeConfig.Store(false)

	drainSubscriptions()
	second, stopSecond := start(firstResult.state)
	defer stopSecond()
	awaitSubscription(second, "resumed subscription")
	publish("second-session primer")
	awaitDelivery(second, "second-session primer")
	await(hook.acked, "broker PUBACK after second-session primer")
	failLookup.Store(true)
	publish("retry")
	if result := waitOutcome(second); result.err == nil {
		t.Fatal("failed lookup did not end the activity")
	}
	select {
	case <-hook.acked:
		t.Fatal("failed lookup ACKed the delivery")
	default:
	}
	failLookup.Store(false)

	drainSubscriptions()
	third, stopThird := start(firstResult.state)
	defer stopThird()
	awaitSubscription(third, "third subscription")
	awaitDelivery(third, "retry")
	await(hook.acked, "broker PUBACK after redelivery")
	stopThird()
	_ = waitOutcome(third)

	drainSubscriptions()
	fourth, stopFourth := start(firstResult.state)
	defer stopFourth()
	awaitSubscription(fourth, "handoff subscription")
	publish("fourth-session primer")
	awaitDelivery(fourth, "fourth-session primer")
	await(hook.acked, "broker PUBACK after fourth-session primer")
	blockHandoff.Store(true)
	publish("interrupted")
	await(handoffPending, "pending recipient handoff")
	stopFourth()
	_ = waitOutcome(fourth)
	select {
	case <-hook.acked:
		t.Fatal("interrupted handoff ACKed the delivery")
	default:
	}
	blockHandoff.Store(false)
	drainSubscriptions()
	fifth, stopFifth := start(firstResult.state)
	defer stopFifth()
	awaitSubscription(fifth, "fifth subscription")
	awaitDelivery(fifth, "interrupted")
	await(hook.acked, "broker PUBACK after interrupted redelivery")
	stopFifth()
	_ = waitOutcome(fifth)
}

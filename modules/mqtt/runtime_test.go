// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"errors"
	"slices"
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
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"
	sdkworker "go.temporal.io/sdk/worker"

	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/signalstore"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/temporalutil"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/tenant"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/workflowexec"
)

func startCollectorBroker(t *testing.T, hooks ...broker.Hook) string {
	t.Helper()
	server := broker.New(nil)
	if err := server.AddHook(new(auth.AllowHook), nil); err != nil {
		t.Fatal(err)
	}
	for _, hook := range hooks {
		if err := server.AddHook(hook, nil); err != nil {
			t.Fatal(err)
		}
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
	return "tcp://" + listener.Address()
}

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

func TestCollectorActivityBrokerAdmissionAndRedelivery(t *testing.T) {
	hook := &collectorBrokerHook{subscribed: make(chan struct{}, 4), acked: make(chan struct{}, 4)}
	address := startCollectorBroker(t, hook)

	publisher := paho.NewClient(paho.NewClientOptions().AddBroker(address).SetClientID("publisher").SetAutoReconnect(false))
	if token := publisher.Connect(); !token.WaitTimeout(5*time.Second) || token.Error() != nil {
		t.Fatalf("publisher connect: %v", token.Error())
	}
	defer publisher.Disconnect(0)

	var failLookup, changeConfig, blockAdmission atomic.Bool
	admissionPending := make(chan struct{}, 1)
	admitted := make(chan string, 4)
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
		AdmitFunc: func(ctx context.Context, _ string, message forwardingMessage, _ client.StartWorkflowOptions) error {
			if blockAdmission.Load() {
				admissionPending <- struct{}{}
				<-ctx.Done()
				return ctx.Err()
			}
			admitted <- message.Payload
			return nil
		},
	}
	counter, err := otel.GetMeterProvider().Meter("mqtt-broker-test").Int64Counter("mqtt_broker_test_completions")
	if err != nil {
		t.Fatal(err)
	}
	m := &Module{runtime: newRuntime(&ModuleConfig{BrokerURL: address}, sc, slogt.New(t)), consumerHealthChecks: counter}
	m.runtime.tenantExecutor = workflowexec.NewTenantExecutor(workflowexec.ModeSingle)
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
	awaitAdmission := func(done <-chan outcome, want string) {
		t.Helper()
		select {
		case got := <-admitted:
			if got != want {
				t.Fatalf("admitted payload = %q, want %q", got, want)
			}
		case result := <-done:
			t.Fatalf("collector ended before admission of %q: %v", want, result.err)
		case <-time.After(10 * time.Second):
			t.Fatalf("broker message %q was not admitted", want)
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
	awaitAdmission(first, "delivered")
	await(hook.acked, "broker PUBACK after admission")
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
	awaitAdmission(second, "second-session primer")
	await(hook.acked, "broker PUBACK after second-session admission")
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
	awaitAdmission(third, "retry")
	await(hook.acked, "broker PUBACK after redelivery admission")
	stopThird()
	_ = waitOutcome(third)

	drainSubscriptions()
	fourth, stopFourth := start(firstResult.state)
	defer stopFourth()
	awaitSubscription(fourth, "handoff subscription")
	publish("fourth-session primer")
	awaitAdmission(fourth, "fourth-session primer")
	await(hook.acked, "broker PUBACK after fourth-session admission")
	blockAdmission.Store(true)
	publish("interrupted")
	await(admissionPending, "pending forwarding admission")
	stopFourth()
	_ = waitOutcome(fourth)
	select {
	case <-hook.acked:
		t.Fatal("interrupted admission ACKed the delivery")
	default:
	}
	blockAdmission.Store(false)
	drainSubscriptions()
	fifth, stopFifth := start(firstResult.state)
	defer stopFifth()
	awaitSubscription(fifth, "fifth subscription")
	awaitAdmission(fifth, "interrupted")
	await(hook.acked, "broker PUBACK after interrupted admission redelivery")
	stopFifth()
	_ = waitOutcome(fifth)
}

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
	address := startCollectorBroker(t, new(missingGrantHook))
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

	run := func(store *mockSignalstoreClient, previous collectorState) collectorState {
		t.Helper()
		module := &Module{runtime: newRuntime(&ModuleConfig{BrokerURL: address}, store, slogt.New(t)), consumerHealthChecks: counter}
		attempt := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
		attempt.SetTestTimeout(15 * time.Second)
		attempt.SetWorkerOptions(sdkworker.Options{BackgroundActivityContext: temporalutil.WithClient(context.Background(), tc)})
		attempt.RegisterActivity(module.collectActivity)
		attempt.SetHeartbeatDetails(previous)
		var states []collectorState
		attempt.SetOnActivityHeartbeatListener(func(_ *activity.Info, details converter.EncodedValues) {
			var state collectorState
			if err := details.Get(&state); err != nil {
				t.Error(err)
			}
			states = append(states, state)
		})
		if _, err := attempt.ExecuteActivity(module.collectActivity, collectorState{}); err == nil || len(states) == 0 {
			t.Fatalf("failed reconciliation: error=%v checkpoints=%v", err, states)
		}
		return states[len(states)-1]
	}

	changedSession := run(sc, collectorState{BrokerURL: "tcp://old-broker:1883", ClientID: "old-client", Topics: []string{"old/only"}})
	if changedSession.BrokerURL != address || changedSession.ClientID != "maestro-mqtt" || !slices.Equal(changedSession.Topics, []string{"a/old", "b/healthy", "z/failing"}) {
		t.Fatalf("changed-session partial checkpoint = %+v", changedSession)
	}

	var reads atomic.Int32
	periodicStore := &mockSignalstoreClient{}
	first := signalstore.Signal{ID: uuid.New(), WorkflowID: "workflow", RunID: "run", Metadata: map[string]any{"topic": "a/old"}}
	newHealthy := signalstore.Signal{ID: uuid.New(), WorkflowID: "workflow", RunID: "run", Metadata: map[string]any{"topic": "b/healthy"}}
	newUncertain := signalstore.Signal{ID: uuid.New(), WorkflowID: "workflow", RunID: "run", Metadata: map[string]any{"topic": "z/failing"}}
	periodicStore.onGet = func(context.Context) {
		periodicStore.signals = []signalstore.Signal{first}
		if reads.Add(1) > 1 {
			periodicStore.signals = append(periodicStore.signals, newHealthy, newUncertain)
		}
	}
	periodic := run(periodicStore, collectorState{BrokerURL: address, ClientID: "maestro-mqtt", Topics: []string{"a/old"}})
	if reads.Load() < 2 || periodic.BrokerURL != address || periodic.ClientID != "maestro-mqtt" || !slices.Equal(periodic.Topics, []string{"a/old", "b/healthy", "z/failing"}) {
		t.Fatalf("periodic partial checkpoint = %+v after %d reads", periodic, reads.Load())
	}
}

func TestCollectorActivityPreservesCheckpointBeforeSessionReconcile(t *testing.T) {
	counter, err := otel.GetMeterProvider().Meter("mqtt-test").Int64Counter("mqtt-collector-health-checks")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		previous collectorState
	}{
		{name: "matching session", previous: collectorState{BrokerURL: "tcp://test:1883", ClientID: "maestro-mqtt", Topics: []string{"obsolete/filter"}}},
		{name: "different client", previous: collectorState{BrokerURL: "tcp://test:1883", ClientID: "another-client", Topics: []string{"obsolete/filter"}}},
		{name: "fresh activity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			heartbeat := make(chan struct{}, 1)
			sc := &mockSignalstoreClient{
				getErr: errors.New("store unavailable"),
				onGet: func(ctx context.Context) {
					select {
					case <-heartbeat:
					case <-ctx.Done():
					}
				},
			}
			m := &Module{runtime: newRuntime(&ModuleConfig{BrokerURL: "tcp://test:1883"}, sc, slogt.New(t)), consumerHealthChecks: counter}
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestActivityEnvironment()
			env.SetWorkerOptions(sdkworker.Options{BackgroundActivityContext: temporalutil.WithClient(context.Background(), &mockTemporalClient{})})
			env.RegisterActivity(m.collectActivity)
			env.SetHeartbeatDetails(tc.previous)
			var checkpoints []collectorState
			env.SetOnActivityHeartbeatListener(func(_ *activity.Info, details converter.EncodedValues) {
				var state collectorState
				if err := details.Get(&state); err != nil {
					t.Errorf("decode heartbeat: %v", err)
				}
				checkpoints = append(checkpoints, state)
				select {
				case heartbeat <- struct{}{}:
				default:
				}
			})
			if _, err := env.ExecuteActivity(m.collectActivity, collectorState{}); err == nil {
				t.Fatal("discovery failure should end the activity")
			}
			if len(checkpoints) == 0 {
				t.Fatal("no heartbeat before discovery failed")
			}
			if got := checkpoints[len(checkpoints)-1]; got.BrokerURL != tc.previous.BrokerURL || got.ClientID != tc.previous.ClientID || !slices.Equal(got.Topics, tc.previous.Topics) {
				t.Fatalf("pre-connect checkpoint = %+v, want restored %+v", got, tc.previous)
			}
		})
	}
}

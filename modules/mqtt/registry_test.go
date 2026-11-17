// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pahomqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/google/uuid"
	"github.com/neilotoole/slogt"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	enums "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	workflow "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"

	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/core"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/scriptrt"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/signalstore"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/tenantcontext"
)

func TestMQTTTopicMatch(t *testing.T) {
	tests := []struct {
		pattern string
		topic   string
		want    bool
	}{
		{"sensors/temp", "sensors/temp", true},
		{"sensors/+/temp", "sensors/room1/temp", true},
		{"sensors/+/temp", "sensors/room2/temp", true},
		{"sensors/+/temp", "sensors/temp", false},
		{"sensors/+/temp", "sensors/room1/humidity", false},
		{"sensors/#", "sensors/temp", true},
		{"sensors/#", "sensors/room1/temp", true},
		{"sensors/#", "sensors", true},
		{"sensors/#", "other/temp", false},
		{"#", "anything/at/all", true},
		{"#", "single", true},
		{"+/+/temp", "a/b/temp", true},
		{"+/+/temp", "a/b/c", false},
		{"exact", "exact", true},
		{"exact", "other", false},
		{"a/b/c", "a/b", false},
		{"a/b", "a/b/c", false},
		{"a/+/#", "a/b/c/d", true},
		{"a/+/#", "a/b", true},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s_%s", tt.pattern, tt.topic), func(t *testing.T) {
			got := mqttTopicMatch(tt.pattern, tt.topic)
			if got != tt.want {
				t.Errorf("mqttTopicMatch(%q, %q) = %v, want %v", tt.pattern, tt.topic, got, tt.want)
			}
		})
	}
}

func newTestRegistry(t *testing.T, mqttClient *mockMQTTClient, tc *mockTemporalClient, sc *mockSignalstoreClient) *topicRegistry {
	t.Helper()
	if sc == nil {
		sc = &mockSignalstoreClient{}
	}
	r, err := newTopicRegistry(mqttClient, tc, sc, slogt.New(t))
	if err != nil {
		t.Fatalf("newTopicRegistry() error = %v", err)
	}
	if mqttClient != nil {
		handler, _, drain := newCollectorCallbacks(t.Context(), r)
		mqttClient.defaultHandler = handler
		t.Cleanup(drain)
	}
	return r
}

func registerTestSubscription(t *testing.T, r *topicRegistry, topic, workflowID, runID, signalName string) string {
	t.Helper()
	if sc, ok := r.sc.(*mockSignalstoreClient); ok {
		id, err := uuid.Parse(signalName)
		if err != nil {
			id = uuid.New()
			signalName = id.String()
		}
		if !slices.ContainsFunc(sc.signals, func(sig signalstore.Signal) bool { return sig.ID == id }) {
			sc.signals = append(sc.signals, signalstore.Signal{
				ID: id, Kind: signalKind, WorkflowID: workflowID, RunID: runID,
				Metadata: map[string]any{"topic": topic},
			})
		}
	}
	r.register(topic, workflowID, runID, signalName)
	if err := r.reconcileBrokerSession(t.Context(), nil, true); err != nil {
		t.Fatal(err)
	}
	return signalName
}

func refreshTestMachineStateEntrypoints(t *testing.T, r *topicRegistry, entrypoints []*scriptrt.Entrypoint) error {
	t.Helper()
	if err := r.refreshMachineStateEntrypoints(entrypoints); err != nil {
		return err
	}
	return r.reconcileBrokerSession(t.Context(), nil, true)
}

func TestRegistryRegisterIdempotent(t *testing.T) {
	mqtt := newMockMQTTClient()
	tc := &mockTemporalClient{}
	r := newTestRegistry(t, mqtt, tc, nil)

	r.register("/test/topic", "wf-1", "run-1", "sig-1")
	r.register("/test/topic", "wf-1", "run-1", "sig-1")

	if got := r.subscriberCount("/test/topic"); got != 1 {
		t.Errorf("expected 1 subscriber, got %d", got)
	}
}

func TestRegistryRegisterNilClient(t *testing.T) {
	tc := &mockTemporalClient{}
	r, registryErr := newTopicRegistry(nil, tc, nil, slogt.New(t))
	if registryErr != nil {
		t.Fatalf("newTopicRegistry() error = %v", registryErr)
	}

	registerTestSubscription(t, r, "/test/topic", "wf-1", "run-1", "sig-1")

	if got := r.subscriberCount("/test/topic"); got != 1 {
		t.Errorf("expected 1 subscriber in subs map, got %d", got)
	}

	mqtt := newMockMQTTClient()
	r.setClient(mqtt)
	if err := r.reconcileBrokerSession(t.Context(), nil, false); err != nil {
		t.Fatal(err)
	}

	if !slices.Contains(mqtt.subscribedTopics(), "/test/topic") {
		t.Error("expected Paho Subscribe after connecting a fresh session")
	}
	if mqtt.subscriptions["/test/topic"] != nil {
		t.Fatal("expected /test/topic subscription to use default handler")
	}
}

func TestRegistryReconcileSubscribeFails(t *testing.T) {
	mqttClient := newMockMQTTClient()
	mqttClient.subscribeErr = fmt.Errorf("ACL denied")
	tc := &mockTemporalClient{}
	r := newTestRegistry(t, mqttClient, tc, nil)

	r.register("/test/topic", "wf-1", "run-1", "sig-1")
	if err := r.reconcileBrokerSession(t.Context(), nil, true); err == nil {
		t.Fatal("expected error from Subscribe during reconciliation")
	}
	if r.subscriberCount("/test/topic") != 1 {
		t.Error("failed broker subscription must retain the waiter for retry")
	}
}

func TestRegistryReconcileChecksSubscribeGrant(t *testing.T) {
	for _, grant := range []byte{0, 1, 2, 0x80, 0x81} {
		t.Run(fmt.Sprintf("grant_%02x", grant), func(t *testing.T) {
			mqtt := newMockMQTTClient()
			mqtt.subscribeGrant = &grant
			r := newTestRegistry(t, mqtt, &mockTemporalClient{}, nil)
			r.register("events", "workflow", "run", "signal")
			err := r.reconcileBrokerSession(t.Context(), nil, true)
			if expectedError := grant != 0x80 && grant > 2; (err != nil) != expectedError {
				t.Fatalf("SUBACK result 0x%02x: reconcile error = %v", grant, err)
			}
			if grant == 0x80 && r.subscriberCount("events") != 1 {
				t.Fatal("denied waiter must remain available for subscription retry")
			}
			if recorded := slices.Contains(r.brokerTopicsSnapshot(), "events"); !recorded {
				t.Fatalf("SUBACK result 0x%02x lost cleanup hint", grant)
			}
		})
	}
}

func TestDeniedResubscribeKeepsResumedFilterForCleanup(t *testing.T) {
	mqtt := newMockMQTTClient()
	denied := byte(0x80)
	mqtt.subscribeGrant = &denied
	r := newTestRegistry(t, mqtt, &mockTemporalClient{}, nil)
	r.register("events", "workflow", "run", "signal")
	if err := r.reconcileBrokerSession(t.Context(), []string{"events"}, true); err != nil {
		t.Fatal(err)
	}
	if got := r.brokerTopicsSnapshot(); !slices.Equal(got, []string{"events"}) {
		t.Fatalf("denied re-SUBSCRIBE lost resumed-session cleanup hint: %v", got)
	}
	if err := r.rebuildFromStore(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := r.reconcileBrokerSession(t.Context(), nil, true); err != nil {
		t.Fatal(err)
	}
	if got := mqtt.unsubscribedTopics(); !slices.Equal(got, []string{"events"}) {
		t.Fatalf("obsolete filter was not removed after broker denial: %v", got)
	}
}

func TestRegistryReconcileCancelledBrokerGrant(t *testing.T) {
	for _, tc := range []struct {
		name        string
		unsubscribe bool
		wantTopics  []string
	}{
		{name: "subscribe", wantTopics: []string{"events"}},
		{name: "unsubscribe", unsubscribe: true, wantTopics: []string{"events"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mqtt := newMockMQTTClient()
			r := newTestRegistry(t, mqtt, &mockTemporalClient{}, nil)
			started := make(chan struct{})
			pending := &mockToken{done: make(chan struct{})}
			if tc.unsubscribe {
				r.brokerTopics["events"] = true
				mqtt.unsubscribeToken = pending
				mqtt.unsubscribeStarted = started
			} else {
				r.register("events", "workflow", "run", "signal")
				mqtt.subscribeToken = pending
				mqtt.subscribeStarted = started
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- r.reconcileBrokerSession(ctx, nil, true) }()
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("broker operation did not start")
			}
			cancel()
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("reconcileBrokerSession() = %v, want cancellation", err)
				}
			case <-time.After(time.Second):
				t.Fatal("reconciliation waited for the pending broker grant after cancellation")
			}
			topics := r.brokerTopicsSnapshot()
			if !slices.Equal(topics, tc.wantTopics) {
				t.Fatalf("broker topics after cancellation = %v, want known %v", topics, tc.wantTopics)
			}
		})
	}
}

func TestRegistryInvalidFilterDoesNotBlockHealthySubscriptions(t *testing.T) {
	mqtt := newMockMQTTClient()
	mqtt.subscribeErrors = map[string]error{"a/#/b": fmt.Errorf("subscribe: %w", pahomqtt.ErrInvalidTopicMultilevel)}
	r := newTestRegistry(t, mqtt, &mockTemporalClient{}, nil)
	r.register("a/#/b", "invalid", "run", "invalid-signal")
	r.register("z/healthy", "healthy", "run", "healthy-signal")
	if err := r.reconcileBrokerSession(t.Context(), nil, true); err != nil {
		t.Fatal(err)
	}
	if got := r.brokerTopicsSnapshot(); !slices.Equal(got, []string{"z/healthy"}) {
		t.Fatalf("cleanup hints after local rejection = %v, want only healthy filter", got)
	}
	if r.subscriberCount("a/#/b") != 1 || !slices.Equal(mqtt.subscribedTopics(), []string{"z/healthy"}) {
		t.Fatal("rejected filter lost its waiter or prevented the healthy subscription")
	}
	mqtt.subscribeErrors["a/#/b"] = errors.New("broker transport failed")
	if err := r.reconcileBrokerSession(t.Context(), nil, true); err == nil {
		t.Fatal("non-topic broker failure must remain fatal")
	}
	if got := r.brokerTopicsSnapshot(); !slices.Equal(got, []string{"a/#/b", "z/healthy"}) {
		t.Fatalf("uncertain subscribe lost its cleanup hint: %v", got)
	}
}

func TestPartialInitialReconcileRetainsOldAndUncertainFilters(t *testing.T) {
	mqtt := newMockMQTTClient()
	mqtt.unsubscribeErr = errors.New("UNSUBACK lost")
	mqtt.subscribeErrors = map[string]error{"c/uncertain": errors.New("SUBACK lost")}
	r := newTestRegistry(t, mqtt, &mockTemporalClient{}, nil)
	r.register("b/healthy", "workflow", "run", "healthy")
	r.register("c/uncertain", "workflow", "run", "uncertain")
	if err := r.reconcileBrokerSession(t.Context(), []string{"a/old"}, true); err == nil {
		t.Fatal("partial broker failure must end reconciliation")
	}
	checkpoint := r.brokerTopicsSnapshot()
	if !slices.Equal(checkpoint, []string{"a/old", "b/healthy", "c/uncertain"}) {
		t.Fatalf("partial initial checkpoint = %v, want old, granted and uncertain filters", checkpoint)
	}
	mqtt.unsubscribeErr = nil
	mqtt.subscribeErrors = nil
	next := newTestRegistry(t, mqtt, &mockTemporalClient{}, nil)
	next.register("b/healthy", "workflow", "run", "healthy")
	if err := next.reconcileBrokerSession(t.Context(), checkpoint, true); err != nil {
		t.Fatal(err)
	}
	if got := mqtt.unsubscribedTopics(); !slices.Equal(got, []string{"a/old", "c/uncertain"}) {
		t.Fatalf("restart cleanup = %v, want obsolete old and uncertain filters", got)
	}
}

func TestRegistryMessageFanOut(t *testing.T) {
	mqtt := newMockMQTTClient()
	var signaled []string
	tc := &mockTemporalClient{
		SignalWorkflowFunc: func(_ context.Context, workflowID, _, signalName string, _ interface{}) error {
			signaled = append(signaled, workflowID+":"+signalName)
			return nil
		},
	}
	r := newTestRegistry(t, mqtt, tc, nil)

	registerTestSubscription(t, r, "/test/topic", "wf-1", "run-1", "sig-1")
	registerTestSubscription(t, r, "/test/topic", "wf-2", "run-2", "sig-2")
	if err := r.reconcileBrokerSession(t.Context(), nil, true); err != nil {
		t.Fatal(err)
	}
	if mqtt.subscriptions["/test/topic"] != nil {
		t.Fatal("expected /test/topic callback to use default handler")
	}

	mqtt.simulateMessage("/test/topic", "hello")

	if len(signaled) != 2 {
		t.Fatalf("expected 2 signals, got %d: %v", len(signaled), signaled)
	}
}

func TestRegistryMessageWildcardMatch(t *testing.T) {
	mqtt := newMockMQTTClient()
	var signaled []string
	tc := &mockTemporalClient{
		SignalWorkflowFunc: func(_ context.Context, workflowID, _, signalName string, _ interface{}) error {
			signaled = append(signaled, workflowID)
			return nil
		},
	}
	r := newTestRegistry(t, mqtt, tc, nil)

	registerTestSubscription(t, r, "sensors/+/temp", "wf-1", "run-1", "sig-1")

	mqtt.simulateMessage("sensors/room1/temp", "25.5")

	if len(signaled) != 1 || signaled[0] != "wf-1" {
		t.Fatalf("expected signal to wf-1, got %v", signaled)
	}
}

func TestRegistryOverlappingWildcardsDeliverOncePerSubscriber(t *testing.T) {
	mqtt := newMockMQTTClient()
	var signaled []string
	tc := &mockTemporalClient{
		SignalWorkflowFunc: func(_ context.Context, workflowID, _, signalName string, _ interface{}) error {
			signaled = append(signaled, workflowID+":"+signalName)
			return nil
		},
	}
	r := newTestRegistry(t, mqtt, tc, nil)

	first := registerTestSubscription(t, r, "sensors/#", "wf-1", "run-1", "sig-1")
	second := registerTestSubscription(t, r, "sensors/+/temp", "wf-2", "run-2", "sig-2")

	mqtt.simulateMessage("sensors/room1/temp", "25.5")

	if len(signaled) != 2 {
		t.Fatalf("expected 2 signals, got %d: %v", len(signaled), signaled)
	}
	if !slices.Contains(signaled, "wf-1:"+first) {
		t.Fatalf("expected sensors/# subscriber to be signaled, got %v", signaled)
	}
	if !slices.Contains(signaled, "wf-2:"+second) {
		t.Fatalf("expected sensors/+/temp subscriber to be signaled, got %v", signaled)
	}
}

func TestRegistryDeadSubscriberCleanup(t *testing.T) {
	mqtt := newMockMQTTClient()
	signalID := uuid.New()
	sc := &mockSignalstoreClient{signals: []signalstore.Signal{{ID: signalID, WorkflowID: "wf-1", RunID: "run-1", Metadata: map[string]any{"topic": "/test/topic"}}}}
	tc := &mockTemporalClient{
		SignalWorkflowFunc: func(context.Context, string, string, string, interface{}) error {
			return &serviceerror.NotFound{}
		},
	}
	r := newTestRegistry(t, mqtt, tc, sc)

	registerTestSubscription(t, r, "/test/topic", "wf-1", "run-1", signalID.String())
	mqtt.simulateMessage("/test/topic", "hello")

	if len(sc.removed) != 1 || sc.removed[0] != signalID.String() || len(sc.signals) != 0 {
		t.Fatalf("expected signalstore row removed for %s, attempts=%v rows=%v", signalID, sc.removed, sc.signals)
	}
	if r.subscriberCount("/test/topic") != 1 {
		t.Fatal("interest must remain until discovery sees the removed row")
	}
	if err := r.rebuildFromStore(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := r.reconcileBrokerSession(t.Context(), nil, true); err != nil {
		t.Fatal(err)
	}
	if r.subscriberCount("/test/topic") != 0 || !slices.Contains(mqtt.unsubscribedTopics(), "/test/topic") {
		t.Fatal("discovery did not prune the removed waiter and broker interest")
	}
}

func TestRegistryDeadSubscriberRemovalRetriesOnNextDelivery(t *testing.T) {
	mqtt := newMockMQTTClient()
	sc := &mockSignalstoreClient{removeErr: errors.New("store unavailable")}
	tc := &mockTemporalClient{SignalWorkflowFunc: func(context.Context, string, string, string, interface{}) error {
		return &serviceerror.NotFound{}
	}}
	r := newTestRegistry(t, mqtt, tc, sc)
	id := registerTestSubscription(t, r, "events", "workflow", "run", uuid.NewString())

	for range 2 {
		if msg := mqtt.simulateMessage("events", "payload"); !msg.isAcknowledged() {
			t.Fatal("completed handoff attempts must acknowledge")
		}
	}
	if !slices.Equal(sc.removed, []string{id, id}) || len(sc.signals) != 1 || r.subscriberCount("events") != 1 {
		t.Fatalf("failed removals changed waiter lifetime: attempts=%v rows=%v interest=%d", sc.removed, sc.signals, r.subscriberCount("events"))
	}

	sc.removeErr = nil
	if msg := mqtt.simulateMessage("events", "payload"); !msg.isAcknowledged() {
		t.Fatal("completed cleanup must acknowledge")
	}
	if len(sc.signals) != 0 {
		t.Fatal("successful removal did not delete the signalstore row")
	}
	if err := r.rebuildFromStore(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r.subscriberCount("events") != 0 {
		t.Fatal("discovery retained an absent waiter")
	}
}

func TestRegistryTransientErrorKeepsSubscriber(t *testing.T) {
	mqtt := newMockMQTTClient()
	signalID := uuid.New()
	sc := &mockSignalstoreClient{signals: []signalstore.Signal{{ID: signalID, WorkflowID: "wf-1", RunID: "run-1", Metadata: map[string]any{"topic": "/test/topic"}}}}
	tc := &mockTemporalClient{
		SignalWorkflowFunc: func(context.Context, string, string, string, interface{}) error {
			return fmt.Errorf("temporary network error")
		},
	}
	r := newTestRegistry(t, mqtt, tc, sc)

	registerTestSubscription(t, r, "/test/topic", "wf-1", "run-1", signalID.String())
	msg := mqtt.simulateMessage("/test/topic", "hello")
	if !msg.isAcknowledged() {
		t.Fatal("completed handoff attempts must acknowledge the MQTT message")
	}

	if r.subscriberCount("/test/topic") != 1 {
		t.Error("transient error should not deregister subscriber")
	}

	if len(sc.removed) != 0 {
		t.Error("transient error should not remove from signalstore")
	}
}

func TestRegistryDeliveryIncludesWaiterCommittedAfterSubscription(t *testing.T) {
	mqtt := newMockMQTTClient()
	first, second := uuid.New(), uuid.New()
	sc := &mockSignalstoreClient{signals: []signalstore.Signal{
		{ID: first, WorkflowID: "first", RunID: "run", Metadata: map[string]any{"topic": "events"}},
		{ID: second, WorkflowID: "second", RunID: "run", Metadata: map[string]any{"topic": "events"}},
	}}
	var delivered []string
	tc := &mockTemporalClient{
		SignalWorkflowFunc: func(_ context.Context, id, _, _ string, _ interface{}) error {
			delivered = append(delivered, id)
			return nil
		},
		DescribeWorkflowExecutionFunc: func(context.Context, string, string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			return &workflowservice.DescribeWorkflowExecutionResponse{WorkflowExecutionInfo: &workflow.WorkflowExecutionInfo{Status: enums.WORKFLOW_EXECUTION_STATUS_RUNNING}}, nil
		},
	}
	r := newTestRegistry(t, mqtt, tc, sc)
	registerTestSubscription(t, r, "events", "first", "run", first.String())
	if msg := mqtt.simulateMessage("events", "payload"); !msg.isAcknowledged() || !slices.Equal(delivered, []string{"first", "second"}) {
		t.Fatalf("received delivery did not reach both current waiters: ack=%t delivered=%v", msg.isAcknowledged(), delivered)
	}
}

func mqttLogRecord(t *testing.T, logs *bytes.Buffer, message string) map[string]any {
	t.Helper()
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		if record["msg"] == message {
			return record
		}
	}
	t.Fatalf("log %q not found in %s", message, logs.String())
	return nil
}

func TestCollectorCallbackDeliveryAndShutdown(t *testing.T) {
	t.Run("lookup failure", func(t *testing.T) {
		mqtt := newMockMQTTClient()
		var handoffs int
		tc := &mockTemporalClient{SignalWorkflowFunc: func(context.Context, string, string, string, interface{}) error {
			handoffs++
			return nil
		}}
		r := newTestRegistry(t, mqtt, tc, &mockSignalstoreClient{getErr: serviceerror.NewUnavailable("lookup failed")})
		var logs bytes.Buffer
		r.logger = slog.New(slog.NewJSONHandler(&logs, nil))
		registerTestSubscription(t, r, "events", "workflow", "run", "signal")
		handler, reconnect, drain := newCollectorCallbacks(t.Context(), r)
		defer drain()
		mqtt.defaultHandler = handler
		if msg := mqtt.simulateMessage("events", "café"); msg.isAcknowledged() || handoffs != 0 {
			t.Fatalf("failed lookup acknowledged or signaled a cached waiter: ack=%t handoffs=%d", msg.isAcknowledged(), handoffs)
		}
		record := mqttLogRecord(t, &logs, "cannot resolve MQTT recipients; leaving message unacknowledged")
		if record["topic"] != "events" || record["payload_bytes"] != float64(len("café")) || record["error"] == nil {
			t.Fatalf("lookup log missing message context: %v", record)
		}
		if _, present := record["payload"]; present {
			t.Fatalf("lookup log contains raw payload: %v", record)
		}
		select {
		case <-reconnect:
		default:
			t.Fatal("failed lookup did not request broker redelivery")
		}
	})

	t.Run("canceled activity", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		mqtt := newMockMQTTClient()
		r := newTestRegistry(t, mqtt, &mockTemporalClient{}, &mockSignalstoreClient{})
		registerTestSubscription(t, r, "events", "workflow", "run", "signal")
		handler, reconnect, drain := newCollectorCallbacks(ctx, r)
		defer drain()
		mqtt.defaultHandler = handler
		cancel()
		if msg := mqtt.simulateMessage("events", "payload"); msg.isAcknowledged() {
			t.Fatal("interrupted delivery acknowledged before fanout")
		}
		select {
		case <-reconnect:
			t.Fatal("canceled activity requested an extra reconnect")
		default:
		}
	})

	t.Run("rejected recipient and healthy sibling", func(t *testing.T) {
		mqtt := newMockMQTTClient()
		calls := map[string]int{}
		tc := &mockTemporalClient{SignalWorkflowFunc: func(_ context.Context, workflowID, _, _ string, value interface{}) error {
			if value != "café" {
				t.Errorf("delivered payload = %v, want café", value)
			}
			calls[workflowID]++
			if workflowID == "rejected" {
				return serviceerror.NewUnavailable("handoff failed")
			}
			return nil
		}}
		r := newTestRegistry(t, mqtt, tc, nil)
		var logs bytes.Buffer
		r.logger = slog.New(slog.NewJSONHandler(&logs, nil))
		signalNames := make(map[string]string)
		for _, name := range []string{"rejected", "healthy"} {
			signalNames[name] = registerTestSubscription(t, r, "events", name, "run", name)
		}
		handler, reconnect, drain := newCollectorCallbacks(t.Context(), r)
		defer drain()
		mqtt.defaultHandler = handler
		if msg := mqtt.simulateMessage("events", "café"); !msg.isAcknowledged() {
			t.Fatal("completed fanout did not acknowledge after a rejected recipient")
		}
		if calls["rejected"] != 1 || calls["healthy"] != 1 {
			t.Fatalf("handoff attempts = %v; healthy sibling must be attempted once", calls)
		}
		for _, want := range []struct{ message, recipient, level string }{
			{"failed to signal MQTT subscriber", "rejected", "WARN"},
			{"MQTT signal delivered", "healthy", "INFO"},
		} {
			record := mqttLogRecord(t, &logs, want.message)
			if record["level"] != want.level || record["topic"] != "events" || record["payload_bytes"] != float64(len("café")) || record["workflow_id"] != want.recipient || record["run_id"] != "run" || record["signal_name"] != signalNames[want.recipient] {
				t.Fatalf("%s log missing delivery context: %v", want.recipient, record)
			}
			if _, present := record["payload"]; present {
				t.Fatalf("%s log contains raw payload: %v", want.recipient, record)
			}
		}
		select {
		case <-reconnect:
			t.Fatal("rejected recipient requested broker replay")
		default:
		}
	})

	t.Run("interrupted handoff", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		mqtt := newMockMQTTClient()
		var calls []string
		tc := &mockTemporalClient{SignalWorkflowFunc: func(_ context.Context, workflowID, _, _ string, _ interface{}) error {
			calls = append(calls, workflowID)
			cancel()
			return ctx.Err()
		}}
		r := newTestRegistry(t, mqtt, tc, nil)
		for _, name := range []string{"first", "second"} {
			registerTestSubscription(t, r, "events", name, "run", name)
		}
		handler, reconnect, drain := newCollectorCallbacks(ctx, r)
		defer drain()
		mqtt.defaultHandler = handler
		if msg := mqtt.simulateMessage("events", "payload"); msg.isAcknowledged() || !slices.Equal(calls, []string{"first"}) {
			t.Fatalf("interrupted fanout: ack=%t calls=%v", msg.isAcknowledged(), calls)
		}
		select {
		case <-reconnect:
			t.Fatal("canceled activity requested an extra reconnect")
		default:
		}
	})

	t.Run("successful handoff as activity ends", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		mqtt := newMockMQTTClient()
		tc := &mockTemporalClient{SignalWorkflowFunc: func(context.Context, string, string, string, interface{}) error {
			cancel()
			return nil
		}}
		r := newTestRegistry(t, mqtt, tc, nil)
		registerTestSubscription(t, r, "events", "workflow", "run", "signal")
		handler, reconnect, drain := newCollectorCallbacks(ctx, r)
		defer drain()
		mqtt.defaultHandler = handler
		if msg := mqtt.simulateMessage("events", "payload"); !msg.isAcknowledged() {
			t.Fatal("successful handoff did not ACK when the activity ended")
		}
		select {
		case <-reconnect:
			t.Fatal("successful handoff requested a reconnect")
		default:
		}
	})
}

func TestRegistryRebuildFromStore(t *testing.T) {
	unavailableErr := serviceerror.NewUnavailable("temporal unavailable")
	removeErr := errors.New("signalstore unavailable")
	tests := []struct {
		name            string
		workflowStatus  enums.WorkflowExecutionStatus
		describeErr     error
		removeErr       error
		wantErr         error
		wantSubscribers int
		wantRemoved     bool
	}{
		{
			name:            "running workflow is restored",
			workflowStatus:  enums.WORKFLOW_EXECUTION_STATUS_RUNNING,
			wantSubscribers: 1,
			wantRemoved:     false,
		},
		{
			name:            "completed workflow is pruned",
			workflowStatus:  enums.WORKFLOW_EXECUTION_STATUS_COMPLETED,
			wantSubscribers: 0,
			wantRemoved:     true,
		},
		{
			name:        "missing workflow is pruned",
			describeErr: serviceerror.NewNotFound("workflow history expired"),
			wantRemoved: true,
		},
		{
			name:        "wrapped missing workflow is pruned",
			describeErr: fmt.Errorf("describe execution: %w", serviceerror.NewNotFound("workflow history expired")),
			wantRemoved: true,
		},
		{
			name:        "transient describe failure preserves signal",
			describeErr: unavailableErr,
			wantErr:     unavailableErr,
		},
		{
			name:        "missing workflow cleanup failure is returned",
			describeErr: serviceerror.NewNotFound("workflow history expired"),
			removeErr:   removeErr,
			wantErr:     removeErr,
			wantRemoved: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mqttClient := newMockMQTTClient()
			sigID := uuid.New()
			topic := "/test/" + tt.name
			sc := &mockSignalstoreClient{
				removeErr: tt.removeErr,
				signals: []signalstore.Signal{
					{
						ID:         sigID,
						Kind:       signalKind,
						WorkflowID: "wf-1",
						RunID:      "run-1",
						Metadata:   map[string]any{"topic": topic},
					},
				},
			}

			var describeCalls atomic.Int32
			tc := &mockTemporalClient{
				DescribeWorkflowExecutionFunc: func(_ context.Context, _, _ string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
					describeCalls.Add(1)
					if tt.describeErr != nil {
						return nil, tt.describeErr
					}
					return &workflowservice.DescribeWorkflowExecutionResponse{
						WorkflowExecutionInfo: &workflow.WorkflowExecutionInfo{
							Status: tt.workflowStatus,
						},
					}, nil
				},
			}
			r := newTestRegistry(t, mqttClient, tc, sc)

			if err := r.rebuildFromStore(context.Background()); !errors.Is(err, tt.wantErr) {
				t.Fatalf("rebuildFromStore error = %v, want %v", err, tt.wantErr)
			}

			if describeCalls.Load() != 1 {
				t.Errorf("expected 1 DescribeWorkflowExecution call, got %d", describeCalls.Load())
			}

			if got := r.subscriberCount(topic); got != tt.wantSubscribers {
				t.Errorf("expected %d subscribers, got %d", tt.wantSubscribers, got)
			}

			if tt.wantRemoved {
				if len(sc.removed) != 1 || sc.removed[0] != sigID.String() {
					t.Errorf("expected stale signal to be removed, got %v", sc.removed)
				}
			} else if len(sc.removed) != 0 {
				t.Errorf("expected no signals removed, got %v", sc.removed)
			}
		})
	}
}

func TestRegistryDiscoveryReusesKnownWaitersAndPrunesRemovedRows(t *testing.T) {
	first, second := uuid.New(), uuid.New()
	sc := &mockSignalstoreClient{signals: []signalstore.Signal{
		{ID: first, Kind: signalKind, WorkflowID: "workflow", RunID: "run", Metadata: map[string]any{"topic": "events"}},
		{ID: second, Kind: signalKind, WorkflowID: "other", RunID: "run", Metadata: map[string]any{"topic": "events"}},
	}}
	calls := 0
	tc := &mockTemporalClient{DescribeWorkflowExecutionFunc: func(_ context.Context, _, _ string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
		calls++
		return &workflowservice.DescribeWorkflowExecutionResponse{
			WorkflowExecutionInfo: &workflow.WorkflowExecutionInfo{Status: enums.WORKFLOW_EXECUTION_STATUS_RUNNING},
		}, nil
	}}
	mqtt := newMockMQTTClient()
	r := newTestRegistry(t, mqtt, tc, sc)
	for range 3 {
		if err := r.rebuildFromStore(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := r.reconcileBrokerSession(t.Context(), nil, true); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 || r.subscriberCount("events") != 2 || mqtt.subscribeCalls != 1 {
		t.Fatalf("describes=%d waiters=%d broker subscribes=%d; want two waiters and one broker subscription", calls, r.subscriberCount("events"), mqtt.subscribeCalls)
	}
	sc.signals = sc.signals[1:]
	if err := r.rebuildFromStore(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := r.reconcileBrokerSession(t.Context(), nil, true); err != nil {
		t.Fatal(err)
	}
	if r.subscriberCount("events") != 1 || len(mqtt.unsubscribedTopics()) != 0 {
		t.Fatal("removing one signalstore row unsubscribed the remaining waiter")
	}
	sc.signals = nil
	if err := r.rebuildFromStore(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := r.reconcileBrokerSession(t.Context(), nil, true); err != nil {
		t.Fatal(err)
	}
	if r.subscriberCount("events") != 0 || !slices.Equal(mqtt.unsubscribedTopics(), []string{"events"}) {
		t.Fatal("removing the last signalstore row did not unsubscribe the broker topic")
	}
}

func TestRegistryRebuildFromStoreNilSignalstore(t *testing.T) {
	r, registryErr := newTopicRegistry(nil, &mockTemporalClient{}, nil, slogt.New(t))
	if registryErr != nil {
		t.Fatal(registryErr)
	}

	err := r.rebuildFromStore(context.Background())
	if err == nil {
		t.Fatal("rebuildFromStore error = nil, want error")
	}
	if !strings.Contains(err.Error(), "mqtt signalstore client is nil") {
		t.Fatalf("rebuildFromStore error = %q, want nil signalstore error", err.Error())
	}
}

func TestRegistryReconcileSubscribeFailureAfterDiscovery(t *testing.T) {
	mqttClient := newMockMQTTClient()
	mqttClient.subscribeErr = fmt.Errorf("ACL denied")
	sigID := uuid.New()
	topic := "/test/register-error"
	sc := &mockSignalstoreClient{
		signals: []signalstore.Signal{
			{
				ID:         sigID,
				Kind:       signalKind,
				WorkflowID: "wf-1",
				RunID:      "run-1",
				Metadata:   map[string]any{"topic": topic},
			},
		},
	}
	tc := &mockTemporalClient{
		DescribeWorkflowExecutionFunc: func(_ context.Context, _, _ string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			return &workflowservice.DescribeWorkflowExecutionResponse{
				WorkflowExecutionInfo: &workflow.WorkflowExecutionInfo{
					Status: enums.WORKFLOW_EXECUTION_STATUS_RUNNING,
				},
			}, nil
		},
	}
	r := newTestRegistry(t, mqttClient, tc, sc)

	if err := r.rebuildFromStore(context.Background()); err != nil {
		t.Fatal(err)
	}
	err := r.reconcileBrokerSession(t.Context(), nil, true)
	if err == nil || !strings.Contains(err.Error(), "ACL denied") {
		t.Fatalf("reconcileBrokerSession error = %v, want subscribe failure", err)
	}
	if got := r.subscriberCount(topic); got != 1 {
		t.Errorf("failed broker subscribe lost stored waiter: got %d", got)
	}
}

func TestRegistryStableSignalNoChurn(t *testing.T) {
	mqtt := newMockMQTTClient()
	var signaled int
	tc := &mockTemporalClient{
		SignalWorkflowFunc: func(context.Context, string, string, string, interface{}) error {
			signaled++
			return nil
		},
	}
	r := newTestRegistry(t, mqtt, tc, nil)

	registerTestSubscription(t, r, "/burst/topic", "wf-1", "run-1", "sig-1")

	const n = 50
	for i := 0; i < n; i++ {
		mqtt.simulateMessage("/burst/topic", fmt.Sprintf("msg-%d", i))
	}

	if mqtt.subscribeCalls != 1 {
		t.Errorf("expected exactly 1 Subscribe call, got %d", mqtt.subscribeCalls)
	}
	if len(mqtt.unsubscribedTopics()) != 0 {
		t.Errorf("expected no unsubscribes during the burst, got %v", mqtt.unsubscribedTopics())
	}
	if signaled != n {
		t.Errorf("expected %d signals delivered, got %d", n, signaled)
	}
}

func TestRegistryFreshBrokerSessionSubscribesAll(t *testing.T) {
	mqttClient := newMockMQTTClient()
	tc := &mockTemporalClient{}
	r := newTestRegistry(t, mqttClient, tc, nil)

	registerTestSubscription(t, r, "/sensors/temp", "wf-1", "run-1", "sig-1")
	registerTestSubscription(t, r, "/devices/status", "wf-2", "run-2", "sig-2")

	mqttClient.subscriptions = make(map[string]pahomqtt.MessageHandler)

	if err := r.reconcileBrokerSession(t.Context(), []string{"/sensors/temp", "/devices/status"}, false); err != nil {
		t.Fatal(err)
	}

	topics := mqttClient.subscribedTopics()
	if len(topics) != 2 {
		t.Fatalf("expected 2 resubscriptions, got %d", len(topics))
	}
	if !slices.Contains(topics, "/sensors/temp") {
		t.Error("expected /sensors/temp to be resubscribed")
	}
	if !slices.Contains(topics, "/devices/status") {
		t.Error("expected /devices/status to be resubscribed")
	}
	if mqttClient.subscriptions["/sensors/temp"] != nil {
		t.Fatal("expected /sensors/temp resubscribe callback to use default handler")
	}
	if mqttClient.subscriptions["/devices/status"] != nil {
		t.Fatal("expected /devices/status resubscribe callback to use default handler")
	}
}

func TestRegistryResumedBrokerSessionOnlyChangesInterests(t *testing.T) {
	r, err := newTopicRegistry(nil, &mockTemporalClient{}, nil, slogt.New(t))
	if err != nil {
		t.Fatal(err)
	}
	registerTestSubscription(t, r, "/existing", "wf-1", "run", "sig-1")
	mqttClient := newMockMQTTClient()
	r.setClient(mqttClient)
	previous := []string{"/existing", "/stale"}
	if err := r.reconcileBrokerSession(t.Context(), previous, true); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(mqttClient.subscribedTopics(), []string{"/existing"}) || !slices.Equal(mqttClient.unsubscribedTopics(), []string{"/stale"}) {
		t.Fatalf("resumed session reconciliation: subscribes=%v unsubscribes=%v", mqttClient.subscribedTopics(), mqttClient.unsubscribedTopics())
	}
	registerTestSubscription(t, r, "/new", "wf-2", "run", "sig-2")
	if mqttClient.subscribeCalls != 2 || !slices.Contains(mqttClient.subscribedTopics(), "/new") {
		t.Fatalf("new interest was not subscribed: %v", mqttClient.subscribedTopics())
	}
	if err := r.reconcileBrokerSession(t.Context(), nil, true); err != nil || mqttClient.subscribeCalls != 2 {
		t.Fatalf("healthy filters replayed within one connection: calls=%d error=%v", mqttClient.subscribeCalls, err)
	}
}

func TestRegistryUncertainUnsubscribeResubscribesRenewedInterest(t *testing.T) {
	r, err := newTopicRegistry(nil, &mockTemporalClient{}, nil, slogt.New(t))
	if err != nil {
		t.Fatal(err)
	}
	mqttClient := newMockMQTTClient()
	mqttClient.unsubscribeErr = errors.New("UNSUBACK lost")
	r.setClient(mqttClient)
	if err := r.reconcileBrokerSession(t.Context(), []string{"events"}, true); err == nil {
		t.Fatal("unsubscribe failure returned nil")
	}
	r.register("events", "workflow", "run", "signal")
	mqttClient.unsubscribeErr = nil
	if err := r.reconcileBrokerSession(t.Context(), nil, true); err != nil {
		t.Fatal(err)
	}
	if mqttClient.subscribeCalls != 1 {
		t.Fatalf("renewed interest triggered %d SUBSCRIBE calls, want one after uncertain UNSUBSCRIBE", mqttClient.subscribeCalls)
	}
}

type deadlineEntrypoints struct {
	check func(context.Context)
}

func (d *deadlineEntrypoints) GetLatestEntrypoints(ctx context.Context, _ scriptrt.EntrypointType) ([]*scriptrt.Entrypoint, error) {
	d.check(ctx)
	return nil, nil
}

func TestCollectorDiscoveryCallsHaveIndividualDeadlines(t *testing.T) {
	checked := make(map[string]bool)
	check := func(name string) func(context.Context) {
		return func(ctx context.Context) {
			t.Helper()
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) < 8*time.Second || time.Until(deadline) > storeOperationTimeout {
				t.Errorf("%s deadline = %v, want a fresh %s budget", name, deadline, storeOperationTimeout)
			}
			checked[name] = true
		}
	}
	sc := &mockSignalstoreClient{
		signals: []signalstore.Signal{{ID: uuid.New(), Kind: signalKind, WorkflowID: "gone", RunID: "run", Metadata: map[string]any{"topic": "events"}}},
		onGet:   check("signalstore.Get"), onRemove: check("signalstore.Remove"),
	}
	r := newTestRegistry(t, nil, &mockTemporalClient{}, sc)
	if err := r.rebuildFromStore(t.Context()); err != nil {
		t.Fatal(err)
	}
	runtime := &Runtime{machineStateEntrypoints: &deadlineEntrypoints{check: check("GetLatestEntrypoints")}}
	if err := runtime.refreshMachineStateEntrypoints(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"signalstore.Get", "signalstore.Remove", "GetLatestEntrypoints"} {
		if !checked[name] {
			t.Errorf("%s was not called", name)
		}
	}
}

func TestRegistryTimedOutUnsubscribeSurvivesRestart(t *testing.T) {
	for _, renewed := range []bool{false, true} {
		t.Run(fmt.Sprintf("renewed_%t", renewed), func(t *testing.T) {
			mqttClient := newMockMQTTClient()
			mqttClient.unsubscribeToken = &mockToken{done: make(chan struct{})}
			first := newTestRegistry(t, mqttClient, &mockTemporalClient{}, nil)
			first.register("healthy", "wf", "run", "signal")
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
			defer cancel()
			if err := first.reconcileBrokerSession(ctx, []string{"healthy", "stale"}, true); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("timed-out UNSUBSCRIBE error = %v, want deadline exceeded", err)
			}
			checkpoint := first.brokerTopicsSnapshot()
			if !slices.Equal(checkpoint, []string{"healthy", "stale"}) {
				t.Fatalf("failed removal lost a known filter: %v", checkpoint)
			}

			mqttClient.unsubscribeToken = nil
			priorSubscribes := mqttClient.subscribeCalls
			second := newTestRegistry(t, mqttClient, &mockTemporalClient{}, nil)
			second.setClient(mqttClient)
			second.register("healthy", "wf", "run", "signal")
			if renewed {
				second.register("stale", "wf", "run", "signal")
			}
			if err := second.reconcileBrokerSession(t.Context(), checkpoint, true); err != nil {
				t.Fatal(err)
			}
			wantSubscribes := 1
			if renewed {
				wantSubscribes++
			}
			if got := mqttClient.subscribeCalls - priorSubscribes; got != wantSubscribes {
				t.Fatalf("successor made %d SUBSCRIBE calls, want %d", got, wantSubscribes)
			}
			if renewed && len(mqttClient.unsubscribedTopics()) != 0 {
				t.Fatal("renewed filter was unsubscribed")
			}
			if !renewed && !slices.Equal(mqttClient.unsubscribedTopics(), []string{"stale"}) {
				t.Fatalf("uncertain removal was not retried: %v", mqttClient.unsubscribedTopics())
			}
			if !renewed && !slices.Equal(second.brokerTopicsSnapshot(), []string{"healthy"}) {
				t.Fatal("acknowledged cleanup kept the obsolete filter")
			}
		})
	}
}

func TestMachineStateWorkflowIDDistinguishesScriptAndCallback(t *testing.T) {
	const incidentKey = "host-1:component-1:2026-09-18T09:59:00Z"
	first := machineStateWorkflowID("a_b.star", "c", incidentKey)
	second := machineStateWorkflowID("a.star", "b_c", incidentKey)
	if first == second {
		t.Fatalf("distinct script/callback pairs have the same workflow ID: %q", first)
	}
	if got := machineStateWorkflowID("a_b.star", "c", incidentKey); got != first {
		t.Errorf("first workflow ID changed between calls: %q != %q", got, first)
	}
	if got := machineStateWorkflowID("a.star", "b_c", incidentKey); got != second {
		t.Errorf("second workflow ID changed between calls: %q != %q", got, second)
	}
}

func TestRegistryMachineStateStartsOneWorkflowPerIncident(t *testing.T) {
	mqttClient := newMockMQTTClient()
	r := newTestRegistry(t, mqttClient, &mockTemporalClient{}, nil)
	var logs bytes.Buffer
	r.logger = slog.New(slog.NewJSONHandler(&logs, nil))

	var requests []core.WorkflowExecutionRequest
	r.taskQueue = "task-queue"
	r.executeWorkflow = func(_ context.Context, req core.WorkflowExecutionRequest) (client.WorkflowRun, error) {
		requests = append(requests, req)
		return nil, nil
	}
	entrypoint := scriptrt.NewTestEntrypoint("breakfix_machine_state", EntrypointTypeOnMachineState, uuid.New(), "repair.star")
	if err := refreshTestMachineStateEntrypoints(t, r, []*scriptrt.Entrypoint{entrypoint}); err != nil {
		t.Fatalf("refreshMachineStateEntrypoints() error = %v", err)
	}

	firstPayload := `{
		"machine_id":"host-1",
		"timestamp":"2026-09-18T10:00:00Z",
		"managed_host_state":{
			"state":"failed",
			"machine_id":"component-1",
			"details":{"failed_at":"2026-09-18T09:59:00Z","source":"state-machiné"},
			"retry_count":0
		}
	}`
	mqttClient.simulateMessage("NICO/v1/machine/host-1/state", firstPayload)
	mqttClient.simulateMessage("NICO/v1/machine/host-1/state", `{
		"machine_id":"host-1",
		"timestamp":"2026-09-18T10:01:00Z",
		"managed_host_state":{
			"state":"failed",
			"machine_id":"component-1",
			"details":{"failed_at":"2026-09-18T09:59:00Z","source":"state-machine"},
			"retry_count":1
		}
	}`)

	if len(requests) != 2 {
		t.Fatalf("executeWorkflow calls = %d, want 2", len(requests))
	}
	record := mqttLogRecord(t, &logs, "machine-state workflow dispatched")
	if record["level"] != "INFO" || record["topic"] != "NICO/v1/machine/host-1/state" || record["script"] != "repair.star" || record["entrypoint"] != entrypoint.Name() || record["payload_bytes"] != float64(len(firstPayload)) || record["workflow_id"] != requests[0].WorkflowID {
		t.Fatalf("machine-state success log missing message size or recipient: %v", record)
	}
	if _, present := record["payload"]; present {
		t.Fatalf("machine-state success log contains raw payload: %v", record)
	}
	if requests[0].WorkflowID != requests[1].WorkflowID {
		t.Fatalf("duplicate incident workflow IDs differ: %q != %q", requests[0].WorkflowID, requests[1].WorkflowID)
	}
	if !requests[0].BoundHistory || !requests[1].BoundHistory {
		t.Fatal("machine-state incidents must opt into history protection")
	}
	if requests[0].TaskQueue != "task-queue" {
		t.Fatalf("TaskQueue = %q, want task-queue", requests[0].TaskQueue)
	}
	if requests[0].ScriptName != "repair.star" {
		t.Fatalf("ScriptName = %q, want repair.star", requests[0].ScriptName)
	}
	var opts core.ExecuteWorkflowOptions
	for _, option := range requests[0].Options {
		option(&opts)
	}
	if !opts.GlobalDedupe {
		t.Error("GlobalDedupe = false, want true")
	}
	if opts.WorkflowIDReusePolicy != enums.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE {
		t.Errorf("WorkflowIDReusePolicy = %v, want REJECT_DUPLICATE", opts.WorkflowIDReusePolicy)
	}
	if opts.WorkflowIDConflictPolicy != enums.WORKFLOW_ID_CONFLICT_POLICY_FAIL {
		t.Errorf("WorkflowIDConflictPolicy = %v, want FAIL", opts.WorkflowIDConflictPolicy)
	}
}

func TestRegistryMachineStateRedeliveryAfterCompletedRunIsDeduplicated(t *testing.T) {
	mqttClient := newMockMQTTClient()
	r := newTestRegistry(t, mqttClient, &mockTemporalClient{}, nil)
	var logs bytes.Buffer
	r.logger = slog.New(slog.NewJSONHandler(&logs, nil))

	completed := make(map[string]struct{})
	var starts int
	r.taskQueue = "task-queue"
	r.executeWorkflow = func(_ context.Context, req core.WorkflowExecutionRequest) (client.WorkflowRun, error) {
		var opts core.ExecuteWorkflowOptions
		for _, option := range req.Options {
			option(&opts)
		}
		if opts.WorkflowIDReusePolicy != enums.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE {
			t.Fatalf("WorkflowIDReusePolicy = %v, want REJECT_DUPLICATE", opts.WorkflowIDReusePolicy)
		}
		if _, exists := completed[req.WorkflowID]; exists {
			return nil, fmt.Errorf("completed workflow: %w", core.ErrWorkflowAlreadyExists)
		}
		completed[req.WorkflowID] = struct{}{}
		starts++
		return nil, nil
	}
	entrypoint := scriptrt.NewTestEntrypoint("breakfix_machine_state", EntrypointTypeOnMachineState, uuid.New(), "repair.star")
	if err := refreshTestMachineStateEntrypoints(t, r, []*scriptrt.Entrypoint{entrypoint}); err != nil {
		t.Fatalf("refreshMachineStateEntrypoints() error = %v", err)
	}

	payload := `{
		"machine_id":"host-1",
		"timestamp":"2026-09-18T10:00:00Z",
		"managed_host_state":{
			"state":"failed",
			"machine_id":"component-1",
			"details":{"failed_at":"2026-09-18T09:59:00Z","source":"state-machine"}
		}
	}`
	first := mqttClient.simulateMessage("NICO/v1/machine/host-1/state", payload)
	redelivery := mqttClient.simulateMessage("NICO/v1/machine/host-1/state", payload)

	if starts != 1 {
		t.Fatalf("completed workflow starts = %d, want 1", starts)
	}
	if !first.isAcknowledged() || !redelivery.isAcknowledged() {
		t.Fatal("successful and duplicate deliveries must both be acknowledged")
	}
	record := mqttLogRecord(t, &logs, "duplicate machine-state incident ignored")
	if record["topic"] != "NICO/v1/machine/host-1/state" || record["payload_bytes"] != float64(len(payload)) || record["workflow_id"] == nil {
		t.Fatalf("duplicate incident log missing message size or workflow identity: %v", record)
	}
	if _, present := record["payload"]; present {
		t.Fatalf("duplicate incident log contains raw payload: %v", record)
	}
}

func TestRegistryMachineStateDispatchRetriesWithoutReconnect(t *testing.T) {
	mqttClient := newMockMQTTClient()
	r := newTestRegistry(t, mqttClient, &mockTemporalClient{}, nil)

	var calls int
	r.taskQueue = "task-queue"
	r.executeWorkflow = func(_ context.Context, _ core.WorkflowExecutionRequest) (client.WorkflowRun, error) {
		calls++
		if calls == 1 {
			return nil, fmt.Errorf("temporal unavailable")
		}
		return nil, nil
	}
	entrypoint := scriptrt.NewTestEntrypoint("breakfix_machine_state", EntrypointTypeOnMachineState, uuid.New(), "repair.star")
	if err := refreshTestMachineStateEntrypoints(t, r, []*scriptrt.Entrypoint{entrypoint}); err != nil {
		t.Fatalf("refreshMachineStateEntrypoints() error = %v", err)
	}

	payload := `{
		"machine_id":"host-1",
		"timestamp":"2026-09-18T10:00:00Z",
		"managed_host_state":{
			"state":"failed",
			"machine_id":"component-1",
			"details":{"failed_at":"2026-09-18T09:59:00Z","source":"state-machine"}
		}
	}`
	message := mqttClient.simulateMessage("NICO/v1/machine/host-1/state", payload)

	if !message.isAcknowledged() {
		t.Fatal("message was not acknowledged after successful in-connection retry")
	}
	if calls != 2 {
		t.Fatalf("executeWorkflow calls = %d, want 2", calls)
	}
}

func TestRegistryMachineStateDispatchAcknowledgesAfterFailedAttempts(t *testing.T) {
	mqttClient := newMockMQTTClient()
	r := newTestRegistry(t, mqttClient, &mockTemporalClient{}, nil)
	var logs bytes.Buffer
	r.logger = slog.New(slog.NewJSONHandler(&logs, nil))

	var calls int
	r.taskQueue = "task-queue"
	r.executeWorkflow = func(_ context.Context, _ core.WorkflowExecutionRequest) (client.WorkflowRun, error) {
		calls++
		return nil, fmt.Errorf("temporal unavailable")
	}
	entrypoint := scriptrt.NewTestEntrypoint("breakfix_machine_state", EntrypointTypeOnMachineState, uuid.New(), "repair.star")
	if err := refreshTestMachineStateEntrypoints(t, r, []*scriptrt.Entrypoint{entrypoint}); err != nil {
		t.Fatalf("refreshMachineStateEntrypoints() error = %v", err)
	}

	handler, reconnect, drain := newCollectorCallbacks(t.Context(), r)
	defer drain()
	mqttClient.defaultHandler = handler
	payload := `{
		"machine_id":"host-1",
		"timestamp":"2026-09-18T10:00:00Z",
		"managed_host_state":{
			"state":"failed",
			"machine_id":"component-1",
			"details":{"failed_at":"2026-09-18T09:59:00Z","source":"state-machine"}
		}
	}`
	message := mqttClient.simulateMessage("NICO/v1/machine/host-1/state", payload)
	if !message.isAcknowledged() {
		t.Fatal("completed machine-state dispatch attempts did not acknowledge")
	}
	record := mqttLogRecord(t, &logs, "failed to start machine-state workflow")
	if record["level"] != "WARN" || record["topic"] != "NICO/v1/machine/host-1/state" || record["payload_bytes"] != float64(len(payload)) || record["script"] != "repair.star" || record["entrypoint"] != entrypoint.Name() || record["error"] == nil {
		t.Fatalf("machine-state failure log missing message size, recipient, or error: %v", record)
	}
	if _, present := record["payload"]; present {
		t.Fatalf("machine-state failure log contains raw payload: %v", record)
	}
	select {
	case <-reconnect:
		t.Fatal("failed machine-state start requested broker replay")
	default:
	}
	if calls != 1+len(machineStateDispatchRetryDelays) {
		t.Fatalf("executeWorkflow calls = %d, want %d", calls, 1+len(machineStateDispatchRetryDelays))
	}
}

func TestRegistryMachineStateRetryTreatsAlreadyExistingWorkflowAsSuccess(t *testing.T) {
	mqttClient := newMockMQTTClient()
	r := newTestRegistry(t, mqttClient, &mockTemporalClient{}, nil)

	var calls int
	r.taskQueue = "task-queue"
	r.executeWorkflow = func(_ context.Context, _ core.WorkflowExecutionRequest) (client.WorkflowRun, error) {
		calls++
		if calls == 1 {
			return nil, fmt.Errorf("temporal response unavailable")
		}
		return nil, fmt.Errorf("workflow started on first attempt: %w", core.ErrWorkflowAlreadyExists)
	}
	entrypoint := scriptrt.NewTestEntrypoint("breakfix_machine_state", EntrypointTypeOnMachineState, uuid.New(), "repair.star")
	if err := refreshTestMachineStateEntrypoints(t, r, []*scriptrt.Entrypoint{entrypoint}); err != nil {
		t.Fatalf("refreshMachineStateEntrypoints() error = %v", err)
	}

	message := mqttClient.simulateMessage("NICO/v1/machine/host-1/state", `{
		"machine_id":"host-1",
		"timestamp":"2026-09-18T10:00:00Z",
		"managed_host_state":{
			"state":"failed",
			"machine_id":"component-1",
			"details":{"failed_at":"2026-09-18T09:59:00Z","source":"state-machine"}
		}
	}`)
	if !message.isAcknowledged() || calls != 2 {
		t.Fatalf("message acknowledged=%t, executeWorkflow calls=%d; want true and 2", message.isAcknowledged(), calls)
	}
}

func TestRegistryMachineStatePreservesSubscriptionTenantContext(t *testing.T) {
	mqttClient := newMockMQTTClient()
	r := newTestRegistry(t, mqttClient, &mockTemporalClient{}, nil)

	const tenantUUID = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	var gotTenantUUID string
	var gotContextErr error
	r.taskQueue = "task-queue"
	r.executeWorkflow = func(ctx context.Context, _ core.WorkflowExecutionRequest) (client.WorkflowRun, error) {
		gotTenantUUID = tenantcontext.ExecutionTenantIdentityFromContext(ctx).TenantUUID
		gotContextErr = ctx.Err()
		return nil, nil
	}
	entrypoint := scriptrt.NewTestEntrypoint("breakfix_machine_state", EntrypointTypeOnMachineState, uuid.New(), "repair.star")
	if err := refreshTestMachineStateEntrypoints(t, r, []*scriptrt.Entrypoint{entrypoint}); err != nil {
		t.Fatalf("refreshMachineStateEntrypoints() error = %v", err)
	}
	handler, _, drain := newCollectorCallbacks(tenantcontext.WithTenantUUIDInContext(t.Context(), tenantUUID), r)
	defer drain()
	mqttClient.defaultHandler = handler

	mqttClient.simulateMessage("NICO/v1/machine/host-1/state", `{
		"machine_id":"host-1",
		"timestamp":"2026-09-18T10:00:00Z",
		"managed_host_state":{
			"state":"failed",
			"machine_id":"component-1",
			"details":{"failed_at":"2026-09-18T09:59:00Z","source":"state-machine"}
		}
	}`)

	if gotTenantUUID != tenantUUID {
		t.Fatalf("dispatch tenant UUID = %q, want %q", gotTenantUUID, tenantUUID)
	}
	if gotContextErr != nil {
		t.Fatalf("dispatch used stale subscription context: %v", gotContextErr)
	}
}

func TestRegistryMachineStateIgnoresNonFailureState(t *testing.T) {
	mqttClient := newMockMQTTClient()
	r := newTestRegistry(t, mqttClient, &mockTemporalClient{}, nil)

	var calls int
	r.taskQueue = "task-queue"
	r.executeWorkflow = func(_ context.Context, _ core.WorkflowExecutionRequest) (client.WorkflowRun, error) {
		calls++
		return nil, nil
	}
	entrypoint := scriptrt.NewTestEntrypoint("breakfix_machine_state", EntrypointTypeOnMachineState, uuid.New(), "repair.star")
	if err := refreshTestMachineStateEntrypoints(t, r, []*scriptrt.Entrypoint{entrypoint}); err != nil {
		t.Fatalf("refreshMachineStateEntrypoints() error = %v", err)
	}

	mqttClient.simulateMessage("NICO/v1/machine/host-1/state", `{
		"machine_id":"host-1",
		"timestamp":"2026-09-18T10:00:00Z",
		"managed_host_state":{"state":"future-state","machine_id":"component-1"}
	}`)

	if calls != 0 {
		t.Fatalf("executeWorkflow calls = %d, want 0", calls)
	}
}

func TestRegistryMachineStateRejectsTopicPayloadMismatch(t *testing.T) {
	r := newTestRegistry(t, nil, &mockTemporalClient{}, nil)
	r.taskQueue = "task-queue"
	r.executeWorkflow = func(_ context.Context, _ core.WorkflowExecutionRequest) (client.WorkflowRun, error) {
		return nil, nil
	}
	entrypoint := scriptrt.NewTestEntrypoint("breakfix_machine_state", EntrypointTypeOnMachineState, uuid.New(), "repair.star")

	err := r.startMachineStateWorkflow(
		context.Background(),
		machineStateSubscription{entrypoint: entrypoint},
		"NICO/v1/machine/host-from-topic/state",
		[]byte(`{
			"machine_id":"host-from-payload",
			"timestamp":"2026-09-18T10:00:00Z",
			"managed_host_state":{
				"state":"failed",
				"machine_id":"component-1",
				"details":{"failed_at":"2026-09-18T09:59:00Z"}
			}
		}`),
	)
	if err == nil || !strings.Contains(err.Error(), "topic identifies") {
		t.Fatalf("startMachineStateWorkflow() error = %v, want topic mismatch", err)
	}
}

func TestRegistryMachineStateDuplicateIsIgnored(t *testing.T) {
	r := newTestRegistry(t, nil, &mockTemporalClient{}, nil)
	r.taskQueue = "task-queue"
	r.executeWorkflow = func(_ context.Context, _ core.WorkflowExecutionRequest) (client.WorkflowRun, error) {
		return nil, fmt.Errorf("duplicate: %w", core.ErrWorkflowAlreadyExists)
	}
	entrypoint := scriptrt.NewTestEntrypoint("breakfix_machine_state", EntrypointTypeOnMachineState, uuid.New(), "repair.star")

	err := r.startMachineStateWorkflow(
		context.Background(),
		machineStateSubscription{entrypoint: entrypoint},
		"NICO/v1/machine/host-1/state",
		[]byte(`{
			"machine_id":"host-1",
			"timestamp":"2026-09-18T10:00:00Z",
			"managed_host_state":{
				"state":"failed",
				"machine_id":"component-1",
				"details":{"failed_at":"2026-09-18T09:59:00Z"}
			}
		}`),
	)
	if err != nil {
		t.Fatalf("startMachineStateWorkflow() error = %v, want nil", err)
	}
}

func TestRegistryMachineStateDispatchAttemptMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	counter, err := provider.Meter("test-mqtt").Int64Counter("maestro_mqtt_machine_state_dispatch_attempts_total")
	if err != nil {
		t.Fatalf("define machine-state dispatch attempt counter: %v", err)
	}
	mqttClient := newMockMQTTClient()
	r := newTestRegistry(t, mqttClient, &mockTemporalClient{}, nil)
	r.machineStateDispatchAttempts = counter

	var dispatchErr error
	r.taskQueue = "task-queue"
	r.executeWorkflow = func(_ context.Context, _ core.WorkflowExecutionRequest) (client.WorkflowRun, error) {
		return nil, dispatchErr
	}
	sub := machineStateSubscription{entrypoint: scriptrt.NewTestEntrypoint("breakfix_machine_state", EntrypointTypeOnMachineState, uuid.New(), "repair.star")}
	const topic = "NICO/v1/machine/host-1/state"
	const failed = `{"machine_id":"host-1","timestamp":"2026-09-18T10:00:00Z","managed_host_state":{"state":"failed","machine_id":"dpu-1","details":{"failed_at":"2026-09-18T09:59:00Z"}}}`
	const nonFailure = `{"machine_id":"host-1","timestamp":"2026-09-18T10:00:00Z","managed_host_state":{"state":"ready","machine_id":"dpu-1"}}`
	const missingIncident = `{"machine_id":"host-1","timestamp":"2026-09-18T10:00:00Z","managed_host_state":{"state":"failed","machine_id":"dpu-1"}}`

	if err := r.startMachineStateWorkflow(t.Context(), sub, topic, []byte(failed)); err != nil {
		t.Fatalf("start valid incident: %v", err)
	}
	dispatchErr = fmt.Errorf("already exists: %w", core.ErrWorkflowAlreadyExists)
	if err := r.startMachineStateWorkflow(t.Context(), sub, topic, []byte(failed)); err != nil {
		t.Fatalf("deduplicate incident: %v", err)
	}
	dispatchErr = fmt.Errorf("temporal unavailable")
	if err := r.startMachineStateWorkflow(t.Context(), sub, topic, []byte(failed)); err == nil {
		t.Fatal("dispatch failure returned nil")
	}
	if err := r.startMachineStateWorkflow(t.Context(), sub, topic, []byte(nonFailure)); err != nil {
		t.Fatalf("ignore non-failure event: %v", err)
	}
	if err := r.startMachineStateWorkflow(t.Context(), sub, topic, []byte(missingIncident)); err != nil {
		t.Fatalf("ignore event without incident key: %v", err)
	}
	if err := r.startMachineStateWorkflow(t.Context(), sub, topic, []byte("{")); err == nil {
		t.Fatal("invalid payload returned nil")
	}
	if err := r.startMachineStateWorkflow(t.Context(), sub, "NICO/v1/machine/host-2/state", []byte(failed)); err == nil {
		t.Fatal("topic mismatch returned nil")
	}
	dispatchErr = nil
	secondEntrypoint := scriptrt.NewTestEntrypoint("another_machine_state", EntrypointTypeOnMachineState, uuid.New(), "repair.star")
	if err := refreshTestMachineStateEntrypoints(t, r, []*scriptrt.Entrypoint{sub.entrypoint, secondEntrypoint}); err != nil {
		t.Fatalf("refreshMachineStateEntrypoints() error = %v", err)
	}
	mqttClient.simulateMessage(topic, failed)

	var collected metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &collected); err != nil {
		t.Fatalf("collect machine-state metrics: %v", err)
	}
	got := make(map[string]int64)
	for _, scope := range collected.ScopeMetrics {
		for _, metric := range scope.Metrics {
			if metric.Name != "maestro_mqtt_machine_state_dispatch_attempts_total" {
				continue
			}
			sum, ok := metric.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("machine-state metric type = %T, want Sum[int64]", metric.Data)
			}
			for _, point := range sum.DataPoints {
				if len(point.Attributes.ToSlice()) != 1 {
					t.Fatalf("metric attributes = %v, want only outcome", point.Attributes)
				}
				outcome, ok := point.Attributes.Value("outcome")
				if !ok {
					t.Fatalf("missing outcome attribute: %v", point.Attributes)
				}
				got[outcome.AsString()] += point.Value
			}
		}
	}
	for outcome, want := range map[string]int64{
		"started":              3,
		"duplicate":            1,
		"dispatch_error":       1,
		"non_failure":          1,
		"missing_incident_key": 1,
		"invalid_payload":      1,
		"topic_mismatch":       1,
	} {
		if got[outcome] != want {
			t.Errorf("outcome %q count = %d, want %d", outcome, got[outcome], want)
		}
	}
}

func TestRegistryMachineStateRefreshSubscriptionLifecycle(t *testing.T) {
	mqttClient := newMockMQTTClient()
	r := newTestRegistry(t, mqttClient, &mockTemporalClient{}, nil)
	entrypoint := scriptrt.NewTestEntrypoint("breakfix_machine_state", EntrypointTypeOnMachineState, uuid.New(), "repair.star")

	if err := refreshTestMachineStateEntrypoints(t, r, []*scriptrt.Entrypoint{entrypoint}); err != nil {
		t.Fatalf("refreshMachineStateEntrypoints() error = %v", err)
	}
	if !slices.Contains(mqttClient.subscribedTopics(), NICOMachineStateTopic) {
		t.Fatalf("subscribed topics = %v, want %q", mqttClient.subscribedTopics(), NICOMachineStateTopic)
	}

	if err := refreshTestMachineStateEntrypoints(t, r, nil); err != nil {
		t.Fatalf("refreshMachineStateEntrypoints(nil) error = %v", err)
	}
	if !slices.Contains(mqttClient.unsubscribedTopics(), NICOMachineStateTopic) {
		t.Fatalf("unsubscribed topics = %v, want %q", mqttClient.unsubscribedTopics(), NICOMachineStateTopic)
	}
}

func TestMachineStateSustainedTrafficKeepsBoundedIncidentDispatch(t *testing.T) {
	mqttClient := newMockMQTTClient()
	registry := newTestRegistry(t, mqttClient, &mockTemporalClient{}, nil)
	started := make(map[string]bool)
	registry.taskQueue = "task-queue"
	registry.executeWorkflow = func(_ context.Context, req core.WorkflowExecutionRequest) (client.WorkflowRun, error) {
		if !req.BoundHistory {
			t.Fatal("incident missing its history guard")
		}
		if started[req.WorkflowID] {
			return nil, core.ErrWorkflowAlreadyExists
		}
		started[req.WorkflowID] = true
		return nil, nil
	}
	entrypoint := scriptrt.NewTestEntrypoint("repair", EntrypointTypeOnMachineState, uuid.New(), "repair.star")
	if err := refreshTestMachineStateEntrypoints(t, registry, []*scriptrt.Entrypoint{entrypoint}); err != nil {
		t.Fatal(err)
	}
	first := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for incident := 0; incident < 1000; incident++ {
		payload := fmt.Sprintf(`{"machine_id":"host-1","timestamp":%q,"managed_host_state":{"state":"failed","machine_id":"dpu-1","details":{"failed_at":%q,"source":"state-machine"}}}`, first.Add(time.Duration(incident)*time.Second).Format(time.RFC3339Nano), first.Add(time.Duration(incident)*time.Second).Format(time.RFC3339Nano))
		for delivery := 0; delivery < 2; delivery++ {
			if msg := mqttClient.simulateMessage("NICO/v1/machine/host-1/state", payload); !msg.isAcknowledged() {
				t.Fatal("incident delivery was not acknowledged")
			}
		}
	}
	if len(started) != 1000 {
		t.Fatalf("incident executions=%d; want 1000 deduplicated, individually guarded workflows", len(started))
	}
}

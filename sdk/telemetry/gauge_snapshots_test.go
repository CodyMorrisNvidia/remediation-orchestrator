// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestIntGaugeSnapshotsReplaceAndExpire(t *testing.T) {
	now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
	producer := NewIntGaugeSnapshotProducer(func() time.Time { return now })
	if err := producer.Define("test_failures", "Failures per host"); err != nil {
		t.Fatal(err)
	}
	reader := sdkmetric.NewManualReader(sdkmetric.WithProducer(producer))
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	scope := attribute.NewSet(attribute.String("tenant", "tenant-a"))
	put := func(at time.Time, observations []IntGaugeObservation) {
		t.Helper()
		if err := producer.Replace(t.Context(), IntGaugeSnapshot{
			GaugeName: "test_failures", Scope: scope, Observations: observations, EvaluatedAt: at, MaxAge: 15 * time.Minute,
		}); err != nil {
			t.Fatal(err)
		}
	}
	put(now, []IntGaugeObservation{{Value: 3, AttributeValues: map[string]string{"hostname": "node-a"}}})
	assertSnapshotPointCounts(t, reader, 1, 2)
	now = now.Add(time.Minute)
	put(now, nil)
	assertSnapshotPointCounts(t, reader, 0, 1)
	assertSnapshotPointCounts(t, reader, 0, 1)
	now = now.Add(15 * time.Minute)
	assertSnapshotPointCounts(t, reader, 0, 0)
}

func TestIntGaugeSnapshotsRejectInvalidReplacement(t *testing.T) {
	now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
	producer := NewIntGaugeSnapshotProducer(func() time.Time { return now })
	if err := producer.Define("test_failures", "Failures per host"); err != nil {
		t.Fatal(err)
	}
	snapshot := IntGaugeSnapshot{
		GaugeName: "test_failures", Scope: attribute.NewSet(attribute.String("tenant", "tenant-a")),
		Observations: []IntGaugeObservation{{Value: 3, AttributeValues: map[string]string{"hostname": "node-a"}}},
		EvaluatedAt:  now, MaxAge: time.Minute,
	}
	if err := producer.Replace(t.Context(), snapshot); err != nil {
		t.Fatal(err)
	}
	before, collectErr := producer.Produce(t.Context())
	if collectErr != nil {
		t.Fatal(collectErr)
	}
	for name, change := range map[string]func(*IntGaugeSnapshot){
		"undefined metric": func(s *IntGaugeSnapshot) { s.GaugeName = "undefined" },
		"zero time":        func(s *IntGaugeSnapshot) { s.EvaluatedAt = time.Time{} },
		"negative time":    func(s *IntGaugeSnapshot) { s.EvaluatedAt = time.Unix(-1, 0) },
		"zero age":         func(s *IntGaugeSnapshot) { s.MaxAge = 0 },
		"negative age":     func(s *IntGaugeSnapshot) { s.MaxAge = -time.Minute },
		"duplicate labels": func(s *IntGaugeSnapshot) { s.Observations = append(s.Observations, s.Observations[0]) },
		"scope override": func(s *IntGaugeSnapshot) {
			s.Observations = []IntGaugeObservation{{AttributeValues: map[string]string{"tenant": "tenant-b"}}}
		},
		"marker collision": func(s *IntGaugeSnapshot) { s.Observations = []IntGaugeObservation{{Value: 1}} },
	} {
		t.Run(name, func(t *testing.T) {
			candidate := snapshot
			candidate.EvaluatedAt = now.Add(time.Second)
			change(&candidate)
			if err := producer.Replace(t.Context(), candidate); err == nil {
				t.Fatal("expected validation error")
			}
			after, err := producer.Produce(t.Context())
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("invalid replacement changed snapshot: %v, %v", after, err)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := producer.Replace(ctx, snapshot); err == nil {
		t.Fatal("canceled replacement succeeded")
	}
	// Neither caller mutation nor a reader mutating its result owns stored state.
	snapshot.Observations[0].AttributeValues["hostname"] = "changed"
	snapshot.Observations[0].Value = 100
	before[0].Metrics[0].Data.(metricdata.Gauge[int64]).DataPoints[0].Value = 200
	after, err := producer.Produce(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	point := after[0].Metrics[0].Data.(metricdata.Gauge[int64]).DataPoints[0]
	hostname, _ := point.Attributes.Value("hostname")
	if point.Value != 3 || hostname.AsString() != "node-a" {
		t.Fatalf("mutable snapshot leaked: %+v", point)
	}
}

func TestIntGaugeSnapshotsKeepOrderingAfterExpiry(t *testing.T) {
	start := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
	now := start
	producer := NewIntGaugeSnapshotProducer(func() time.Time { return now })
	if err := producer.Define("test_failures", "Failures per host"); err != nil {
		t.Fatal(err)
	}
	snapshot := IntGaugeSnapshot{
		GaugeName: "test_failures", Scope: attribute.NewSet(attribute.String("tenant", "tenant-a")),
		Observations: []IntGaugeObservation{{Value: 3, AttributeValues: map[string]string{"hostname": "node-a"}}},
		EvaluatedAt:  start.Add(time.Minute), MaxAge: time.Minute,
	}
	if err := producer.Replace(t.Context(), snapshot); err != nil {
		t.Fatal(err)
	}
	now = start.Add(2*time.Minute - time.Nanosecond)
	before, _ := producer.Produce(t.Context())
	if len(before) != 1 {
		t.Fatal("snapshot expired before boundary")
	}
	now = start.Add(2 * time.Minute)
	for _, at := range []time.Time{snapshot.EvaluatedAt, start, start.Add(-time.Minute)} {
		data, err := producer.Produce(t.Context())
		if err != nil || len(data) != 0 {
			t.Fatalf("expired snapshot visible: %v, %v", data, err)
		}
		snapshot.EvaluatedAt, snapshot.MaxAge = at, time.Hour
		if err := producer.Replace(t.Context(), snapshot); err != nil {
			t.Fatal(err)
		}
	}
	// A newer, already-expired evaluation advances the watermark without exposure.
	snapshot.EvaluatedAt, snapshot.MaxAge = start.Add(90*time.Second), time.Second
	if err := producer.Replace(t.Context(), snapshot); err != nil {
		t.Fatal(err)
	}
	snapshot.EvaluatedAt, snapshot.MaxAge = start.Add(80*time.Second), time.Hour
	if err := producer.Replace(t.Context(), snapshot); err != nil {
		t.Fatal(err)
	}
	data, err := producer.Produce(t.Context())
	if err != nil || len(data) != 0 {
		t.Fatalf("late evaluation resurrected snapshot: %v, %v", data, err)
	}
}

func TestIntGaugeSnapshotsConcurrentReaders(t *testing.T) {
	now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
	producer := NewIntGaugeSnapshotProducer(func() time.Time { return now })
	if err := producer.Define("test_failures", "Failures per host"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for i := range 100 {
				if err := producer.Replace(t.Context(), IntGaugeSnapshot{
					GaugeName: "test_failures", Scope: attribute.NewSet(attribute.String("tenant", "tenant-a")),
					Observations: []IntGaugeObservation{{Value: int64(i), AttributeValues: map[string]string{"hostname": "node-a"}}},
					EvaluatedAt:  now.Add(time.Duration(i) * time.Second), MaxAge: time.Hour,
				}); err != nil {
					t.Error(err)
				}
				data, err := producer.Produce(t.Context())
				if err != nil || len(data) != 1 {
					t.Errorf("collect: %v, %v", data, err)
				}
			}
		})
	}
	wg.Wait()
}

func TestIntGaugeSnapshotsExpireIdleWorker(t *testing.T) {
	now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
	readers := make([]*sdkmetric.ManualReader, 2)
	for i := range readers {
		producer := NewIntGaugeSnapshotProducer(func() time.Time { return now })
		if err := producer.Define("test_failures", "Failures per host"); err != nil {
			t.Fatal(err)
		}
		readers[i] = sdkmetric.NewManualReader(sdkmetric.WithProducer(producer))
		provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(readers[i]))
		t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
		var observations []IntGaugeObservation
		if i == 0 {
			observations = []IntGaugeObservation{{Value: 3, AttributeValues: map[string]string{"hostname": "node-a"}}}
		}
		if err := producer.Replace(t.Context(), IntGaugeSnapshot{
			GaugeName: "test_failures", Scope: attribute.NewSet(attribute.String("tenant", "tenant-a")),
			EvaluatedAt: now, MaxAge: 15 * time.Minute, Observations: observations,
		}); err != nil {
			t.Fatal(err)
		}
		now = now.Add(5 * time.Minute)
	}
	assertSnapshotPointCounts(t, readers[0], 1, 2)
	assertSnapshotPointCounts(t, readers[1], 0, 1)
	now = now.Add(5 * time.Minute)
	assertSnapshotPointCounts(t, readers[0], 0, 0)
	assertSnapshotPointCounts(t, readers[1], 0, 1)
}

func assertSnapshotPointCounts(t *testing.T, reader *sdkmetric.ManualReader, hosts, timestamps int) {
	t.Helper()
	var data metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &data); err != nil {
		t.Fatal(err)
	}
	var gotHosts, gotTimestamps int
	for _, scope := range data.ScopeMetrics {
		for _, metric := range scope.Metrics {
			switch gauge := metric.Data.(type) {
			case metricdata.Gauge[int64]:
				gotHosts += len(gauge.DataPoints)
			case metricdata.Gauge[float64]:
				gotTimestamps += len(gauge.DataPoints)
			}
		}
	}
	if gotHosts != hosts || gotTimestamps != timestamps {
		t.Fatalf("host/timestamp points = %d/%d, want %d/%d", gotHosts, gotTimestamps, hosts, timestamps)
	}
}

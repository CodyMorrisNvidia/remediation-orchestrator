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
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestIntGaugeSnapshotsRejectInvalidReplacement(t *testing.T) {
	now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
	producer := NewIntGaugeSnapshotProducer(func() time.Time { return now })
	if err := producer.Define("test_failures", "Failures per host"); err != nil {
		t.Fatal(err)
	}
	snapshot := IntGaugeSnapshot{
		GaugeName: "test_failures", Scope: attribute.NewSet(attribute.String("tenant", "1")),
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
		"translated duplicate labels": func(s *IntGaugeSnapshot) {
			s.Observations = []IntGaugeObservation{
				{Value: 3, AttributeValues: map[string]string{"host.name": "node-a"}},
				{Value: 4, AttributeValues: map[string]string{"host_name": "node-a"}},
			}
		},
		"ambiguous label names": func(s *IntGaugeSnapshot) {
			s.Observations = []IntGaugeObservation{{Value: 3, AttributeValues: map[string]string{"host.name": "node-a", "host_name": "node-b"}}}
		},
		"overlapping scope schema": func(s *IntGaugeSnapshot) {
			s.Scope = attribute.NewSet(attribute.String("tenant", "1"), attribute.String("hostname", "node-a"))
			s.Observations = []IntGaugeObservation{{Value: 3, AttributeValues: map[string]string{"gpu": "0"}}}
		},
		"scope value type alias": func(s *IntGaugeSnapshot) { s.Scope = attribute.NewSet(attribute.Int("tenant", 1)) },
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
	for _, at := range []time.Time{snapshot.EvaluatedAt, start} {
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
					Observations: []IntGaugeObservation{
						{Value: int64(i), AttributeValues: map[string]string{"hostname": "node-a"}},
						{Value: int64(i), AttributeValues: map[string]string{"hostname": "node-b"}},
					},
					EvaluatedAt: now.Add(time.Duration(i) * time.Second), MaxAge: time.Hour,
				}); err != nil {
					t.Error(err)
				}
				data, err := producer.Produce(t.Context())
				if err != nil || len(data) != 1 {
					t.Errorf("collect: %v, %v", data, err)
					return
				}
				var hosts []metricdata.DataPoint[int64]
				var timestamps []metricdata.DataPoint[float64]
				for _, m := range data[0].Metrics {
					switch gauge := m.Data.(type) {
					case metricdata.Gauge[int64]:
						hosts = gauge.DataPoints
					case metricdata.Gauge[float64]:
						timestamps = gauge.DataPoints
					}
				}
				if len(hosts) != 2 || len(timestamps) != 3 {
					t.Errorf("partial snapshot: %d hosts, %d timestamps", len(hosts), len(timestamps))
					return
				}
				generation := hosts[0].Value
				seen := make(map[string]bool)
				for _, host := range hosts {
					hostname, _ := host.Attributes.Value("hostname")
					seen[hostname.AsString()] = true
					if host.Value != generation {
						t.Errorf("mixed host generations: %v", hosts)
					}
				}
				if !reflect.DeepEqual(seen, map[string]bool{"node-a": true, "node-b": true}) {
					t.Errorf("snapshot membership = %v", seen)
				}
				for _, stamp := range timestamps {
					if stamp.Value != float64(now.Unix()+generation) {
						t.Errorf("timestamp %v does not match generation %d", stamp.Value, generation)
					}
				}
			}
		})
	}
	wg.Wait()
}

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/attribute"
	otelprometheus "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestIntGaugeSnapshotsBothExportPaths(t *testing.T) {
	now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
	producer := NewIntGaugeSnapshotProducer(func() time.Time { return now })
	if err := producer.Define("test_failures", "Failures per host"); err != nil {
		t.Fatal(err)
	}
	registry := prometheus.NewRegistry()
	prom, err := otelprometheus.New(otelprometheus.WithRegisterer(registry), otelprometheus.WithProducer(producer))
	if err != nil {
		t.Fatal(err)
	}
	exporter := &snapshotCaptureExporter{}
	periodic := sdkmetric.NewPeriodicReader(exporter, sdkmetric.WithInterval(time.Hour), sdkmetric.WithProducer(producer))
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(periodic), sdkmetric.WithReader(prom), sdkmetric.WithCardinalityLimit(2))
	t.Cleanup(func() {
		if shutdownErr := provider.Shutdown(context.Background()); shutdownErr != nil {
			t.Error(shutdownErr)
		}
	})
	ordinary, err := provider.Meter("test").Int64Gauge("ordinary")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		ordinary.Record(t.Context(), int64(i), metric.WithAttributes(attribute.Int("host", i)))
	}
	observations := make([]IntGaugeObservation, 2100)
	for i := range observations {
		observations[i] = IntGaugeObservation{Value: 3, AttributeValues: map[string]string{"hostname": fmt.Sprintf("node-%d", i)}}
	}
	for _, count := range []int{len(observations), 0} {
		now = now.Add(time.Minute)
		if err := producer.Replace(t.Context(), IntGaugeSnapshot{
			GaugeName: "test_failures", Scope: attribute.NewSet(attribute.String("tenant", "tenant-a")),
			Observations: observations[:count], EvaluatedAt: now, MaxAge: time.Minute,
		}); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := periodic.ForceFlush(t.Context()); err != nil {
				t.Fatal(err)
			}
			exporter.mu.Lock()
			counts := make(map[string]int)
			for _, scope := range exporter.data.ScopeMetrics {
				for _, m := range scope.Metrics {
					switch gauge := m.Data.(type) {
					case metricdata.Gauge[int64]:
						counts[m.Name] += len(gauge.DataPoints)
					case metricdata.Gauge[float64]:
						counts[m.Name] += len(gauge.DataPoints)
					}
				}
			}
			exporter.mu.Unlock()
			if counts["test_failures"] != count || counts["test_failures_last_updated_timestamp"] != count+1 || counts["ordinary"] != 2 {
				t.Fatalf("periodic reader point counts = %v, want %d hosts, %d timestamps, 2 ordinary", counts, count, count+1)
			}
			families, err := registry.Gather()
			if err != nil {
				t.Fatal(err)
			}
			promCounts := make(map[string]int)
			for _, family := range families {
				promCounts[family.GetName()] = len(family.Metric)
			}
			if promCounts["test_failures"] != count || promCounts["test_failures_last_updated_timestamp_seconds"] != count+1 || promCounts["ordinary"] != 2 {
				t.Fatalf("Prometheus point counts = %v, want %d hosts, %d timestamps, 2 ordinary", promCounts, count, count+1)
			}
		}
	}
}

type snapshotCaptureExporter struct {
	mu   sync.Mutex
	data metricdata.ResourceMetrics
}

func (e *snapshotCaptureExporter) Export(_ context.Context, data *metricdata.ResourceMetrics) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.data = *data
	return nil
}

func (*snapshotCaptureExporter) Temporality(kind sdkmetric.InstrumentKind) metricdata.Temporality {
	return sdkmetric.DefaultTemporalitySelector(kind)
}

func (*snapshotCaptureExporter) Aggregation(kind sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.DefaultAggregationSelector(kind)
}

func (*snapshotCaptureExporter) ForceFlush(context.Context) error { return nil }
func (*snapshotCaptureExporter) Shutdown(context.Context) error   { return nil }

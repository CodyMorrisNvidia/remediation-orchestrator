// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/neilotoole/slogt"
	"github.com/prometheus/client_golang/prometheus"
	otelprometheus "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/telemetry"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/tenantcontext"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/worker"
)

func TestSnapshotMetricsSharedAcrossModules(t *testing.T) {
	now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
	producer := telemetry.NewIntGaugeSnapshotProducer(func() time.Time { return now })
	reader := sdkmetric.NewManualReader(sdkmetric.WithProducer(producer))
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	wrapped := telemetry.WithGaugeSnapshots(provider, producer)
	first := NewModule(worker.NewMockWorker(), wrapped, "datacenter-a", slogt.New(t))
	reloaded := NewModule(worker.NewMockWorker(), wrapped, "datacenter-a", slogt.New(t))
	for _, m := range []*Module{first, reloaded} {
		if err := m.DefineIntGaugeSnapshot("test_failures", "Failures per host"); err != nil {
			t.Fatal(err)
		}
	}
	ctxA := tenantcontext.WithTenantIDInContext(t.Context(), "tenant-a")
	ctxB := tenantcontext.WithTenantIDInContext(t.Context(), "tenant-b")
	args := ReplaceIntGaugeSnapshotArgs{
		GaugeName: "test_failures", EvaluatedAt: now, MaxAge: time.Minute,
		Observations: []telemetry.IntGaugeObservation{{Value: 3, AttributeValues: map[string]string{"hostname": "node-a"}}},
	}
	for _, ctx := range []context.Context{ctxA, ctxB} {
		if err := first.ReplaceIntGaugeSnapshot(ctx, args); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(time.Second)
	args.EvaluatedAt, args.Observations = now, nil
	if err := reloaded.ReplaceIntGaugeSnapshot(ctxA, args); err != nil {
		t.Fatal(err)
	}
	var data metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &data); err != nil {
		t.Fatal(err)
	}
	var hosts, markers int
	for _, scope := range data.ScopeMetrics {
		for _, metric := range scope.Metrics {
			switch gauge := metric.Data.(type) {
			case metricdata.Gauge[int64]:
				for _, point := range gauge.DataPoints {
					hosts++
					tenant, _ := point.Attributes.Value("tenant")
					dc, _ := point.Attributes.Value("datacenter_name")
					if tenant.AsString() != "tenant-b" || dc.AsString() != "datacenter-a" || point.Value != 3 {
						t.Errorf("wrong host point: %+v", point)
					}
				}
			case metricdata.Gauge[float64]:
				for _, point := range gauge.DataPoints {
					if point.Attributes.Len() == 2 {
						markers++
					}
				}
			}
		}
	}
	if hosts != 1 || markers != 2 {
		t.Fatalf("host/marker points = %d/%d, want 1/2", hosts, markers)
	}
}

func TestSnapshotMetricsReserveBothNames(t *testing.T) {
	producer := telemetry.NewIntGaugeSnapshotProducer(nil)
	provider := sdkmetric.NewMeterProvider()
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	wrapped := telemetry.WithGaugeSnapshots(provider, producer)
	first := NewModule(worker.NewMockWorker(), wrapped, "datacenter-a", slogt.New(t))
	other := NewModule(worker.NewMockWorker(), wrapped, "datacenter-a", slogt.New(t))
	// Failed definitions must leave the names available for the snapshot family.
	if _, err := other.SetIntGauge(t.Context(), SetIntGaugeArgs{GaugeName: "test_failures"}); err == nil {
		t.Error("undefined gauge accepted")
	}
	if _, err := other.IncrementIntCounter(t.Context(), IncrementIntCounterArgs{CounterName: "test_failures"}); err == nil {
		t.Error("undefined counter accepted")
	}
	if _, err := other.RecordFloatHistogram(t.Context(), RecordFloatHistogramArgs{HistogramName: "test_failures"}); err == nil {
		t.Error("undefined histogram accepted")
	}
	if _, err := other.RecordFloatHistogram(t.Context(), RecordFloatHistogramArgs{
		HistogramName: "test_failures", HistogramDescription: "Invalid histogram", HistogramBoundaries: []float64{2, 1},
	}); err == nil {
		t.Error("non-monotonic histogram accepted")
	}
	if err := first.DefineIntGaugeSnapshot("test_failures", "Failures per host"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"test_failures", "test_failures_last_updated_timestamp", "TEST_FAILURES"} {
		if _, err := other.SetIntGauge(t.Context(), SetIntGaugeArgs{GaugeName: name, GaugeDescription: "conflict"}); err == nil {
			t.Errorf("gauge %q accepted", name)
		}
		if _, err := other.IncrementIntCounter(t.Context(), IncrementIntCounterArgs{CounterName: name, CounterDescription: "conflict"}); err == nil {
			t.Errorf("counter %q accepted", name)
		}
		if _, err := other.RecordFloatHistogram(t.Context(), RecordFloatHistogramArgs{HistogramName: name, HistogramDescription: "conflict", HistogramBoundaries: []float64{1}}); err == nil {
			t.Errorf("histogram %q accepted", name)
		}
	}
	if _, err := other.SetIntGauge(t.Context(), SetIntGaugeArgs{GaugeName: "ordinary", GaugeDescription: "Ordinary gauge", GaugeValue: 7}); err != nil {
		t.Fatal(err)
	}
	if err := first.DefineIntGaugeSnapshot("ORDINARY", "conflict"); err == nil {
		t.Fatal("snapshot replaced synchronous family")
	}
	if err := first.DefineIntGaugeSnapshot("ordinary_last_updated_timestamp", "conflict"); err == nil {
		t.Fatal("snapshot replaced synchronous timestamp")
	}
}

func TestSnapshotMetricsReservePrometheusNames(t *testing.T) {
	for _, tc := range []struct {
		name, snapshot, synchronous, kind string
		conflict                          bool
	}{
		{"timestamp unit suffix", "test_failures", "test_failures_last_updated_timestamp_seconds", "gauge", true},
		{"escaped name", "test.failures", "test_failures", "gauge", true},
		{"counter suffix", "test_events_total", "test_events", "counter", true},
		{"histogram count", "test_failures_count", "test.failures", "histogram", true},
		{"histogram sum", "test_failures_sum", "test.failures", "histogram", true},
		{"histogram bucket", "test_failures_bucket", "test.failures", "histogram", true},
		{"disjoint names", "test_failures", "test_failures_seconds", "gauge", false},
	} {
		for _, order := range []string{"snapshot first", "synchronous first"} {
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
				producer := telemetry.NewIntGaugeSnapshotProducer(func() time.Time { return now })
				registry := prometheus.NewRegistry()
				reader, err := otelprometheus.New(otelprometheus.WithRegisterer(registry), otelprometheus.WithProducer(producer))
				if err != nil {
					t.Fatal(err)
				}
				provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
				t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
				m := NewModule(worker.NewMockWorker(), telemetry.WithGaugeSnapshots(provider, producer), "datacenter-a", slogt.New(t))
				ctx := tenantcontext.WithTenantIDInContext(t.Context(), "tenant-a")
				snapshot := func() error {
					if err := m.DefineIntGaugeSnapshot(tc.snapshot, "Test snapshot"); err != nil {
						return err
					}
					return m.ReplaceIntGaugeSnapshot(ctx, ReplaceIntGaugeSnapshotArgs{
						GaugeName: tc.snapshot, EvaluatedAt: now, MaxAge: time.Minute,
						Observations: []telemetry.IntGaugeObservation{{Value: 3, AttributeValues: map[string]string{"hostname": "node-a"}}},
					})
				}
				synchronous := func() error {
					if tc.kind == "counter" {
						_, err := m.IncrementIntCounter(ctx, IncrementIntCounterArgs{CounterName: tc.synchronous, CounterDescription: "Test counter", IncrementValue: 1})
						return err
					}
					if tc.kind == "histogram" {
						_, err := m.RecordFloatHistogram(ctx, RecordFloatHistogramArgs{HistogramName: tc.synchronous, HistogramDescription: "Test histogram", HistogramBoundaries: []float64{1, 2}, Value: 1})
						return err
					}
					_, err := m.SetIntGauge(ctx, SetIntGaugeArgs{GaugeName: tc.synchronous, GaugeDescription: "Test gauge", GaugeValue: 1})
					return err
				}
				first, second := snapshot, synchronous
				if order == "synchronous first" {
					first, second = second, first
				}
				if err := first(); err != nil {
					t.Fatal(err)
				}
				if err := second(); (err != nil) != tc.conflict {
					t.Errorf("second registration error = %v, want conflict %v", err, tc.conflict)
				}
				if _, err := registry.Gather(); err != nil {
					t.Fatalf("invalid exported metric families: %v", err)
				}
			})
		}
	}
}

func TestSnapshotMetricsRequireWiredProvider(t *testing.T) {
	provider := sdkmetric.NewMeterProvider()
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	m := NewModule(worker.NewMockWorker(), provider, "datacenter-a", slogt.New(t))
	if err := m.ReplaceIntGaugeSnapshot(t.Context(), ReplaceIntGaugeSnapshotArgs{}); err == nil || !strings.Contains(err.Error(), "metric snapshot producer is not configured") {
		t.Fatalf("unwired publication: %v", err)
	}
}

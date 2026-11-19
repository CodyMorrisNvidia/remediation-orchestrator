// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/neilotoole/slogt"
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

func TestSnapshotMetricsRequireWiredProvider(t *testing.T) {
	provider := sdkmetric.NewMeterProvider()
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	m := NewModule(worker.NewMockWorker(), provider, "datacenter-a", slogt.New(t))
	if err := m.ReplaceIntGaugeSnapshot(t.Context(), ReplaceIntGaugeSnapshotArgs{}); err == nil || !strings.Contains(err.Error(), "snapshot") {
		t.Fatalf("unwired publication: %v", err)
	}
	if _, err := m.SetIntGauge(t.Context(), SetIntGaugeArgs{GaugeName: "ordinary", GaugeDescription: "Ordinary gauge"}); err != nil {
		t.Fatal(err)
	}
}

func TestFailedSynchronousDefinitionDoesNotReserveSnapshotNames(t *testing.T) {
	for _, kind := range []string{"gauge", "counter", "histogram"} {
		for _, name := range []string{"test_failures", "test_failures_last_updated_timestamp"} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				producer := telemetry.NewIntGaugeSnapshotProducer(nil)
				provider := sdkmetric.NewMeterProvider()
				t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
				m := NewModule(worker.NewMockWorker(), telemetry.WithGaugeSnapshots(provider, producer), "datacenter-a", slogt.New(t))
				var err error
				switch kind {
				case "gauge":
					_, err = m.SetIntGauge(t.Context(), SetIntGaugeArgs{GaugeName: name})
				case "counter":
					_, err = m.IncrementIntCounter(t.Context(), IncrementIntCounterArgs{CounterName: name})
				case "histogram":
					_, err = m.RecordFloatHistogram(t.Context(), RecordFloatHistogramArgs{HistogramName: name})
				}
				if err == nil {
					t.Fatal("undefined metric accepted")
				}
				if err := m.DefineIntGaugeSnapshot("test_failures", "Failures per host"); err != nil {
					t.Fatalf("failed synchronous definition reserved snapshot names: %v", err)
				}
			})
		}
	}
}

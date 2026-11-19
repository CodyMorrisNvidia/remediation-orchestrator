// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/otlptranslator"
	"go.opentelemetry.io/otel/attribute"
	otelprometheus "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestIntGaugeSnapshotsRejectExporterIdentities(t *testing.T) {
	for _, name := range []string{"target_info", "target.info"} {
		t.Run(name, func(t *testing.T) {
			producer := NewIntGaugeSnapshotProducer(nil)
			if err := producer.Define(name, "Host state"); err == nil {
				t.Error("snapshot accepted exporter-owned metric name")
			}
			if err := producer.ReserveSynchronous(otlptranslator.Metric{Name: name, Type: otlptranslator.MetricTypeGauge}); err == nil {
				t.Error("synchronous gauge accepted exporter-owned metric name")
			}
			if err := producer.Define(name+"_custom", "Custom host state"); err != nil {
				t.Fatal(err)
			}
		})
	}
	invalidLabels := []attribute.KeyValue{
		attribute.String("__name__", "invalid"),
		attribute.String("__host.name__", "invalid"),
		attribute.String("invalid_value", "\xff"),
	}
	for _, label := range []string{"otel_scope_name", "otel_scope_version", "otel_scope_schema_url"} {
		invalidLabels = append(invalidLabels, attribute.String(label, "invalid"), attribute.String(strings.ReplaceAll(label, "_", "."), "invalid"))
	}
	const hostname = "noe\u0308ud-\u00e9"
	for _, label := range invalidLabels {
		for _, location := range []string{"scope", "observation"} {
			t.Run(string(label.Key)+"/"+location, func(t *testing.T) {
				now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
				producer := NewIntGaugeSnapshotProducer(func() time.Time { return now })
				if err := producer.Define("test_failures", "Failures per host"); err != nil {
					t.Fatal(err)
				}
				registry := prometheus.NewRegistry()
				reader, err := otelprometheus.New(otelprometheus.WithRegisterer(registry), otelprometheus.WithProducer(producer), otelprometheus.WithTranslationStrategy(prometheusTranslationStrategy))
				if err != nil {
					t.Fatal(err)
				}
				provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
				t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
				snapshot := IntGaugeSnapshot{
					GaugeName: "test_failures", Scope: attribute.NewSet(attribute.String("tenant", "tenant-a"), attribute.String("..name..", hostname)),
					Observations: []IntGaugeObservation{{Value: 3, AttributeValues: map[string]string{"hostname": hostname}}},
					EvaluatedAt:  now, MaxAge: time.Minute,
				}
				invalid := snapshot
				invalid.EvaluatedAt = now.Add(time.Second)
				if location == "scope" {
					invalid.Scope = attribute.NewSet(label)
				} else {
					if replaceErr := producer.Replace(t.Context(), snapshot); replaceErr != nil {
						t.Fatal(replaceErr)
					}
					invalid.Observations = []IntGaugeObservation{{Value: 9, AttributeValues: map[string]string{string(label.Key): label.Value.AsString()}}}
				}
				before, err := producer.Produce(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if replaceErr := producer.Replace(t.Context(), invalid); replaceErr == nil {
					t.Error("replacement accepted invalid export label")
				}
				after, err := producer.Produce(t.Context())
				if err != nil || !reflect.DeepEqual(before, after) {
					t.Fatalf("invalid replacement changed snapshot: %v, %v", after, err)
				}
				// A failed replacement must neither publish data nor advance its watermark.
				snapshot.EvaluatedAt = now.Add(500 * time.Millisecond)
				snapshot.Observations[0].Value = 4
				if replaceErr := producer.Replace(t.Context(), snapshot); replaceErr != nil {
					t.Fatal(replaceErr)
				}
				families, err := registry.Gather()
				if err != nil {
					t.Fatal(err)
				}
				var hosts int
				for _, family := range families {
					if family.GetName() == "test_failures" {
						for _, point := range family.Metric {
							hosts++
							if point.GetGauge().GetValue() != 4 {
								t.Errorf("rejected evaluation blocked a valid replacement: %v", point)
							}
							labels := make(map[string]string)
							for _, pair := range point.Label {
								labels[pair.GetName()] = pair.GetValue()
							}
							if labels["hostname"] != hostname || labels["_name_"] != hostname {
								t.Errorf("valid Unicode labels changed: %v", labels)
							}
						}
					}
				}
				if hosts != 1 {
					t.Fatalf("exported %d hosts, want 1", hosts)
				}
			})
		}
	}
}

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
	assertExports := func(count, timestamps int) {
		t.Helper()
		checkLabels := func(tenant, hostname string, timestamp bool) int {
			t.Helper()
			if tenant != "tenant-a" || (hostname == "" && !timestamp) {
				t.Errorf("invalid snapshot labels: tenant=%q hostname=%q timestamp=%v", tenant, hostname, timestamp)
			}
			if timestamp && hostname == "" {
				return 1
			}
			return 0
		}
		wantMarkers := 0
		if timestamps > 0 {
			wantMarkers = 1
		}
		for range 2 {
			if err := periodic.ForceFlush(t.Context()); err != nil {
				t.Fatal(err)
			}
			exporter.mu.Lock()
			counts := make(map[string]int)
			var markers int
			for _, scope := range exporter.data.ScopeMetrics {
				for _, m := range scope.Metrics {
					switch gauge := m.Data.(type) {
					case metricdata.Gauge[int64]:
						counts[m.Name] += len(gauge.DataPoints)
						if m.Name == "test_failures" {
							for _, point := range gauge.DataPoints {
								tenant, _ := point.Attributes.Value("tenant")
								hostname, _ := point.Attributes.Value("hostname")
								checkLabels(tenant.AsString(), hostname.AsString(), false)
							}
						}
					case metricdata.Gauge[float64]:
						counts[m.Name] += len(gauge.DataPoints)
						for _, point := range gauge.DataPoints {
							tenant, _ := point.Attributes.Value("tenant")
							hostname, _ := point.Attributes.Value("hostname")
							markers += checkLabels(tenant.AsString(), hostname.AsString(), true)
						}
					}
				}
			}
			exporter.mu.Unlock()
			if counts["test_failures"] != count || counts["test_failures_last_updated_timestamp"] != timestamps || counts["ordinary"] != 2 {
				t.Fatalf("periodic reader point counts = %v, want %d hosts, %d timestamps, 2 ordinary", counts, count, timestamps)
			}
			if markers != wantMarkers {
				t.Errorf("periodic reader scope markers = %d, want %d", markers, wantMarkers)
			}
			families, err := registry.Gather()
			if err != nil {
				t.Fatal(err)
			}
			promCounts := make(map[string]int)
			var promMarkers int
			for _, family := range families {
				promCounts[family.GetName()] = len(family.Metric)
				if family.GetName() != "test_failures" && family.GetName() != "test_failures_last_updated_timestamp_seconds" {
					continue
				}
				for _, point := range family.Metric {
					var tenant, hostname string
					for _, label := range point.Label {
						switch label.GetName() {
						case "tenant":
							tenant = label.GetValue()
						case "hostname":
							hostname = label.GetValue()
						}
					}
					promMarkers += checkLabels(tenant, hostname, family.GetName() != "test_failures")
				}
			}
			if promCounts["test_failures"] != count || promCounts["test_failures_last_updated_timestamp_seconds"] != timestamps || promCounts["ordinary"] != 2 {
				t.Fatalf("Prometheus point counts = %v, want %d hosts, %d timestamps, 2 ordinary", promCounts, count, timestamps)
			}
			if promMarkers != wantMarkers {
				t.Errorf("Prometheus scope markers = %d, want %d", promMarkers, wantMarkers)
			}
		}
	}
	for _, count := range []int{len(observations), 0} {
		now = now.Add(time.Minute)
		if err := producer.Replace(t.Context(), IntGaugeSnapshot{
			GaugeName: "test_failures", Scope: attribute.NewSet(attribute.String("tenant", "tenant-a")),
			Observations: observations[:count], EvaluatedAt: now, MaxAge: 15 * time.Minute,
		}); err != nil {
			t.Fatal(err)
		}
		assertExports(count, count+1)
	}
	now = now.Add(15 * time.Minute)
	assertExports(0, 0)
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

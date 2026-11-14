// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"testing"

	"github.com/neilotoole/slogt"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestConsumerHealthReportsFailedCollection(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() {
		if err := provider.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	counter, err := provider.Meter("test-mqtt").Int64Counter("maestro_mqtt_consumer_health_checks_total")
	if err != nil {
		t.Fatal(err)
	}
	m := &Module{runtime: newRuntime(&ModuleConfig{BrokerURL: "tcp://test:1883"}, nil, slogt.New(t)), consumerHealthChecks: counter}
	if _, err := m.collectActivity(t.Context(), collectorState{}); err == nil {
		t.Fatal("collector should fail without a Temporal client")
	}

	var metrics metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &metrics); err != nil {
		t.Fatal(err)
	}
	for _, scope := range metrics.ScopeMetrics {
		for _, sample := range scope.Metrics {
			if sample.Name != "maestro_mqtt_consumer_health_checks_total" {
				continue
			}
			sum, ok := sample.Data.(metricdata.Sum[int64])
			if !ok || len(sum.DataPoints) != 1 {
				t.Fatalf("health metric=%#v", sample.Data)
			}
			point := sum.DataPoints[0]
			label, found := point.Attributes.Value(attribute.Key("outcome"))
			if !found || label.AsString() != "error" || point.Attributes.Len() != 1 || point.Value != 1 {
				t.Fatalf("health sample=%#v, want one error", point)
			}
			return
		}
	}
	t.Fatal("missing MQTT consumer health metric")
}

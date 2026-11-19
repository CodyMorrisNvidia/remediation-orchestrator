// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// Workflow metrics use the same scope through SDK instruments and snapshot exports.
const (
	MetricsScopeName    = "maestro-metrics"
	MetricsScopeVersion = "1.0.0"
)

var snapshotMetricName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_./-]{0,254}$`)

// IntGaugeObservation preserves a gauge's value and dimensions within a snapshot.
type IntGaugeObservation struct {
	Value           int64
	AttributeValues map[string]string
}

// IntGaugeSnapshot replaces all observations in Scope after a successful evaluation.
// An empty Observations slice still confirms success through a scope-only timestamp.
type IntGaugeSnapshot struct {
	GaugeName    string
	Scope        attribute.Set
	Observations []IntGaugeObservation
	EvaluatedAt  time.Time
	MaxAge       time.Duration
}

type snapshotObservation struct {
	value      int64
	attributes attribute.Set
}

type gaugeSnapshot struct {
	scope        attribute.Set
	evaluatedAt  time.Time
	expiresAt    time.Time
	observations []snapshotObservation
	active       bool
}

type snapshotFamily struct {
	name        string
	description string
	snapshots   map[attribute.Distinct]*gaugeSnapshot
}

// IntGaugeSnapshotProducer owns complete, expiring gauge sets for one provider.
// Both readers consume the same immutable observations without clearing them.
// As an external SDK producer it bypasses instrument aggregation and cardinality
// limits; it owns attribute uniqueness and does not apply SDK views or exemplars.
type IntGaugeSnapshotProducer struct {
	mu       sync.Mutex
	now      func() time.Time
	families map[string]*snapshotFamily
	// An empty owner reserves a synchronous instrument; otherwise it names the snapshot family.
	owners map[string]string
}

// NewIntGaugeSnapshotProducer accepts a clock so expiry can be tested without sleeps.
// A nil clock uses the process clock.
func NewIntGaugeSnapshotProducer(now func() time.Time) *IntGaugeSnapshotProducer {
	if now == nil {
		now = time.Now
	}
	return &IntGaugeSnapshotProducer{now: now, families: make(map[string]*snapshotFamily), owners: make(map[string]string)}
}

// Define reserves a family and its timestamp, shared by all tenant module instances.
func (p *IntGaugeSnapshotProducer) Define(name, description string) error {
	if !snapshotMetricName.MatchString(name) || !snapshotMetricName.MatchString(TimestampMetricName(name)) {
		return fmt.Errorf("invalid snapshot metric name %q", name)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	key := strings.ToLower(name)
	if family, ok := p.families[key]; ok {
		if family.name != name || family.description != description {
			return fmt.Errorf("conflicting definition for snapshot metric %q", name)
		}
		return nil
	}
	names := []string{key, strings.ToLower(TimestampMetricName(name))}
	for _, n := range names {
		if _, exists := p.owners[n]; exists {
			return fmt.Errorf("metric %q is already reserved", n)
		}
	}
	for _, n := range names {
		p.owners[n] = key
	}
	p.families[key] = &snapshotFamily{name: name, description: description, snapshots: make(map[attribute.Distinct]*gaugeSnapshot)}
	return nil
}

// ReserveSynchronous prevents SDK instruments and snapshot data from emitting
// conflicting families, including a synchronous gauge's companion timestamp.
func (p *IntGaugeSnapshotProducer) ReserveSynchronous(names ...string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, name := range names {
		if owner := p.owners[strings.ToLower(name)]; owner != "" {
			return fmt.Errorf("metric %q belongs to snapshot %q", name, owner)
		}
	}
	for _, name := range names {
		p.owners[strings.ToLower(name)] = ""
	}
	return nil
}

// Replace validates the entire result before publishing. Older and equal
// evaluations are idempotent, including after the previous payload expires.
func (p *IntGaugeSnapshotProducer) Replace(ctx context.Context, args IntGaugeSnapshot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if args.EvaluatedAt.IsZero() || args.EvaluatedAt.Unix() <= 0 {
		return fmt.Errorf("invalid snapshot evaluation time")
	}
	if args.MaxAge <= 0 {
		return fmt.Errorf("snapshot maximum age must be positive")
	}
	observations := make([]snapshotObservation, 0, len(args.Observations))
	seen := make(map[attribute.Distinct]bool, len(args.Observations))
	for _, observation := range args.Observations {
		attrs := args.Scope.ToSlice()
		for key, value := range observation.AttributeValues {
			if key == "" {
				return fmt.Errorf("snapshot attribute name must not be empty")
			}
			if args.Scope.HasValue(attribute.Key(key)) {
				return fmt.Errorf("snapshot observation overrides scope attribute %q", key)
			}
			attrs = append(attrs, attribute.String(key, value))
		}
		attributes := attribute.NewSet(attrs...)
		if attributes.Equals(&args.Scope) {
			return fmt.Errorf("snapshot observation collides with scope timestamp")
		}
		if seen[attributes.Equivalent()] {
			return fmt.Errorf("duplicate snapshot observation attributes")
		}
		seen[attributes.Equivalent()] = true
		observations = append(observations, snapshotObservation{value: observation.Value, attributes: attributes})
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	family, ok := p.families[strings.ToLower(args.GaugeName)]
	if !ok {
		return fmt.Errorf("snapshot metric %q not defined", args.GaugeName)
	}
	key := args.Scope.Equivalent()
	if previous := family.snapshots[key]; previous != nil && !args.EvaluatedAt.After(previous.evaluatedAt) {
		return nil
	}
	snapshot := &gaugeSnapshot{scope: args.Scope, evaluatedAt: args.EvaluatedAt, expiresAt: args.EvaluatedAt.Add(args.MaxAge)}
	if p.now().Before(snapshot.expiresAt) {
		snapshot.observations = observations
		snapshot.active = true
	}
	family.snapshots[key] = snapshot
	return nil
}

// Produce emits collection-local datapoints. Timestamp values identify the
// evaluation, while datapoint times identify this collection for the exporters.
func (p *IntGaugeSnapshotProducer) Produce(ctx context.Context) ([]metricdata.ScopeMetrics, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	var metrics []metricdata.Metrics
	for _, family := range p.families {
		var values []metricdata.DataPoint[int64]
		var timestamps []metricdata.DataPoint[float64]
		for _, snapshot := range family.snapshots {
			if !now.Before(snapshot.expiresAt) {
				// Keep the ordering watermark after reclaiming the payload. A delayed
				// activity from an older configuration may have a longer lease.
				snapshot.observations = nil
				snapshot.active = false
			}
			if !snapshot.active {
				continue
			}
			updated := float64(snapshot.evaluatedAt.Unix()) + float64(snapshot.evaluatedAt.Nanosecond())/1e9
			timestamps = append(timestamps, metricdata.DataPoint[float64]{Attributes: snapshot.scope, Time: now, Value: updated})
			for _, observation := range snapshot.observations {
				values = append(values, metricdata.DataPoint[int64]{Attributes: observation.attributes, Time: now, Value: observation.value})
				timestamps = append(timestamps, metricdata.DataPoint[float64]{Attributes: observation.attributes, Time: now, Value: updated})
			}
		}
		if len(values) > 0 {
			metrics = append(metrics, metricdata.Metrics{Name: family.name, Description: family.description, Data: metricdata.Gauge[int64]{DataPoints: values}})
		}
		if len(timestamps) > 0 {
			metrics = append(metrics, metricdata.Metrics{Name: TimestampMetricName(family.name), Description: fmt.Sprintf("Unix timestamp in seconds for the last update of %s", family.name), Unit: "s", Data: metricdata.Gauge[float64]{DataPoints: timestamps}})
		}
	}
	if len(metrics) == 0 {
		return nil, nil
	}
	return []metricdata.ScopeMetrics{{Scope: instrumentation.Scope{Name: MetricsScopeName, Version: MetricsScopeVersion}, Metrics: metrics}}, nil
}

type snapshotMeterProvider struct {
	metric.MeterProvider
	producer *IntGaugeSnapshotProducer
}

// WithGaugeSnapshots attaches the same producer that was installed on the
// provider's readers. Wrap after context attributes so the owner remains visible.
func WithGaugeSnapshots(provider metric.MeterProvider, producer *IntGaugeSnapshotProducer) metric.MeterProvider {
	return &snapshotMeterProvider{MeterProvider: provider, producer: producer}
}

// GaugeSnapshots returns the provider-owned publisher, or nil when not wired.
func GaugeSnapshots(provider metric.MeterProvider) *IntGaugeSnapshotProducer {
	if wrapped, ok := provider.(*snapshotMeterProvider); ok {
		return wrapped.producer
	}
	return nil
}

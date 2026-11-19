// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/prometheus/otlptranslator"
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

var (
	snapshotMetricName            = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_./-]{0,254}$`)
	prometheusTranslationStrategy = otlptranslator.UnderscoreEscapingWithSuffixes
)

// IntGaugeObservation preserves a gauge's value and dimensions within a snapshot.
type IntGaugeObservation struct {
	Value           int64
	AttributeValues map[string]string
}

// IntGaugeSnapshot replaces all observations in Scope after a successful evaluation.
// An empty Observations slice still confirms success through a scope-only timestamp.
// Each family keeps the scope attribute keys established by its first replacement.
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
	scopeKeys   []attribute.Key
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
	if err := p.reserveNames(key,
		otlptranslator.Metric{Name: name, Type: otlptranslator.MetricTypeGauge},
		otlptranslator.Metric{Name: TimestampMetricName(name), Unit: "s", Type: otlptranslator.MetricTypeGauge},
	); err != nil {
		return err
	}
	p.families[key] = &snapshotFamily{name: name, description: description, snapshots: make(map[attribute.Distinct]*gaugeSnapshot)}
	return nil
}

// ReserveSynchronous reserves OTel and exported Prometheus names. Units and types
// must match the SDK instruments, including a gauge's companion timestamp.
func (p *IntGaugeSnapshotProducer) ReserveSynchronous(metrics ...otlptranslator.Metric) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reserveNames("", metrics...)
}

// The caller holds mu so neither name namespace can be reserved partially.
func (p *IntGaugeSnapshotProducer) reserveNames(owner string, metrics ...otlptranslator.Metric) error {
	namer := otlptranslator.NewMetricNamer("", prometheusTranslationStrategy)
	keys := make([]string, 0, 2*len(metrics))
	for _, m := range metrics {
		if !snapshotMetricName.MatchString(m.Name) {
			return fmt.Errorf("invalid metric name %q", m.Name)
		}
		exported, err := namer.Build(m)
		if err != nil {
			return fmt.Errorf("translating metric name %q: %w", m.Name, err)
		}
		if exported == otlptranslator.TargetInfoMetricName {
			return fmt.Errorf("metric name %q is reserved by the Prometheus exporter", m.Name)
		}
		keys = append(keys, "otel:"+strings.ToLower(m.Name), "prometheus:"+exported)
		if m.Type == otlptranslator.MetricTypeHistogram {
			for _, suffix := range []string{"_count", "_sum", "_bucket"} {
				keys = append(keys, "prometheus:"+exported+suffix)
			}
		}
	}
	for _, key := range keys {
		if previous, exists := p.owners[key]; exists && (owner != "" || previous != "") {
			return fmt.Errorf("metric identity %q is already reserved", key)
		}
	}
	for _, key := range keys {
		p.owners[key] = owner
	}
	return nil
}

// Preserve OTel attributes in exports, but validate identity using the same
// escaping and value representation as the Prometheus exporter.
func prometheusAttributes(attrs attribute.Set) (attribute.Set, error) {
	namer := otlptranslator.LabelNamer{UTF8Allowed: !prometheusTranslationStrategy.ShouldEscape()}
	translated := make([]attribute.KeyValue, 0, attrs.Len())
	seen := make(map[string]bool, attrs.Len())
	iter := attrs.Iter()
	for iter.Next() {
		kv := iter.Attribute()
		key, err := namer.Build(string(kv.Key))
		if err != nil {
			return attribute.Set{}, fmt.Errorf("translating snapshot label %q: %w", kv.Key, err)
		}
		if strings.HasPrefix(key, "__") {
			return attribute.Set{}, fmt.Errorf("snapshot label %q uses the reserved Prometheus prefix", kv.Key)
		}
		switch key {
		case otlptranslator.ScopeNameLabelKey, otlptranslator.ScopeVersionLabelKey, "otel_scope_schema_url":
			return attribute.Set{}, fmt.Errorf("snapshot label %q is reserved by the Prometheus exporter", kv.Key)
		}
		if seen[key] {
			return attribute.Set{}, fmt.Errorf("ambiguous snapshot label %q", key)
		}
		value := kv.Value.String()
		if !utf8.ValidString(value) {
			return attribute.Set{}, fmt.Errorf("snapshot label %q has an invalid UTF-8 value", kv.Key)
		}
		seen[key] = true
		translated = append(translated, attribute.String(key, value))
	}
	return attribute.NewSet(translated...), nil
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
	exportedScope, err := prometheusAttributes(args.Scope)
	if err != nil {
		return err
	}
	scopeKeys := make([]attribute.Key, 0, args.Scope.Len())
	for _, kv := range args.Scope.ToSlice() {
		scopeKeys = append(scopeKeys, kv.Key)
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
		exported, err := prometheusAttributes(attributes)
		if err != nil {
			return err
		}
		if seen[exported.Equivalent()] {
			return fmt.Errorf("duplicate snapshot observation attributes")
		}
		seen[exported.Equivalent()] = true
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
	if len(family.snapshots) > 0 && !slices.Equal(family.scopeKeys, scopeKeys) {
		return fmt.Errorf("snapshot scope attribute keys differ from existing family")
	}
	key := exportedScope.Equivalent()
	if previous := family.snapshots[key]; previous != nil {
		if !previous.scope.Equals(&args.Scope) {
			return fmt.Errorf("snapshot scope collides after Prometheus translation")
		}
		if !args.EvaluatedAt.After(previous.evaluatedAt) {
			return nil
		}
	}
	snapshot := &gaugeSnapshot{scope: args.Scope, evaluatedAt: args.EvaluatedAt, expiresAt: args.EvaluatedAt.Add(args.MaxAge)}
	if p.now().Before(snapshot.expiresAt) {
		snapshot.observations = observations
		snapshot.active = true
	}
	family.scopeKeys = scopeKeys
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

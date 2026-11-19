// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package insights

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/neilotoole/slogt"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/dsx-ai-factory/remediation-orchestrator/modules/history"
	"github.com/dsx-ai-factory/remediation-orchestrator/modules/metrics"
	"github.com/dsx-ai-factory/remediation-orchestrator/modules/recidivism"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/dbtest"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/telemetry"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/tenantcontext"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/worker"
)

func TestActivityRecidivismSnapshotExpiresHosts(t *testing.T) {
	mod, reader, _, clock := newRecidivismSnapshotTest(t, nil)
	ctx := tenantcontext.WithTenantIDInContext(t.Context(), "default")
	now := *clock
	recordRecidivismFailures(t, mod.historyModule, ctx, "older-node", now.Add(-47*time.Hour), "")
	recordRecidivismFailures(t, mod.historyModule, ctx, "newer-node", now.Add(-2*time.Hour), "sensor")

	for _, tc := range []struct {
		name string
		at   time.Time
		want int64
	}{
		{"both qualify", now, 2},
		{"older host expires", now.Add(4 * time.Hour), 1},
		{"all hosts expire", now.Add(49 * time.Hour), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			*clock = tc.at
			if _, err := mod.activityRecidivism(ctx, recidivismInputArgs{Now: tc.at}); err != nil {
				t.Fatal(err)
			}
			data := collectRecidivismMetrics(t, reader)
			assertRecidivousSnapshot(t, data, map[string]int64{"default": tc.want})
			if got := len(recidivismGaugePoints[int64](t, data, "maestro_recidivious_host_failures")); int64(got) != tc.want {
				t.Errorf("current host series = %d, want %d", got, tc.want)
			}
			if tc.want == 2 {
				failures := recidivismGaugePoints[int64](t, data, "maestro_recidivious_host_failures")
				got := make(map[string]int64)
				for _, point := range failures {
					hostname, _ := point.Attributes.Value("hostname")
					mode, _ := point.Attributes.Value("mode")
					got[hostname.AsString()+"/"+mode.AsString()] = point.Value
				}
				want := map[string]int64{"older-node/total_failures": 3, "newer-node/sensor": 3}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("legacy failures = %v, want %v", got, want)
				}
			}
		})
	}
}

func TestActivityRecidivismSnapshotUsesStableIdentity(t *testing.T) {
	for _, tc := range []struct {
		name      string
		hostnames [2]string
	}{
		{"shared hostname", [2]string{"shared-node", "shared-node"}},
		{"distinct hostnames", [2]string{"older-node", "newer-node"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mod, reader, _, clock := newRecidivismSnapshotTest(t, &recidivism.ModuleConfig{
				TimeWindow: "48h", RepeatFailures: 3, SameClassFailureThreshold: 2, StableIDField: "serial",
			})
			ctx := tenantcontext.WithTenantIDInContext(t.Context(), "default")
			now := *clock
			for _, host := range []struct {
				hostname string
				serial   string
				at       time.Time
				failures int
			}{
				{tc.hostnames[0], "older-serial", now.Add(-47 * time.Hour), 3},
				{tc.hostnames[1], "newer-serial", now.Add(-2 * time.Hour), 3},
				{tc.hostnames[0], "unqualified-serial", now.Add(-time.Hour), 1},
			} {
				for i := range host.failures {
					at := host.at.Add(time.Duration(i) * time.Minute)
					if err := mod.historyModule.Insert(ctx, &history.NodeHistory{
						Hostname: host.hostname, EventType: history.ENTERED_BREAKFIX, CreatedAt: at, OccurredAt: at,
						Tags: map[string]string{"serial": host.serial, "triage_class": "sensor"},
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			for _, evaluation := range []struct {
				at   time.Time
				want int64
			}{
				{now, 2},
				{now.Add(4 * time.Hour), 1},
				{now.Add(49 * time.Hour), 0},
			} {
				*clock = evaluation.at
				if _, err := mod.activityRecidivism(ctx, recidivismInputArgs{Now: evaluation.at}); err != nil {
					t.Fatal(err)
				}
				assertRecidivousSnapshot(t, collectRecidivismMetrics(t, reader), map[string]int64{"default": evaluation.want})
			}
		})
	}
}

func TestActivityRecidivismSnapshotInitiallyEmpty(t *testing.T) {
	mod, reader, _, clock := newRecidivismSnapshotTest(t, nil)
	ctx := tenantcontext.WithTenantIDInContext(t.Context(), "default")
	if _, err := mod.activityRecidivism(ctx, recidivismInputArgs{Now: *clock}); err != nil {
		t.Fatal(err)
	}
	stamps := assertRecidivousSnapshot(t, collectRecidivismMetrics(t, reader), map[string]int64{"default": 0})
	if stamps["default"] != float64(clock.Unix()) {
		t.Fatalf("timestamp = %v, want evaluation time %v", stamps, *clock)
	}
}

func TestActivityRecidivismSnapshotReplacesModeAndUsesInterval(t *testing.T) {
	config := &recidivism.ModuleConfig{TimeWindow: "48h", RepeatFailures: 3, SameClassFailureThreshold: 2}
	mod, reader, _, clock := newRecidivismSnapshotTest(t, config)
	mod.cfg.IntervalSecs = 120
	ctx := tenantcontext.WithTenantIDInContext(t.Context(), "default")
	recordRecidivismFailures(t, mod.historyModule, ctx, "example-node", clock.Add(-time.Hour), "sensor")
	for _, mode := range []string{"sensor", "total_failures"} {
		*clock = clock.Add(time.Minute)
		if _, err := mod.activityRecidivism(ctx, recidivismInputArgs{Now: *clock}); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			data := collectRecidivismMetrics(t, reader)
			assertRecidivousSnapshot(t, data, map[string]int64{"default": 1})
			points := recidivismGaugePoints[int64](t, data, MetricRecidivousHostFailures)
			got, _ := points[0].Attributes.Value("mode")
			if got.AsString() != mode || points[0].Value != 3 {
				t.Fatalf("mode/value = %v/%d, want %s/3", got, points[0].Value, mode)
			}
		}
		config.SameClassFailureThreshold = 0
	}
	*clock = clock.Add(6*time.Minute - time.Nanosecond)
	assertRecidivousSnapshot(t, collectRecidivismMetrics(t, reader), map[string]int64{"default": 1})
	*clock = clock.Add(time.Nanosecond)
	assertRecidivousSnapshot(t, collectRecidivismMetrics(t, reader), map[string]int64{})
}

func TestActivityRecidivismSnapshotQueryFailurePreservesMetrics(t *testing.T) {
	mod, reader, pool, clock := newRecidivismSnapshotTest(t, nil)
	ctx := tenantcontext.WithTenantIDInContext(t.Context(), "default")
	now := *clock
	recordRecidivismFailures(t, mod.historyModule, ctx, "example-node", now.Add(-time.Hour), "")
	if _, err := mod.activityRecidivism(ctx, recidivismInputArgs{Now: now}); err != nil {
		t.Fatal(err)
	}
	before := assertRecidivousSnapshot(t, collectRecidivismMetrics(t, reader), map[string]int64{"default": 1})
	pool.Close()
	if _, err := mod.activityRecidivism(ctx, recidivismInputArgs{Now: now.Add(49 * time.Hour)}); err == nil {
		t.Fatal("expected history query error")
	}
	after := assertRecidivousSnapshot(t, collectRecidivismMetrics(t, reader), map[string]int64{"default": 1})
	if !reflect.DeepEqual(after, before) {
		t.Errorf("failed query refreshed timestamps: got %v, want %v", after, before)
	}
	*clock = now.Add(15 * time.Minute)
	assertRecidivousSnapshot(t, collectRecidivismMetrics(t, reader), map[string]int64{})
}

func TestActivityRecidivismSnapshotDisabled(t *testing.T) {
	for name, previouslyPublished := range map[string]bool{"no previous count": false, "preserve previous count": true} {
		t.Run(name, func(t *testing.T) {
			mod, reader, _, clock := newRecidivismSnapshotTest(t, nil)
			ctx := tenantcontext.WithTenantIDInContext(t.Context(), "default")
			now := *clock
			want := map[string]int64{}
			if previouslyPublished {
				recordRecidivismFailures(t, mod.historyModule, ctx, "example-node", now.Add(-time.Hour), "")
				if _, err := mod.activityRecidivism(ctx, recidivismInputArgs{Now: now}); err != nil {
					t.Fatal(err)
				}
				want["default"] = 1
			}
			before := assertRecidivousSnapshot(t, collectRecidivismMetrics(t, reader), want)
			mod.recidivismModule = nil
			if _, err := mod.activityRecidivism(ctx, recidivismInputArgs{Now: now.Add(49 * time.Hour)}); err != nil {
				t.Fatal(err)
			}
			after := assertRecidivousSnapshot(t, collectRecidivismMetrics(t, reader), want)
			if !reflect.DeepEqual(after, before) {
				t.Errorf("disabled module refreshed timestamps: got %v, want %v", after, before)
			}
			*clock = now.Add(15 * time.Minute)
			assertRecidivousSnapshot(t, collectRecidivismMetrics(t, reader), map[string]int64{})
		})
	}
}

func TestActivityRecidivismSnapshotSeparatesTenants(t *testing.T) {
	mod, reader, _, clock := newRecidivismSnapshotTest(t, nil)
	ctxA := tenantcontext.WithTenantIDInContext(t.Context(), "tenant-a")
	ctxA = tenantcontext.WithTenantUUIDInContext(ctxA, "00000000-0000-0000-0000-000000000002")
	ctxB := tenantcontext.WithTenantIDInContext(t.Context(), "tenant-b")
	ctxB = tenantcontext.WithTenantUUIDInContext(ctxB, "00000000-0000-0000-0000-000000000003")
	now := *clock
	recordRecidivismFailures(t, mod.historyModule, ctxA, "example-node", now.Add(-time.Hour), "")
	for _, ctx := range []context.Context{ctxA, ctxB} {
		if _, err := mod.activityRecidivism(ctx, recidivismInputArgs{Now: now}); err != nil {
			t.Fatal(err)
		}
	}
	assertRecidivousSnapshot(t, collectRecidivismMetrics(t, reader), map[string]int64{"tenant-a": 1, "tenant-b": 0})
}

func TestActivityRecidivismSnapshotPublicationError(t *testing.T) {
	mod, reader, _, clock := newRecidivismSnapshotTest(t, nil)
	ctx := tenantcontext.WithTenantIDInContext(t.Context(), "default")
	if _, err := mod.activityRecidivism(ctx, recidivismInputArgs{Now: *clock}); err != nil {
		t.Fatal(err)
	}
	before := assertRecidivousSnapshot(t, collectRecidivismMetrics(t, reader), map[string]int64{"default": 0})
	mod.cfg.IntervalSecs = -1
	_, err := mod.activityRecidivism(ctx, recidivismInputArgs{Now: clock.Add(time.Minute)})
	if err == nil || !strings.Contains(err.Error(), "failed to publish recidivist snapshot") {
		t.Fatalf("activity error = %v", err)
	}
	after := assertRecidivousSnapshot(t, collectRecidivismMetrics(t, reader), map[string]int64{"default": 0})
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("publication error refreshed snapshot: %v -> %v", before, after)
	}
}

func newRecidivismSnapshotTest(t *testing.T, config *recidivism.ModuleConfig) (*Module, *sdkmetric.ManualReader, *pgxpool.Pool, *time.Time) {
	t.Helper()
	pool := dbtest.NewMaestroTestDB(t)
	logger := slogt.New(t)
	historyModule, err := history.NewModule(&history.ModuleConfig{}, "", pool, worker.NewMockWorker(), logger)
	if err != nil {
		t.Fatal(err)
	}
	if config == nil {
		config = &recidivism.ModuleConfig{TimeWindow: "48h", RepeatFailures: 3, SameClassFailureThreshold: 2}
	}
	recidivismModule, err := recidivism.NewModule(config, historyModule, nil, nil, "test-datacenter", worker.NewMockWorker(), logger)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
	producer := telemetry.NewIntGaugeSnapshotProducer(func() time.Time { return now })
	reader := sdkmetric.NewManualReader(sdkmetric.WithProducer(producer))
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() {
		if err := provider.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	mod := &Module{
		historyModule:    historyModule,
		recidivismModule: recidivismModule,
		metricsModule:    metrics.NewModule(worker.NewMockWorker(), telemetry.WithGaugeSnapshots(provider, producer), "test-datacenter", logger),
		logger:           logger,
		cfg:              &ModuleConfig{},
	}
	mod.cfg.InitDefaults()
	if err := mod.defineMetrics(); err != nil {
		t.Fatal(err)
	}
	return mod, reader, pool, &now
}

func recordRecidivismFailures(t *testing.T, mod *history.Module, ctx context.Context, hostname string, at time.Time, class string) {
	t.Helper()
	for i := range 3 {
		eventTime := at.Add(time.Duration(i) * time.Minute)
		if err := mod.Insert(ctx, &history.NodeHistory{
			Hostname: hostname, EventType: history.ENTERED_BREAKFIX, CreatedAt: eventTime, OccurredAt: eventTime,
			Tags: map[string]string{"triage_class": class},
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func collectRecidivismMetrics(t *testing.T, reader *sdkmetric.ManualReader) metricdata.ResourceMetrics {
	t.Helper()
	var data metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &data); err != nil {
		t.Fatal(err)
	}
	return data
}

func recidivismGaugePoints[N int64 | float64](t *testing.T, data metricdata.ResourceMetrics, name string) []metricdata.DataPoint[N] {
	t.Helper()
	for _, scope := range data.ScopeMetrics {
		for _, metric := range scope.Metrics {
			if metric.Name == name {
				gauge, ok := metric.Data.(metricdata.Gauge[N])
				if !ok {
					t.Fatalf("%s is %T, want a gauge", name, metric.Data)
				}
				return gauge.DataPoints
			}
		}
	}
	return nil
}

func assertRecidivousSnapshot(t *testing.T, data metricdata.ResourceMetrics, want map[string]int64) map[string]float64 {
	t.Helper()
	hosts := recidivismGaugePoints[int64](t, data, "maestro_recidivious_host_failures")
	updated := recidivismGaugePoints[float64](t, data, "maestro_recidivious_host_failures_last_updated_timestamp")
	if len(recidivismGaugePoints[int64](t, data, "maestro_recidivous_hosts")) != 0 {
		t.Fatal("aggregate metric still exported")
	}
	got := make(map[string]int64)
	timestamps := make(map[string]float64)
	hostTimestamps := make(map[attribute.Distinct]float64)
	for _, point := range updated {
		tenant, _ := point.Attributes.Value("tenant")
		if point.Attributes.HasValue("mode") {
			hostTimestamps[point.Attributes.Equivalent()] = point.Value
			continue
		}
		expected := attribute.NewSet(attribute.String("tenant", tenant.AsString()), attribute.String("datacenter_name", "test-datacenter"))
		if !point.Attributes.Equals(&expected) || point.Value <= 0 {
			t.Errorf("invalid success marker: %+v", point)
		}
		if _, exists := timestamps[tenant.AsString()]; exists {
			t.Errorf("duplicate marker for %q", tenant.AsString())
		}
		timestamps[tenant.AsString()] = point.Value
		got[tenant.AsString()] = 0
	}
	seen := make(map[string]bool)
	for _, point := range hosts {
		tenant, _ := point.Attributes.Value("tenant")
		identity, _ := point.Attributes.Value("recidivist_id")
		if identity.AsString() == "" || point.Value <= 0 {
			t.Errorf("invalid host observation: %+v", point)
		}
		key := tenant.AsString() + "/" + identity.AsString()
		if seen[key] {
			t.Errorf("duplicate host identity %s", key)
		}
		seen[key] = true
		got[tenant.AsString()]++
		if stamp, ok := hostTimestamps[point.Attributes.Equivalent()]; !ok || stamp != timestamps[tenant.AsString()] {
			t.Errorf("host does not belong to snapshot: %+v", point)
		}
	}
	if len(hostTimestamps) != len(hosts) {
		t.Errorf("host timestamp count = %d, want %d", len(hostTimestamps), len(hosts))
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("snapshot counts = %v, want %v", got, want)
	}
	return timestamps
}

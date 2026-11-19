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
	// Membership changes while the previous snapshot is still fresh.
	recordRecidivismFailures(t, mod.historyModule, ctx, "older-node", now.Add(-48*time.Hour+time.Minute), "")
	recordRecidivismFailures(t, mod.historyModule, ctx, "newer-node", now.Add(-48*time.Hour+6*time.Minute), "sensor")

	for _, tc := range []struct {
		name string
		at   time.Time
		want map[string]int64
	}{
		{"both qualify", now, map[string]int64{"older-node/total_failures": 3, "newer-node/sensor": 3}},
		{"older host expires", now.Add(4 * time.Minute), map[string]int64{"newer-node/sensor": 3}},
		{"all hosts expire", now.Add(9 * time.Minute), map[string]int64{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			*clock = tc.at
			if _, err := mod.activityRecidivism(ctx, recidivismInputArgs{Now: tc.at}); err != nil {
				t.Fatal(err)
			}
			data := collectRecidivismMetrics(t, reader)
			assertRecidivousSnapshot(t, data, map[string]int64{"default": int64(len(tc.want))})
			failures := recidivismGaugePoints[int64](t, data, "maestro_recidivious_host_failures")
			got := make(map[string]int64)
			for _, point := range failures {
				hostname, _ := point.Attributes.Value("hostname")
				mode, _ := point.Attributes.Value("mode")
				got[hostname.AsString()+"/"+mode.AsString()] = point.Value
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("host failures = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestActivityRecidivismSnapshotUsesStableIdentity(t *testing.T) {
	mod, reader, _, clock := newRecidivismSnapshotTest(t, &recidivism.ModuleConfig{
		TimeWindow: "48h", RepeatFailures: 3, SameClassFailureThreshold: 2, StableIDField: "serial",
	})
	ctx := tenantcontext.WithTenantIDInContext(t.Context(), "default")
	for _, host := range []struct {
		serial   string
		failures int
	}{
		{"serial-a", 3},
		{"serial-b", 3},
		{"unqualified-serial", 1},
	} {
		for i := range host.failures {
			at := clock.Add(-time.Hour + time.Duration(i)*time.Minute)
			if err := mod.historyModule.Insert(ctx, &history.NodeHistory{
				Hostname: "shared-node", EventType: history.ENTERED_BREAKFIX, CreatedAt: at, OccurredAt: at,
				Tags: map[string]string{"serial": host.serial, "triage_class": "sensor"},
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := mod.activityRecidivism(ctx, recidivismInputArgs{Now: *clock}); err != nil {
		t.Fatal(err)
	}
	data := collectRecidivismMetrics(t, reader)
	assertRecidivousSnapshot(t, data, map[string]int64{"default": 2})
	got := make(map[string]int64)
	for _, point := range recidivismGaugePoints[int64](t, data, MetricRecidivousHostFailures) {
		identity, _ := point.Attributes.Value("recidivist_id")
		hostname, _ := point.Attributes.Value("hostname")
		got[identity.AsString()] = point.Value
		if hostname.AsString() != "shared-node" {
			t.Errorf("hostname = %q, want shared-node", hostname.AsString())
		}
	}
	if want := map[string]int64{":serial-a": 3, ":serial-b": 3}; !reflect.DeepEqual(got, want) {
		t.Errorf("identity failures = %v, want %v", got, want)
	}
	projected, err := mod.recidivismModule.GetRecidivists(ctx, *clock)
	if err != nil {
		t.Fatal(err)
	}
	if status, ok := projected["shared-node"]; len(projected) != 1 || !ok || !status.IsRecidivist {
		t.Fatalf("hostname projection = %v, want one qualifying shared-node", projected)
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
		data := collectRecidivismMetrics(t, reader)
		assertRecidivousSnapshot(t, data, map[string]int64{"default": 1})
		points := recidivismGaugePoints[int64](t, data, MetricRecidivousHostFailures)
		got, _ := points[0].Attributes.Value("mode")
		if got.AsString() != mode || points[0].Value != 3 {
			t.Fatalf("mode/value = %v/%d, want %s/3", got, points[0].Value, mode)
		}
		config.SameClassFailureThreshold = 0
	}
	*clock = clock.Add(6*time.Minute - time.Nanosecond)
	assertRecidivousSnapshot(t, collectRecidivismMetrics(t, reader), map[string]int64{"default": 1})
	*clock = clock.Add(time.Nanosecond)
	assertRecidivousSnapshot(t, collectRecidivismMetrics(t, reader), map[string]int64{})
}

func TestActivityRecidivismSnapshotUnsuccessfulEvaluation(t *testing.T) {
	for _, tc := range []struct {
		name                string
		previouslyPublished bool
		queryFailure        bool
	}{
		{"history query fails", true, true},
		{"disabled before first publication", false, false},
		{"disabled after publication", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mod, reader, pool, clock := newRecidivismSnapshotTest(t, nil)
			ctx := tenantcontext.WithTenantIDInContext(t.Context(), "default")
			now := *clock
			want := map[string]int64{}
			if tc.previouslyPublished {
				recordRecidivismFailures(t, mod.historyModule, ctx, "example-node", now.Add(-time.Hour), "")
				if _, err := mod.activityRecidivism(ctx, recidivismInputArgs{Now: now}); err != nil {
					t.Fatal(err)
				}
				want["default"] = 1
			}
			before := assertRecidivousSnapshot(t, collectRecidivismMetrics(t, reader), want)
			if tc.queryFailure {
				pool.Close()
			} else {
				mod.recidivismModule = nil
			}
			*clock = now.Add(time.Minute)
			if _, err := mod.activityRecidivism(ctx, recidivismInputArgs{Now: *clock}); (err != nil) != tc.queryFailure {
				t.Fatalf("activity error = %v, want error %v", err, tc.queryFailure)
			}
			after := assertRecidivousSnapshot(t, collectRecidivismMetrics(t, reader), want)
			if !reflect.DeepEqual(after, before) {
				t.Errorf("unsuccessful evaluation refreshed timestamps: got %v, want %v", after, before)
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
	stamps := assertRecidivousSnapshot(t, collectRecidivismMetrics(t, reader), map[string]int64{"tenant-a": 1, "tenant-b": 0})
	for tenant, stamp := range stamps {
		if stamp != float64(now.Unix()) {
			t.Errorf("%s timestamp = %v, want evaluation time %v", tenant, stamp, now)
		}
	}
}

func TestActivityRecidivismSnapshotPublicationError(t *testing.T) {
	mod, reader, _, clock := newRecidivismSnapshotTest(t, nil)
	ctx := tenantcontext.WithTenantIDInContext(t.Context(), "default")
	if _, err := mod.activityRecidivism(ctx, recidivismInputArgs{Now: *clock}); err != nil {
		t.Fatal(err)
	}
	before := assertRecidivousSnapshot(t, collectRecidivismMetrics(t, reader), map[string]int64{"default": 0})
	// Inject a publication failure without changing the successful history query.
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

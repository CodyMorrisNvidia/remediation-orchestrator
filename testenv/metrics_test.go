// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package testenv

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neilotoole/slogt"
	"go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/workflow"

	"github.com/dsx-ai-factory/remediation-orchestrator/moduleloader"
	"github.com/dsx-ai-factory/remediation-orchestrator/modules"
	"github.com/dsx-ai-factory/remediation-orchestrator/modules/metrics"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/scriptrt"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/telemetry"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/tenant"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/tenantcontext"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/worker"
)

func TestDynamicMetricsKeepEnvironmentProvider(t *testing.T) {
	const snapshotName = "test_dynamic_snapshot"
	const ordinaryName = "test_dynamic_gauge"
	const httpName = "test_http_gauge"
	var runtimeMetrics atomic.Pointer[metrics.Module]
	var contextMetrics atomic.Pointer[metrics.Module]
	probe := moduleloader.NewModuleSpecNoConfig("metric_probe", func(_ *moduleloader.ParsedTOMLConfig, infra moduleloader.ModuleInfra, l *modules.Loader, w worker.Worker) (scriptrt.Module, error) {
		m, err := modules.LoadDependency[*metrics.Module](l, "metrics")
		if err != nil {
			return nil, err
		}
		if err := m.DefineIntGaugeSnapshot(snapshotName, "Test snapshot"); err != nil {
			return nil, err
		}
		if infra.MetadataOnly {
			runtimeMetrics.Store(m)
		} else {
			contextMetrics.Store(m)
		}
		w.RegisterActivity("metric_probe/publish", func(ctx context.Context, _ struct{}) (*struct{}, error) {
			err := m.ReplaceIntGaugeSnapshot(ctx, metrics.ReplaceIntGaugeSnapshotArgs{
				GaugeName: snapshotName, EvaluatedAt: time.Now(), MaxAge: time.Minute,
				Observations: []telemetry.IntGaugeObservation{{Value: 3, AttributeValues: map[string]string{"hostname": "node-a"}}},
			})
			return &struct{}{}, err
		})
		return m, nil
	})
	newEnv := func(name string, cfg Config) *Environment {
		t.Helper()
		cfg.TestName, cfg.MockDB, cfg.UseDynamicModuleLoading = t.Name()+name, true, true
		env, err := New(t.Context(), slogt.New(t), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := env.Close(); err != nil {
				t.Error(err)
			}
		})
		return env
	}
	var second *Environment
	first := newEnv("-a", Config{
		DynamicDefinitionOptions: []moduleloader.DynamicDefinitionOption{moduleloader.WithAdditionalModuleSpec(probe)},
		SetupEnvBeforeServerListenHook: func(*Environment) {
			// B replaces the global provider before A constructs its HTTP builder.
			second = newEnv("-b", Config{})
		},
		SetupEnvBeforeWorkerStartHook: func(env *Environment) error {
			env.TemporalWorker.RegisterWorkflow("publish-metrics", func(ctx workflow.Context) error {
				ctx = tenantcontext.WithTenantUUID(ctx, tenant.DefaultTenantUUID.String())
				ctx = tenantcontext.WithTenantID(ctx, tenant.DefaultTenantID)
				ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Second * 10})
				return workflow.ExecuteActivity(ctx, "metric_probe/publish", struct{}{}).Get(ctx, nil)
			})
			return nil
		},
	})
	// A new config forces construction after the second environment installed
	// its global provider, including a fresh dynamic activity cache entry.
	config := first.TenantConfigTOML() + "\n[modules.metric_probe]\n"
	if _, err := first.TenantStore.CreateConfig(t.Context(), tenant.DefaultTenantUUID, config, "test", nil); err != nil {
		t.Fatal(err)
	}
	response, requestErr := http.Get(first.ServerURL + "/metric-probe?tenant=" + tenant.DefaultTenantUUID.String())
	if requestErr != nil {
		t.Fatal(requestErr)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("probe status = %d, want 404", response.StatusCode)
	}
	if contextMetrics.Load() == nil {
		t.Fatal("HTTP builder did not construct metrics")
	}
	if _, err := contextMetrics.Load().SetIntGauge(t.Context(), metrics.SetIntGaugeArgs{GaugeName: httpName, GaugeDescription: "Test HTTP gauge", GaugeValue: 7}); err != nil {
		t.Fatal(err)
	}
	if _, err := first.runtimeBuilder(config); err != nil {
		t.Fatal(err)
	}
	if runtimeMetrics.Load() == nil {
		t.Fatal("runtime did not construct the metrics dependency")
	}
	if _, err := runtimeMetrics.Load().SetIntGauge(t.Context(), metrics.SetIntGaugeArgs{GaugeName: ordinaryName, GaugeDescription: "Test gauge", GaugeValue: 7}); err != nil {
		t.Fatal(err)
	}
	run, err := first.TemporalService.GetClient().ExecuteWorkflow(t.Context(), client.StartWorkflowOptions{
		TaskQueue: first.TemporalWorker.TaskQueue(), WorkflowExecutionTimeout: time.Second * 30,
	}, "publish-metrics")
	if err != nil {
		t.Fatal(err)
	}
	if err := run.Get(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	for _, env := range []*Environment{first, second} {
		var data metricdata.ResourceMetrics
		if err := env.MetricReader.Collect(t.Context(), &data); err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for _, scope := range data.ScopeMetrics {
			for _, metric := range scope.Metrics {
				seen[metric.Name] = true
			}
		}
		for _, name := range []string{snapshotName, ordinaryName, httpName, telemetry.TimestampMetricName(snapshotName), telemetry.TimestampMetricName(ordinaryName), telemetry.TimestampMetricName(httpName)} {
			if seen[name] != (env == first) {
				t.Errorf("environment %s has %s = %v, want %v", env.Config.TestName, name, seen[name], env == first)
			}
		}
	}
}

func TestRecidivismMetadataWithoutSnapshotExporter(t *testing.T) {
	const config = `
[modules.metrics]
[modules.history]
[modules.noderegistry]
[modules.recidivism]
repeat_failures = 3
[modules.insights]
`
	opts := []moduleloader.DynamicDefinitionOption{moduleloader.WithDynamicMeterProvider(noop.NewMeterProvider())}
	_, features, err := moduleloader.ConstructDocsRuntimeFromTOML(slogt.New(t), config, opts...)
	if err != nil {
		t.Fatal(err)
	}
	if features["insights"].Module == nil {
		t.Fatal("insights metadata was not loaded")
	}
	infra := moduleloader.NoopModuleInfra()
	infra.MetadataOnly = false
	_, err = moduleloader.BuildHTTPMuxFromTOML(slogt.New(t), config, infra, opts...)
	if err == nil || !strings.Contains(err.Error(), "metric snapshot producer is not configured") {
		t.Fatalf("runtime construction accepted an unwired provider: %v", err)
	}
}

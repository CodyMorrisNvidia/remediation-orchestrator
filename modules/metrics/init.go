// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"encoding/json"
	"fmt"

	"github.com/dsx-ai-factory/remediation-orchestrator/modules"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/scriptrt"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/telemetry"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/worker"
)

func init() {
	modules.RegisterConstruct("metrics", func(_ *ModuleConfig, _ *modules.Loader, infra modules.Infra, w worker.Worker) (scriptrt.Module, error) {
		if infra.MeterProvider == nil {
			return nil, fmt.Errorf("metrics meter provider is not configured")
		}
		provider := infra.MeterProvider
		if infra.MetadataOnly && telemetry.GaugeSnapshots(provider) == nil {
			// Offline metadata builds need snapshot definitions without export.
			// Keep the underlying meter for ordinary workflow bypass metrics;
			// activity construction still requires a fully wired provider.
			provider = telemetry.WithGaugeSnapshots(provider, telemetry.NewIntGaugeSnapshotProducer(nil))
		}
		return NewModule(w, provider, infra.Config.Datacenter, infra.Logger), nil
	})
	modules.RegisterModuleDescriptor("metrics", modules.ModuleRegistration{
		ParseConfig: func(raw json.RawMessage) (modules.ModuleConfig, error) {
			var c ModuleConfig
			if err := json.Unmarshal(raw, &c); err != nil {
				return nil, err
			}
			return &c, nil
		},
		ConfigDescriptor: &modules.ModuleConfigDescriptor{
			DisplayName: "Metrics Module",
			Description: "OpenTelemetry workflow metrics emission. Loaded automatically for every tenant; the table exists so dependents can declare a dependency on it.",
			FieldGroups: nil,
		},
	})
}

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package modules

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/core"
)

func TestConfigRefChanged(t *testing.T) {
	if changed, err := ConfigRefChanged(t.Context()); changed || err != nil {
		t.Fatalf("static module: changed=%t error=%v", changed, err)
	}
	ctx := WithConfigRefChangeProbe(t.Context(), func(context.Context) (bool, error) {
		return true, nil
	})
	if changed, err := ConfigRefChanged(ctx); !changed || err != nil {
		t.Fatalf("dynamic module: changed=%t error=%v", changed, err)
	}
}

// LoadAll skips a module on ErrDependencyNotConfigured, and the tenant skip
// report counts ErrSingleTenantOnly as a skip by design, so RequireCore's
// error must match both.
func TestRequireCoreReportsSingleTenantOnlyWithoutCore(t *testing.T) {
	t.Parallel()
	err := Infra{}.RequireCore("grafana")
	if !errors.Is(err, ErrSingleTenantOnly) || !errors.Is(err, ErrDependencyNotConfigured) || !strings.Contains(err.Error(), `"grafana"`) {
		t.Fatalf("RequireCore without Core = %v, want ErrSingleTenantOnly naming grafana", err)
	}
	if err := (Infra{Core: &core.Maestro{}}).RequireCore("grafana"); err != nil {
		t.Fatalf("RequireCore with Core = %v, want nil", err)
	}
}

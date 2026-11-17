// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tenant

import (
	"context"
	"errors"
	"testing"
)

func TestConfigRefChanged(t *testing.T) {
	if changed, err := ConfigRefChanged(t.Context()); changed || err != nil {
		t.Fatalf("static module: changed=%t error=%v", changed, err)
	}
	wantErr := errors.New("config read failed")
	var ctx context.Context
	ctx = WithConfigRefChangeProbe(t.Context(), func(readCtx context.Context) (bool, error) {
		if readCtx != ctx {
			t.Fatal("config probe did not receive the current activity context")
		}
		return true, wantErr
	})
	if changed, err := ConfigRefChanged(ctx); !changed || !errors.Is(err, wantErr) {
		t.Fatalf("dynamic module: changed=%t error=%v", changed, err)
	}
}

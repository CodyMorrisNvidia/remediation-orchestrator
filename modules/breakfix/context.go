// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package breakfix

import (
	"encoding/json"

	"github.com/dsx-ai-factory/remediation-orchestrator/modules/orchestration"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/knowledge"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/scriptrt"
)

// RepairContext carries one admission and its original fact into a workflow.
// Fact is read-only; the embedded Run holds the admission decision.
type RepairContext struct {
	orchestration.Run
	Fact *knowledge.Fact `json:"observation,omitempty"`
}

func (r *RepairContext) Attrs() scriptrt.StarDict {
	properties := make(map[string][]string)
	if r.Fact != nil {
		for _, p := range r.Fact.Properties {
			properties[p.Type] = append(properties[p.Type], p.Value)
		}
	}
	return scriptrt.StarDict{
		"workflow_id": scriptrt.MakeStarValue("Workflow that owns this admission.", r.WorkflowID),
		"source":      scriptrt.MakeStarValue("Provider publishing the triggering fact.", r.Source),
		"fact":        scriptrt.MakeStarValue("Selected provider catalog label.", r.Run.Fact),
		"system_key":  scriptrt.MakeStarValue("Key the provider uses when publishing the fact (Fact.SystemKey).", r.SystemKey),
		"observed_at": scriptrt.MakeStarValue("Fact version timestamp.", r.FactObservedAt),
		"state":       scriptrt.MakeStarValue("Admission state, independent of repair completion.", string(r.IngestionState)),
		"reason":      scriptrt.MakeStarValue("Recorded admission reason.", r.IngestionReason),
		"properties":  scriptrt.MakeStarValue("Original fact properties, preserving repeated values.", properties),
	}
}

// UnmarshalJSON restores the complete context from Temporal workflow arguments,
// including shared run fields that are not exposed as Starlark attributes.
func (r *RepairContext) UnmarshalJSON(data []byte) error {
	type plain RepairContext
	return json.Unmarshal(data, (*plain)(r))
}

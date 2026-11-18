// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package starlarkrt

import (
	"slices"
	"strings"

	"github.com/dsx-ai-factory/remediation-orchestrator/mcs"
	"github.com/dsx-ai-factory/remediation-orchestrator/mcs/simcore"
)

// RouteTarget keeps bridge aliases and serials consistent across renderer hosts.
// Real nodes take precedence over the bridge's default target names.
func RouteTarget(cluster *mcs.ClusterState, target string) string {
	if node, ok := cluster.ResolveNodeID(target); ok {
		return node
	}
	switch target {
	case "", "default", "unknown", simcore.ControlNode:
		return simcore.ControlNode
	default:
		return target
	}
}

// CompareRoutePatterns avoids map-order-dependent matches in either host.
func CompareRoutePatterns(left, right string) int {
	if len(left) != len(right) {
		return len(right) - len(left)
	}
	return strings.Compare(left, right)
}

// MatchingRoutePatterns establishes the same precedence before queues are reserved.
func MatchingRoutePatterns[T any](command string, routes map[string]T) []string {
	var patterns []string
	for pattern := range routes {
		if strings.Contains(command, pattern) {
			patterns = append(patterns, pattern)
		}
	}
	slices.SortFunc(patterns, CompareRoutePatterns)
	return patterns
}

type rendererRoute interface {
	RendererScope() (string, []string)
}

// SelectRendererRoutes limits each primitive's snapshot to its matching routes.
// Queue reservations retain their original precedence and are never repeated.
func SelectRendererRoutes[T rendererRoute](command string, candidates []T) ([]T, []string) {
	var routes []T
	nodeIDs := []string{}
	allNodes := false
	for _, candidate := range candidates {
		pattern, nodes := candidate.RendererScope()
		if !strings.Contains(command, pattern) {
			continue
		}
		routes = append(routes, candidate)
		if nodes == nil {
			allNodes = true
		} else {
			nodeIDs = append(nodeIDs, nodes...)
		}
	}
	if len(routes) == 0 {
		return nil, nil
	}
	if allNodes {
		return routes, nil
	}
	slices.Sort(nodeIDs)
	return routes, slices.Compact(nodeIDs)
}

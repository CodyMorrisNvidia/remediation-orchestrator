// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package scripttest

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/dsx-ai-factory/remediation-orchestrator/mcs"
	"github.com/dsx-ai-factory/remediation-orchestrator/mcs/starlarkrt"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/scriptrt"
	"github.com/dsx-ai-factory/remediation-orchestrator/third_party/starlark-go/starlark"
	"github.com/dsx-ai-factory/remediation-orchestrator/third_party/starlark-go/syntax"
)

func TestRenderRouteSnapshotNodeRegistration(t *testing.T) {
	for _, tc := range []struct {
		name   string
		nodes  starlark.Value
		mutate bool
		want   []string
	}{
		{name: "omitted"},
		{name: "none", nodes: starlark.None},
		{name: "serials-and-duplicates", nodes: starlark.NewList([]starlark.Value{
			starlark.String("serial-02"), starlark.String("node-01"), starlark.String("node-02"),
		}), want: []string{"node-02", "node-01"}},
		{name: "empty", nodes: starlark.NewList(nil), want: []string{}},
		{name: "detached-list", nodes: starlark.NewList([]starlark.Value{starlark.String("node-02")}), mutate: true, want: []string{"node-02"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness := newRenderHarness(t, mcs.NewClusterState("node-01", "node-02"))
			if err := harness.cluster.SetNodeSerial("node-02", "serial-02"); err != nil {
				t.Fatal(err)
			}
			handler := starlark.NewBuiltin("unused", func(_ *starlark.Thread, _ *starlark.Builtin, _ starlark.Tuple, _ []starlark.Tuple) (starlark.Value, error) {
				return starlark.None, nil
			})
			var kwargs []starlark.Tuple
			if tc.nodes != nil {
				kwargs = []starlark.Tuple{{starlark.String("nodes"), tc.nodes}}
			}
			if _, err := harness.onRender(nil, nil, starlark.Tuple{starlark.String("node-01"), starlark.String("probe"), handler}, kwargs); err != nil {
				t.Fatal(err)
			}
			if tc.mutate {
				if err := tc.nodes.(*starlark.List).SetIndex(0, starlark.String("keeper")); err != nil {
					t.Fatal(err)
				}
			}
			if got := harness.renderers["node-01"]["probe"].snapshotNodeIDs; !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("registered snapshot IDs = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestScriptAndStandaloneRendererRoutesAgree(t *testing.T) {
	const source = `
def render(call):
    return {"stdout": json.encode({"target": call.target, "node": call.node.id, "scope": sorted(call.nodes.keys()), "env": call.env})}
def decline(call):
    return None
def configure(cluster, config):
    for target in cluster.nodes() + ["mcs-scontrol"]:
        cluster.on_render(target, "probe", render, nodes=[] if target == "mcs-scontrol" else ["node-2"])
        cluster.on_render(target, "long-probe", decline, nodes=["node-1"])
    cluster.on_render("unknown", "alias-probe", render, nodes=[])
`
	for _, literalDefault := range []bool{false, true} {
		t.Run(map[bool]string{false: "bridge-alias", true: "literal-default-node"}[literalDefault], func(t *testing.T) {
			cluster := mcs.NewClusterState("aaa", "node-1", "node-2")
			if literalDefault {
				cluster.AddNode("default")
			}
			if err := cluster.SetNodeSerial("node-1", "serial-1"); err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			writeFixture(t, root, "renderer.star", source)
			native := starlarkrt.New(t.Context(), cluster, starlarkrt.Options{})
			if err := native.Load(root, "renderer.star", nil); err != nil {
				t.Fatal(err)
			}
			globals, err := starlark.ExecFileOptions(&syntax.FileOptions{Set: true, Recursion: true}, &starlark.Thread{Name: "route parity"}, "renderer.star", source, scriptrt.CoreStarlarkBuiltins())
			if err != nil {
				t.Fatal(err)
			}
			harness := newRenderHarness(t, cluster)
			targets := []string{"mcs-scontrol", "aaa", "node-1", "node-2"}
			if literalDefault {
				targets = append(targets, "default")
			}
			for _, target := range targets {
				nodes := starlark.NewList(nil)
				if target != "mcs-scontrol" {
					nodes = starlark.NewList([]starlark.Value{starlark.String("node-2")})
				}
				for _, pattern := range []string{"probe", "long-probe"} {
					handler, scope := globals["render"], nodes
					if pattern == "long-probe" {
						handler = globals["decline"]
						scope = starlark.NewList([]starlark.Value{starlark.String("node-1")})
					}
					if _, registerErr := harness.onRender(nil, nil, starlark.Tuple{starlark.String(target), starlark.String(pattern), handler, scope}, nil); registerErr != nil {
						t.Fatal(registerErr)
					}
				}
			}
			if _, registerErr := harness.onRender(nil, nil, starlark.Tuple{starlark.String("unknown"), starlark.String("alias-probe"), globals["render"], starlark.NewList(nil)}, nil); registerErr != nil {
				t.Fatal(registerErr)
			}
			for _, target := range []string{"", "default", "unknown", "mcs-scontrol", "node-1", "serial-1"} {
				for _, command := range []string{"probe", "long-probe", "alias-probe"} {
					environment := map[string]string{"CONFIG": "request"}
					want := native.HandleCommandWithEnvironment(target, command, environment)
					got := harness.HandleCommandWithEnvironment(target, command, environment)
					if want.ExitCode != 0 || !reflect.DeepEqual(got, want) {
						t.Fatalf("%q %q: script=%+v, standalone=%+v", target, command, got, want)
					}
					if command == "probe" {
						var call struct {
							Target string
							Node   string
							Scope  []string
						}
						if err := json.Unmarshal([]byte(got.Stdout), &call); err != nil {
							t.Fatalf("%q: decode renderer output: %v", target, err)
						}
						wantNode, wantScope := "aaa", []string{}
						switch target {
						case "default":
							if literalDefault {
								wantNode, wantScope = "default", []string{"node-2"}
							}
						case "node-1", "serial-1":
							wantNode, wantScope = "node-1", []string{"node-2"}
						}
						if call.Target != target || call.Node != wantNode || !reflect.DeepEqual(call.Scope, wantScope) {
							t.Errorf("%q: rendered target=%q, node=%q, scope=%v; want target=%q, node=%q, scope=%v", target, call.Target, call.Node, call.Scope, target, wantNode, wantScope)
						}
					}
				}
			}
		})
	}
}

func TestRenderRouteSnapshotNodesRejectsInvalidRegistration(t *testing.T) {
	for _, tc := range []struct {
		name  string
		nodes starlark.Value
		want  string
	}{
		{name: "string", nodes: starlark.String("node-01"), want: "nodes must be a list or None"},
		{name: "tuple", nodes: starlark.Tuple{starlark.String("node-01")}, want: "nodes must be a list or None"},
		{name: "element", nodes: starlark.NewList([]starlark.Value{starlark.MakeInt(1)}), want: "nodes[0] must be a string"},
		{name: "unknown", nodes: starlark.NewList([]starlark.Value{starlark.String("missing")}), want: `MCS node "missing" not found`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness := newRenderHarness(t, mcs.NewClusterState("node-01"))
			handler := starlark.NewBuiltin("unused", func(_ *starlark.Thread, _ *starlark.Builtin, _ starlark.Tuple, _ []starlark.Tuple) (starlark.Value, error) {
				return starlark.None, nil
			})
			_, err := harness.onRender(nil, nil, starlark.Tuple{starlark.String("node-01"), starlark.String("probe"), handler, tc.nodes}, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("registration error = %v, want %q", err, tc.want)
			}
			if len(harness.renderers) != 0 {
				t.Fatal("invalid registration installed a route")
			}
		})
	}
}

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package starlarkrt

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dsx-ai-factory/remediation-orchestrator/mcs"
	"github.com/dsx-ai-factory/remediation-orchestrator/mcs/simcore"
	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/scriptrt"
	"github.com/dsx-ai-factory/remediation-orchestrator/third_party/starlark-go/starlark"
)

// Options bounds callbacks so one broken renderer cannot indefinitely block its
// route or prevent shutdown. Print receives script print output, not SSH output.
type Options struct {
	CallbackTimeout time.Duration
	Print           func(string)
}

// Runtime shares the core command parser and state machine with ordinary MCS
// commands; a renderer can replace responses without reimplementing effects.
type Runtime struct {
	ctx      context.Context
	cluster  *mcs.ClusterState
	handler  *simcore.ClusterCommandHandler
	options  Options
	session  *scriptrt.Session
	invoke   starlark.Value
	returned starlark.Value
	turn     chan struct{}

	mu          sync.Mutex
	routes      map[string]map[string]*route
	configuring bool
	loaded      bool
}

type route struct {
	handler         starlark.Callable
	snapshotNodeIDs []string
	sequence        int
	tail            chan struct{}
}

type invocationRoute struct {
	route     *route
	substring string
	sequence  int
	after     <-chan struct{}
}

type invocation struct {
	routes []invocationRoute
	done   chan struct{}
}

// New keeps renderers optional so ordinary MCS behavior remains available
// without a separate script bundle.
func New(ctx context.Context, cluster *mcs.ClusterState, options Options) *Runtime {
	if options.CallbackTimeout <= 0 {
		options.CallbackTimeout = 30 * time.Second
	}
	runtime := &Runtime{
		ctx: ctx, cluster: cluster, handler: simcore.NewClusterCommandHandler(cluster), options: options,
		turn: make(chan struct{}, 1), routes: map[string]map[string]*route{},
	}
	runtime.turn <- struct{}{}
	return runtime
}

// Load requires an explicit root because renderers are trusted local code, not
// workflows fetched from a deployment. Symlinks and imports stay inside that root.
// The entry module must export configure(cluster, config).
func (r *Runtime) Load(root, script string, config *starlark.Dict) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.loaded || r.configuring {
		return errors.New("renderer is already loaded")
	}
	absolute, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	root, err = filepath.EvalSymlinks(absolute)
	if err != nil {
		return err
	}
	source := func(_ context.Context, name string) (*scriptrt.Script, error) {
		if contextErr := r.ctx.Err(); contextErr != nil {
			return nil, contextErr
		}
		path, resolveErr := resolveFile(root, name)
		if resolveErr != nil {
			return nil, resolveErr
		}
		contents, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil, readErr
		}
		return &scriptrt.Script{Name: name, Contents: string(contents)}, nil
	}
	entrypoint, err := source(r.ctx, script)
	if err != nil {
		return err
	}
	rt := scriptrt.NewRuntime(slog.Default())
	rt.LoadModules(scriptrt.NewModules(scriptrt.WithModule("mcs_runtime", scriptrt.ModuleFunc(
		"MCS renderer host capabilities.", func(*scriptrt.Session, *slog.Logger) scriptrt.StarDict {
			capture := starlark.NewBuiltin("mcs_runtime._capture", func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
				var value starlark.Value
				if unpackErr := starlark.UnpackArgs("mcs_runtime._capture", args, kwargs, "value", &value); unpackErr != nil {
					return nil, unpackErr
				}
				r.returned = value
				return starlark.None, nil
			})
			return scriptrt.StarDict{
				"host":     scriptrt.MakeStarValue("Renderer clock, decoding and uploads.", HostModule(r.ctx)["host"]),
				"_capture": scriptrt.MakeStarValue("Preserve native callback values without JSON conversion.", capture),
			}
		},
	))))
	r.session, err = rt.LoadScript(entrypoint, scriptrt.WithScriptSource(source))
	if err != nil {
		return rendererError(err)
	}
	bridge, err := rt.LoadScript(&scriptrt.Script{Name: "mcs-callback.star", Contents: `
def invoke(handler, arguments):
    mcs_runtime._capture(handler(*arguments))
`})
	if err != nil {
		return rendererError(err)
	}
	r.invoke, err = bridge.GetGlobal("invoke")
	if err != nil {
		return err
	}
	configure, err := r.session.GetGlobal("configure")
	if err != nil {
		return err
	}
	if _, ok := configure.(starlark.Callable); !ok {
		return errors.New("renderer must export configure(cluster, config)")
	}
	if config == nil {
		config = starlark.NewDict(0)
	}
	r.configuring = true
	_, err = r.call(r.ctx, "mcs configure", configure, starlark.Tuple{r, config})
	r.configuring = false
	if err != nil {
		r.routes = map[string]map[string]*route{}
		return rendererError(err)
	}
	r.loaded = true
	return nil
}

func resolveFile(root, name string) (string, error) {
	if filepath.IsAbs(name) {
		return "", fmt.Errorf("expected root-relative renderer path: %q", name)
	}
	path, err := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(name)))
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(root, path)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("renderer path escapes root: %q", name)
	}
	return path, nil
}

// HandleCommand preserves grouped-shell control flow and per-route selection
// order, so callback sequence numbers agree with the state transitions they see.
func (r *Runtime) HandleCommand(target, command string) *simcore.CommandResult {
	if err := r.ctx.Err(); err != nil {
		return commandError(err)
	}
	selected := r.selectRoutes(target, command)
	if selected == nil {
		return r.handler.HandleCommand(target, command)
	}
	defer close(selected.done)
	for _, candidate := range selected.routes {
		select {
		case <-candidate.after:
		case <-r.ctx.Done():
			return commandError(r.ctx.Err())
		}
	}
	if err := r.ctx.Err(); err != nil {
		return commandError(err)
	}
	return r.handler.HandleCommandWithRendererSelector(target, command, func(primitive string) (mcs.RendererFunc, []string) {
		return r.selectRenderer(target, primitive, selected.routes)
	})
}

// selectRenderer avoids copying peers for unrelated commands in a grouped
// script while keeping all matching handlers on one post-action snapshot.
func (r *Runtime) selectRenderer(target, command string, candidates []invocationRoute) (mcs.RendererFunc, []string) {
	var routes []invocationRoute
	nodeIDs := []string{}
	allNodes := false
	for _, candidate := range candidates {
		if !strings.Contains(command, candidate.substring) {
			continue
		}
		routes = append(routes, candidate)
		if candidate.route.snapshotNodeIDs == nil {
			allNodes = true
		} else {
			nodeIDs = append(nodeIDs, candidate.route.snapshotNodeIDs...)
		}
	}
	if len(routes) == 0 {
		return nil, nil
	}
	if allNodes {
		nodeIDs = nil
	} else {
		slices.Sort(nodeIDs)
		nodeIDs = slices.Compact(nodeIDs)
	}
	return func(ctx mcs.RenderContext) (mcs.CommandResponse, bool, error) {
		for _, candidate := range routes {
			response, handled, err := r.render(candidate.route.handler, candidate.sequence, target, ctx, candidate.route.snapshotNodeIDs...)
			if handled || err != nil {
				return response, handled, err
			}
		}
		return mcs.CommandResponse{}, false, nil
	}, nodeIDs
}

func (r *Runtime) selectRoutes(target, command string) *invocation {
	r.mu.Lock()
	defer r.mu.Unlock()
	routes := r.routes[r.nodeKey(target)]
	var patterns []string
	for pattern := range routes {
		if strings.Contains(command, pattern) {
			patterns = append(patterns, pattern)
		}
	}
	if len(patterns) == 0 {
		return nil
	}
	sort.Slice(patterns, func(i, j int) bool {
		if len(patterns[i]) != len(patterns[j]) {
			return len(patterns[i]) > len(patterns[j])
		}
		return patterns[i] < patterns[j]
	})
	selected := &invocation{done: make(chan struct{})}
	// Reserve every candidate under one lock so overlapping invocations cannot
	// acquire their routes in opposite orders and wait on each other.
	for _, pattern := range patterns {
		candidate := routes[pattern]
		candidate.sequence++
		selected.routes = append(selected.routes, invocationRoute{
			route: candidate, substring: pattern, sequence: candidate.sequence, after: candidate.tail,
		})
		candidate.tail = selected.done
	}
	return selected
}

func (r *Runtime) render(handler starlark.Callable, sequence int, target string, snapshot mcs.RenderContext, snapshotNodeIDs ...string) (mcs.CommandResponse, bool, error) {
	ctx, cancel := context.WithTimeout(r.ctx, r.options.CallbackTimeout)
	defer cancel()
	select {
	case <-r.turn:
	case <-ctx.Done():
		return mcs.CommandResponse{}, false, ctx.Err()
	}
	defer func() { r.turn <- struct{}{} }()
	call, err := CallValue(target, sequence, snapshot, snapshotNodeIDs...)
	if err != nil {
		return mcs.CommandResponse{}, false, err
	}
	value, err := r.call(ctx, "mcs.on_render "+target, handler, starlark.Tuple{call})
	if err != nil {
		return mcs.CommandResponse{}, false, rendererError(err)
	}
	if contextErr := ctx.Err(); contextErr != nil {
		return mcs.CommandResponse{}, false, contextErr
	}
	if value == starlark.None {
		return mcs.CommandResponse{}, false, nil
	}
	if _, ok := value.(*starlark.Dict); !ok {
		return mcs.CommandResponse{}, false, fmt.Errorf("mcs.on_render: handler must return a dict or None, got %s", value.Type())
	}
	response, err := Response(value)
	if err != nil {
		err = fmt.Errorf("mcs.on_render: %w", err)
	}
	return response, err == nil, err
}

func (r *Runtime) call(ctx context.Context, name string, function starlark.Value, args starlark.Tuple) (starlark.Value, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	modifier, cleanup := r.threadSetup(ctx, name)
	defer cleanup()
	bindings := &scriptrt.Args{
		Positional: map[string]any{"handler": function, "arguments": args},
		Types: scriptrt.ArgTypes{
			PositionalArgsOrder: []string{"handler", "arguments"},
			Args: map[string]scriptrt.ArgType{
				"handler":   {Name: "handler", Type: "any", Positional: true, Position: 0},
				"arguments": {Name: "arguments", Type: "any", Positional: true, Position: 1},
			},
		},
	}
	r.returned = nil
	if _, err := r.session.Execute(r.invoke, bindings, modifier); err != nil {
		return nil, err
	}
	if r.returned == nil {
		return nil, errors.New("renderer invocation did not capture a result")
	}
	return r.returned, nil
}

func (r *Runtime) threadSetup(ctx context.Context, name string) (scriptrt.ThreadModifier, func()) {
	var stops []func() bool
	modifier := func(thread *starlark.Thread) {
		thread.Name = name
		thread.Print = func(_ *starlark.Thread, text string) {
			if r.options.Print != nil {
				r.options.Print(text)
			}
		}
		thread.SetMaxExecutionSteps(10_000_000)
		thread.SetLocal(hostContextKey, ctx)
		stops = append(stops, context.AfterFunc(ctx, func() { thread.Cancel(ctx.Err().Error()) }))
	}
	return modifier, func() {
		for _, stop := range stops {
			stop()
		}
	}
}

func rendererError(err error) error {
	var eval *starlark.EvalError
	if errors.As(err, &eval) {
		return errors.New(eval.Backtrace())
	}
	return err
}

func commandError(err error) *simcore.CommandResult {
	return &simcore.CommandResult{Stderr: err.Error() + "\n", ExitCode: 1}
}

func (r *Runtime) nodeKey(target string) string {
	if node, ok := r.cluster.ResolveNodeID(target); ok {
		return node
	}
	switch target {
	case "", "default", "unknown", simcore.ControlNode:
		return simcore.ControlNode
	default:
		return target
	}
}

func (r *Runtime) String() string        { return "<mcs renderer cluster>" }
func (r *Runtime) Type() string          { return "mcs" }
func (r *Runtime) Freeze()               {}
func (r *Runtime) Truth() starlark.Bool  { return starlark.True }
func (r *Runtime) Hash() (uint32, error) { return 0, errors.New("unhashable type: mcs") }
func (r *Runtime) AttrNames() []string   { return []string{"nodes", "on_render"} }
func (r *Runtime) Attr(name string) (starlark.Value, error) {
	switch name {
	case "nodes":
		return starlark.NewBuiltin("mcs.nodes", r.nodes), nil
	case "on_render":
		return starlark.NewBuiltin("mcs.on_render", r.onRender), nil
	default:
		return nil, nil
	}
}

func (r *Runtime) nodes(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if err := starlark.UnpackArgs("mcs.nodes", args, kwargs); err != nil {
		return nil, err
	}
	nodes := r.cluster.ListNodes()
	ids := make([]string, len(nodes))
	for i, node := range nodes {
		ids[i] = node.ID
	}
	sort.Strings(ids)
	return stringList(ids), nil
}

func (r *Runtime) onRender(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	// Registration belongs to configure; allowing it in a callback would reorder
	// already selected commands and mutate routes during concurrent execution.
	if !r.configuring {
		return nil, errors.New("mcs.on_render is only available inside configure")
	}
	var target, substring string
	var handler starlark.Callable
	var nodes starlark.Value = starlark.None
	if err := starlark.UnpackArgs("mcs.on_render", args, kwargs, "node", &target, "substring", &substring, "handler", &handler, "nodes?", &nodes); err != nil {
		return nil, err
	}
	node := r.nodeKey(target)
	if node != simcore.ControlNode {
		if _, ok := r.cluster.ResolveNodeID(node); !ok {
			return nil, fmt.Errorf("MCS node %q not found", target)
		}
	}
	if substring == "" {
		return nil, errors.New("mcs.on_render needs a non-empty substring")
	}
	var snapshotNodeIDs []string
	if nodes != starlark.None {
		list, ok := nodes.(*starlark.List)
		if !ok {
			return nil, fmt.Errorf("mcs.on_render: nodes must be a list or None, got %s", nodes.Type())
		}
		// Retain an explicit empty scope and detach it from caller mutations so
		// later commands observe the selection registered during configure.
		snapshotNodeIDs = make([]string, 0, list.Len())
		seen := make(map[string]bool, list.Len())
		for i := range list.Len() {
			target, ok := starlark.AsString(list.Index(i))
			if !ok {
				return nil, fmt.Errorf("mcs.on_render: nodes[%d] must be a string, got %s", i, list.Index(i).Type())
			}
			nodeID, ok := r.cluster.ResolveNodeID(target)
			if !ok {
				return nil, fmt.Errorf("mcs.on_render: nodes[%d]: MCS node %q not found", i, target)
			}
			if !seen[nodeID] {
				snapshotNodeIDs = append(snapshotNodeIDs, nodeID)
				seen[nodeID] = true
			}
		}
	}
	if r.routes[node] == nil {
		r.routes[node] = map[string]*route{}
	}
	ready := make(chan struct{})
	close(ready)
	r.routes[node][substring] = &route{handler: handler, snapshotNodeIDs: snapshotNodeIDs, tail: ready}
	return starlark.None, nil
}

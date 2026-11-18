// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package scripttest

import (
	"errors"
	"fmt"

	"github.com/dsx-ai-factory/remediation-orchestrator/mcs"
	mcsrenderer "github.com/dsx-ai-factory/remediation-orchestrator/mcs/renderer"
	"github.com/dsx-ai-factory/remediation-orchestrator/mcs/simcore"
	"github.com/dsx-ai-factory/remediation-orchestrator/third_party/starlark-go/starlark"
)

type commandRenderer struct {
	handler         starlark.Callable
	snapshotNodeIDs []string
	sequence        int
	// Commands must reach MCS in route-selection order so sequence and state agree.
	tail chan struct{}
}

type commandRenderRoute struct {
	renderer  *commandRenderer
	substring string
	sequence  int
	after     <-chan struct{}
}

type commandRenderInvocation struct {
	environment map[string]string
	routes      []commandRenderRoute
	done        chan struct{}
}

const renderCallbackLocal = "maestro_test.mcs.on_render"

// Renderers execute within an in-flight command. Waiting for another workflow
// can create a cycle through that command's route queue.
func checkRenderOperation(thread *starlark.Thread, operation string) error {
	if thread != nil && thread.Local(renderCallbackLocal) != nil {
		return fmt.Errorf("%s is not supported inside mcs.on_render; read call.node/call.nodes and publish responses without starting or waiting for workflows", operation)
	}
	return nil
}

func (c *mcsCluster) handleRenderCommand(target, command string, invocation *commandRenderInvocation) *simcore.CommandResult {
	defer close(invocation.done)
	for _, route := range invocation.routes {
		select {
		case <-route.after:
		case <-c.test.ctx.Done():
			return &simcore.CommandResult{Stderr: c.test.ctx.Err().Error() + "\n", ExitCode: 1}
		}
	}
	if err := c.test.ctx.Err(); err != nil {
		return &simcore.CommandResult{Stderr: err.Error() + "\n", ExitCode: 1}
	}
	return c.handler.HandleCommandWithRendererSelector(target, command, func(primitive string) (mcs.RendererFunc, []string) {
		return c.selectCommandRenderer(target, primitive, invocation.routes, invocation.environment)
	})
}

// selectCommandRenderer bounds copying to adapters for this primitive. A later
// command's whole-cluster report must not enlarge a node-only probe's snapshot.
func (c *mcsCluster) selectCommandRenderer(target, command string, candidates []commandRenderRoute, environment map[string]string) (mcs.RendererFunc, []string) {
	routes, nodeIDs := mcsrenderer.SelectRendererRoutes(command, candidates)
	if len(routes) == 0 {
		return nil, nil
	}
	return func(ctx mcs.RenderContext) (mcs.CommandResponse, bool, error) {
		for _, route := range routes {
			response, handled, err := c.callCommandRenderer(route.renderer, route.sequence, target, ctx, environment)
			if handled || err != nil {
				return response, handled, err
			}
		}
		return mcs.CommandResponse{}, false, nil
	}, nodeIDs
}

func (c *mcsCluster) commandRoute(node, command string) (simcore.CommandResult, *commandRenderInvocation, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	substrings := mcsrenderer.MatchingRoutePatterns(command, c.renderers[node])
	static := mcsrenderer.MatchingRoutePatterns(command, c.commands[node])
	if len(substrings) == 0 && len(static) == 0 {
		return simcore.CommandResult{}, nil, false
	}
	// Static responses model failures before state changes and win exact ties.
	if len(static) > 0 && (len(substrings) == 0 || mcsrenderer.CompareRoutePatterns(static[0], substrings[0]) <= 0) {
		responses := c.commands[node][static[0]]
		result := responses.results[responses.next]
		if responses.next < len(responses.results)-1 {
			responses.next++
		}
		return result, nil, true
	}
	invocation := &commandRenderInvocation{done: make(chan struct{})}
	// Reserve all candidate queues atomically, before applying any effects.
	// Overlapping scripts then share one order rather than waiting cyclically
	// on routes they acquired at different points in their execution.
	for _, substring := range substrings {
		renderer := c.renderers[node][substring]
		renderer.sequence++
		invocation.routes = append(invocation.routes, commandRenderRoute{
			renderer: renderer, substring: substring, sequence: renderer.sequence, after: renderer.tail,
		})
		renderer.tail = invocation.done
	}
	return simcore.CommandResult{}, invocation, true
}

func (r commandRenderRoute) RendererScope() (string, []string) {
	return r.substring, r.renderer.snapshotNodeIDs
}

func (c *mcsCluster) callCommandRenderer(renderer *commandRenderer, sequence int, target string, ctx mcs.RenderContext, environment map[string]string) (response mcs.CommandResponse, handled bool, resultErr error) {
	resultErr = c.test.runCallback(c.test.ctx, "mcs.on_render "+target, func(thread *starlark.Thread) error {
		response, handled, resultErr = c.renderCommand(thread, renderer, sequence, target, ctx, environment)
		return resultErr
	}, func(err error) error {
		err = fmt.Errorf("mcs.on_render handler: %w", err)
		c.test.Error(err)
		return err
	})
	return
}

func (c *mcsCluster) renderCommand(thread *starlark.Thread, renderer *commandRenderer, sequence int, target string, ctx mcs.RenderContext, environment map[string]string) (mcs.CommandResponse, bool, error) {
	thread.SetLocal(renderCallbackLocal, true)
	call, err := mcsrenderer.CallValue(target, sequence, ctx, environment, renderer.snapshotNodeIDs...)
	if err != nil {
		return mcs.CommandResponse{}, false, err
	}
	value, err := starlark.Call(thread, renderer.handler, starlark.Tuple{call}, nil)
	if err != nil {
		return mcs.CommandResponse{}, false, err
	}
	if value == starlark.None {
		return mcs.CommandResponse{}, false, nil
	}
	if _, ok := value.(*starlark.Dict); !ok {
		return mcs.CommandResponse{}, false, fmt.Errorf("handler must return a dict or None, got %s", value.Type())
	}
	response, err := mcsrenderer.Response(value)
	return response, err == nil, err
}

// onRender lets tests supply custom responses without skipping the scenario's
// state changes, so each response can reflect the command's effects.
func (c *mcsCluster) onRender(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var target, substring string
	var handler starlark.Callable
	var nodes starlark.Value = starlark.None
	if err := starlark.UnpackArgs("mcs.on_render", args, kwargs, "node", &target, "substring", &substring, "handler", &handler, "nodes?", &nodes); err != nil {
		return nil, err
	}
	node := c.nodeKey(target)
	if node != simcore.ControlNode {
		if _, err := c.nodeID(node); err != nil {
			return nil, err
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
		// Preserve an explicit empty list and detach the selection from mutable
		// caller data so later commands use the registered snapshot scope.
		snapshotNodeIDs = make([]string, 0, list.Len())
		seen := make(map[string]bool, list.Len())
		for i := range list.Len() {
			target, ok := starlark.AsString(list.Index(i))
			if !ok {
				return nil, fmt.Errorf("mcs.on_render: nodes[%d] must be a string, got %s", i, list.Index(i).Type())
			}
			nodeID, err := c.nodeID(target)
			if err != nil {
				return nil, fmt.Errorf("mcs.on_render: nodes[%d]: %w", i, err)
			}
			if !seen[nodeID] {
				snapshotNodeIDs = append(snapshotNodeIDs, nodeID)
				seen[nodeID] = true
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.renderers[node] == nil {
		c.renderers[node] = map[string]*commandRenderer{}
	}
	ready := make(chan struct{})
	close(ready)
	c.renderers[node][substring] = &commandRenderer{handler: handler, snapshotNodeIDs: snapshotNodeIDs, tail: ready}
	return starlark.None, nil
}

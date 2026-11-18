// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package scriptrt

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/neilotoole/slogt"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"github.com/dsx-ai-factory/remediation-orchestrator/third_party/starlark-go/starlark"
)

func TestDependencyScriptLoader_PrivateSymbolsNotLoadable(t *testing.T) {
	rt := NewRuntimeWithModules(slog.Default(), NewModules())

	source := func(ctx context.Context, scriptName string) (*Script, error) {
		if scriptName != "dep.star" {
			t.Fatalf("unexpected scriptName %q", scriptName)
		}
		return &Script{
			Name: scriptName,
			Contents: strings.Join([]string{
				`_secret = "nope"`,
				`PUBLIC = "ok"`,
				"",
			}, "\n"),
		}, nil
	}

	root := &Script{
		Name: "root.star",
		Contents: strings.Join([]string{
			`load("dep.star", "_secret")`,
			`x = _secret`,
			"",
		}, "\n"),
	}

	_, err := rt.LoadScript(root, WithScriptSource(source))
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	// Starlark error message can vary; assert high-signal bits.
	if !strings.Contains(err.Error(), "_secret") {
		t.Fatalf("expected error mentioning _secret, got %v", err)
	}
}

func TestDependencyScriptLoader_CachesResolvedScripts(t *testing.T) {
	rt := NewRuntimeWithModules(slog.Default(), NewModules())

	var fetchCount int32
	source := func(ctx context.Context, scriptName string) (*Script, error) {
		atomic.AddInt32(&fetchCount, 1)
		if scriptName != "dep.star" {
			return nil, nil
		}
		return &Script{
			Name: scriptName,
			Contents: strings.Join([]string{
				`A = 1`,
				`B = 2`,
				"",
			}, "\n"),
		}, nil
	}

	root := &Script{
		Name: "root.star",
		Contents: strings.Join([]string{
			`load("dep.star", "A")`,
			`load("dep.star", "B")`,
			`x = A + B`,
			"",
		}, "\n"),
	}

	_, err := rt.LoadScript(root, WithScriptSource(source))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := atomic.LoadInt32(&fetchCount); got != 1 {
		t.Fatalf("expected dep fetch once due to cache, got %d", got)
	}
}

func TestDependencyScriptLoader_DetectsCycles(t *testing.T) {
	rt := NewRuntimeWithModules(slog.Default(), NewModules())

	source := func(ctx context.Context, scriptName string) (*Script, error) {
		switch scriptName {
		case "a.star":
			return &Script{
				Name: "a.star",
				Contents: strings.Join([]string{
					`load("b.star", "B")`,
					`A = 1`,
					"",
				}, "\n"),
			}, nil
		case "b.star":
			return &Script{
				Name: "b.star",
				Contents: strings.Join([]string{
					`load("a.star", "A")`,
					`B = 2`,
					"",
				}, "\n"),
			}, nil
		default:
			return nil, nil
		}
	}

	_, err := rt.LoadScript(&Script{Name: "a.star", Contents: `load("b.star", "B")` + "\n"}, WithScriptSource(source))
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "circular dependency detected") {
		t.Fatalf("expected cycle error, got %v", err)
	}
	// Should include the path to make debugging easy.
	if !strings.Contains(err.Error(), "a.star") || !strings.Contains(err.Error(), "b.star") {
		t.Fatalf("expected cycle error to mention path, got %v", err)
	}
}

func TestDependencyScriptLoader_SourceNilScriptReturnErrors(t *testing.T) {
	rt := NewRuntimeWithModules(slog.Default(), NewModules())

	source := func(ctx context.Context, scriptName string) (*Script, error) {
		return nil, nil
	}

	_, err := rt.LoadScript(&Script{Name: "root.star", Contents: `load("dep.star", "X")` + "\n"}, WithScriptSource(source))
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "script source returned nil") {
		t.Fatalf("expected nil-source error, got %v", err)
	}
}

func TestDependencyScriptLoader_RequiresDependencyScriptsInWorkflow(t *testing.T) {
	rt := NewRuntimeWithModules(slog.Default(), NewModules())

	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	testWf := func(ctx workflow.Context) error {
		// In a workflow, load() must NOT fetch dynamically.
		_, err := rt.LoadScript(
			&Script{Name: "root.star", Contents: `load("dep.star", "X")` + "\n"},
			WithWorkflowContext(ctx),
		)
		if err == nil {
			return fmt.Errorf("expected error, got nil")
		}
		if !strings.Contains(err.Error(), "dependency scripts must be provided") {
			return fmt.Errorf("expected dependency-scripts error, got %v", err)
		}
		return nil
	}

	env.RegisterWorkflow(testWf)
	env.ExecuteWorkflow(testWf)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("workflow failed: %v", err)
	}
}

func TestDependencyScriptLoader_DependencyScriptsSatisfyLoadInWorkflow(t *testing.T) {
	rt := NewRuntimeWithModules(slog.Default(), NewModules())

	testSuite := &testsuite.WorkflowTestSuite{}
	env := testSuite.NewTestWorkflowEnvironment()

	testWf := func(ctx workflow.Context) error {
		deps := map[string]*Script{
			"dep.star": {
				Name: "dep.star",
				Contents: strings.Join([]string{
					`X = 123`,
					"",
				}, "\n"),
			},
		}

		ses, err := rt.LoadScript(
			&Script{Name: "root.star", Contents: "load(\"dep.star\", \"X\")\nY = X\n"},
			WithWorkflowContext(ctx),
			WithDependencyScripts(deps),
		)
		if err != nil {
			return fmt.Errorf("unexpected error: %v", err)
		}
		if ses == nil || ses.globals == nil {
			return fmt.Errorf("expected session globals")
		}
		if _, ok := ses.globals["Y"]; !ok {
			return fmt.Errorf("expected Y to be present (derived from loaded X)")
		}
		return nil
	}

	env.RegisterWorkflow(testWf)
	env.ExecuteWorkflow(testWf)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("workflow failed: %v", err)
	}
}

// TestLoadScript_WithoutSourceFailsWhenScriptUsesLoad ensures that a script
// that uses load() fails when LoadScript is called without WithScriptSource.
// This documents the contract: startup paths (e.g. loadScriptsIntoStore) must
// pass WithScriptSource so scripts with load() succeed.
func TestLoadScript_WithoutSourceFailsWhenScriptUsesLoad(t *testing.T) {
	rt := NewRuntimeWithModules(slog.Default(), NewModules())

	root := &Script{
		Name:     "root.star",
		Contents: "load(\"dep.star\", \"X\")\nY = X\n",
	}

	_, err := rt.LoadScript(root)
	if err == nil {
		t.Fatalf("expected error when loading script with load() and no ScriptSource, got nil")
	}
	if !strings.Contains(err.Error(), "load() is not configured") {
		t.Fatalf("expected load() is not configured error, got %v", err)
	}
}

// TestScriptSourceFromFolder_ResolvesLoad ensures ScriptSourceFromFolder
// resolves load() from the same fs, so LoadScript(script, WithScriptSource(ScriptSourceFromFolder(fs))) succeeds.
// This would have caught the bug where loadScriptsIntoStore called LoadScript without WithScriptSource.
func TestScriptSourceFromFolder_ResolvesLoad(t *testing.T) {
	rt := NewRuntimeWithModules(slog.Default(), NewModules())

	fs := fstest.MapFS{
		"dep.star":  {Data: []byte("X = 42\n")},
		"root.star": {Data: []byte("load(\"dep.star\", \"X\")\nY = X\n")},
	}

	root := &Script{
		Name:           "root.star",
		Contents:       "load(\"dep.star\", \"X\")\nY = X\n",
		ContentsSHA256: ContentsToHash("load(\"dep.star\", \"X\")\nY = X\n"),
	}

	session, err := rt.LoadScript(root, WithScriptSource(ScriptSourceFromFolder(fs)))
	if err != nil {
		t.Fatalf("LoadScript with ScriptSourceFromFolder should succeed: %v", err)
	}
	if session == nil || session.globals == nil {
		t.Fatalf("expected session globals")
	}
	val, ok := session.globals["Y"]
	if !ok {
		t.Fatalf("expected Y (from loaded X) in globals")
	}
	// Y should be 42 from dep.star
	if val.String() != "42" {
		t.Fatalf("expected Y=42, got %s", val.String())
	}
}

func TestNativeLoadModulesReachImportedScripts(t *testing.T) {
	runtime := NewRuntime(slogt.New(t))
	calls := 0
	source := func(_ context.Context, name string) (*Script, error) {
		calls++
		if name != "dependency.star" {
			t.Fatalf("native module reached file source: %s", name)
		}
		return &Script{Name: name, Contents: "load(\"host_runtime\", native_value = \"value\")\nvalue = native_value\n"}, nil
	}
	script := &Script{Name: "root.star", Contents: "load(\"dependency.star\", \"value\")\nRESULT = value\n"}
	session, err := runtime.LoadScript(script,
		WithScriptSource(source),
		WithNativeLoadModules(map[string]starlark.StringDict{
			"host_runtime": {"value": starlark.String("native")},
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	value, err := session.GetGlobal("RESULT")
	if err != nil || value != starlark.String("native") || calls != 1 {
		t.Fatalf("value=%v, calls=%d, error=%v", value, calls, err)
	}
	_, err = runtime.LoadScript(&Script{Name: "default.star", Contents: `load("host_runtime", "value")`}, WithScriptSource(source))
	if err == nil || !strings.Contains(err.Error(), "must end with .star") {
		t.Fatalf("default load validation changed: %v", err)
	}
}

func TestLoadThreadModifiersBoundImportedInitialization(t *testing.T) {
	calls := 0
	_, err := NewRuntime(slogt.New(t)).LoadScript(
		&Script{Name: "root.star", Contents: `load("dependency.star", "value")`},
		WithDependencyScripts(map[string]*Script{
			"dependency.star": {Name: "dependency.star", Contents: "def spin():\n    for _ in range(100000):\n        pass\nspin()\nvalue = 1\n"},
		}),
		WithLoadThreadModifiers(func(thread *starlark.Thread) {
			calls++
			thread.SetMaxExecutionSteps(50)
		}),
	)
	if err == nil || !strings.Contains(err.Error(), "too many steps") || calls != 2 {
		t.Fatalf("initialization error=%v, modified threads=%d", err, calls)
	}
}

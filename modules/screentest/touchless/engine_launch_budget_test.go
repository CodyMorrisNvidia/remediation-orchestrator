// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package touchless

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

func budgetLaunchBatch(group string) []PlannedAction {
	return []PlannedAction{newLaunchAction("SNST", groupingUnitNode, []NodeRef{
		{Hostname: group + "-a", DatacenterNodeID: "d-" + group + "-a"},
		{Hostname: group + "-b", DatacenterNodeID: "d-" + group + "-b"},
	}, "st", "snst", "snst", group, 2, 0, nil, nil, nil)}
}

// budgetPhaseRun builds a phase pass over the tick, positioned at the perform
// stage, so two passes over one tick share its executor the way two phases do
func budgetPhaseRun(t *testing.T, module *Module, tick *TickContext, phase phaseSpec, groups ...string) *tickRun {
	t.Helper()
	run := &tickRun{m: module, tick: tick, phase: phase, outcome: newPhaseOutcome(), groups: map[string]*groupTick{}}
	for _, stage := range tickStageOrder {
		if stage == stagePerformBatches {
			break
		}
		if err := run.enterStage(stage); err != nil {
			t.Fatalf("enterStage(%s): %v", stage, err)
		}
	}
	for _, group := range groups {
		run.batches = append(run.batches, groupBatch{label: group, actions: budgetLaunchBatch(group), groups: []string{group}})
	}
	return run
}

func budgetTick(t *testing.T, cluster *fakeCluster, budget int) (*Module, *TickContext, phaseSpec) {
	t.Helper()
	module, _, phase := engineFixture(t, cluster)
	spec, err := module.resolveSpec(engineRootDict())
	if err != nil {
		t.Fatalf("resolveSpec: %v", err)
	}
	tick := mustTick(t, module, spec)
	// zero leaves beginTick's engine constant in place, which one test pins
	if budget > 0 {
		tick.exec.launchBudget = budget
	}
	return module, tick, phase
}

func budgetFooter(tick *TickContext) string {
	return strings.Join(footerLines(tick, nil, nil, nil), "\n")
}

func TestTickLaunchBudgetDefersLaunchesPastTheBudget(t *testing.T) {
	t.Parallel()
	cluster := newFakeCluster()
	module, tick, phase := budgetTick(t, cluster, 2)
	run := budgetPhaseRun(t, module, tick, phase, "g1", "g2", "g3", "g4")
	if err := run.performBatches(nil); err != nil {
		t.Fatalf("performBatches: %v", err)
	}
	if err := run.consumeThresholdOverrides(nil, &SelectResult{}); err != nil {
		t.Fatalf("consumeThresholdOverrides: %v", err)
	}
	if err := run.deriveTickConditions(&SelectResult{}); err != nil {
		t.Fatalf("deriveTickConditions: %v", err)
	}

	want := []string{"g1-a", "g1-b", "g2-a", "g2-b"}
	if got := cluster.launched(); !slices.Equal(got, want) {
		t.Errorf("launched = %v, want only the first two groups", got)
	}
	if len(run.failures) != 0 || len(run.conditions) != 0 {
		t.Errorf("failures = %v conditions = %+v, want a deferral to be neither", run.failures, run.conditions)
	}
	for _, group := range []string{"g1", "g2", "g3", "g4"} {
		if run.group(group).failed {
			t.Errorf("group %s marked failed, want no dirty batch", group)
		}
	}
	for _, execution := range run.outcome.Executions {
		if execution.Failed != nil {
			t.Errorf("execution %s failed = %+v, want none", execution.Batch, execution.Failed)
		}
	}
	for _, i := range []int{2, 3} {
		execution := run.outcome.Executions[i]
		if len(execution.Performed) != 0 || len(execution.Skipped) != 1 {
			t.Errorf("execution %s = %+v, want the launch skipped, nothing performed", execution.Batch, execution)
		}
	}
	for _, row := range cluster.recorded {
		for _, node := range row.Nodes {
			if strings.HasPrefix(node.Hostname, "g3") || strings.HasPrefix(node.Hostname, "g4") {
				t.Errorf("recorded %s for %s, want no receipt for an unstarted launch", row.TransitionType, node.Hostname)
			}
		}
	}
	if len(cluster.recorded) == 0 {
		t.Errorf("recorded nothing, want the started launches receipted")
	}

	if footer := budgetFooter(tick); !strings.Contains(footer, "launch budget reached: started 2 launches") {
		t.Errorf("footer = %q, want the reached budget printed", footer)
	}
}

func TestTickLaunchBudgetSpansPhases(t *testing.T) {
	t.Parallel()
	cluster := newFakeCluster()
	module, tick, phase := budgetTick(t, cluster, 3)
	first := budgetPhaseRun(t, module, tick, phase, "g1", "g2")
	second := budgetPhaseRun(t, module, tick, phase, "g3", "g4")
	for _, run := range []*tickRun{first, second} {
		if err := run.performBatches(nil); err != nil {
			t.Fatalf("performBatches: %v", err)
		}
	}
	if got := len(cluster.launched()); got != 6 {
		t.Errorf("launched %d nodes, want 6: the first phase's two launches count against the second's", got)
	}
	if len(first.outcome.Executions[0].Skipped)+len(first.outcome.Executions[1].Skipped) != 0 {
		t.Errorf("first phase skipped a launch under the budget")
	}
	if len(second.outcome.Executions[0].Skipped) != 0 || len(second.outcome.Executions[1].Skipped) != 1 {
		t.Errorf("second phase skipped = %d/%d, want only its second launch held back",
			len(second.outcome.Executions[0].Skipped), len(second.outcome.Executions[1].Skipped))
	}
}

func TestTickLaunchBudgetLaterTickLaunchesTheDeferredGroups(t *testing.T) {
	t.Parallel()
	cluster := newFakeCluster()
	module, tick, phase := budgetTick(t, cluster, 1)
	run := budgetPhaseRun(t, module, tick, phase, "g1", "g2")
	if err := run.performBatches(nil); err != nil {
		t.Fatalf("performBatches: %v", err)
	}
	if got := cluster.launched(); !slices.Equal(got, []string{"g1-a", "g1-b"}) {
		t.Fatalf("first tick launched = %v, want g1 only", got)
	}

	next := retick(t, module, tick)
	next.exec.launchBudget = 1
	again := budgetPhaseRun(t, module, next, phase, "g2")
	if err := again.performBatches(nil); err != nil {
		t.Fatalf("performBatches: %v", err)
	}
	if got := cluster.launched(); !slices.Equal(got, []string{"g1-a", "g1-b", "g2-a", "g2-b"}) {
		t.Errorf("after the later tick launched = %v, want g2 started with a fresh budget", got)
	}
	if len(again.outcome.Executions[0].Skipped) != 0 {
		t.Errorf("later tick skipped a launch under its own budget")
	}
}

func TestTickLaunchBudgetUnderTheBudgetChangesNothing(t *testing.T) {
	t.Parallel()
	cluster := newFakeCluster()
	module, tick, phase := budgetTick(t, cluster, 0)
	if tick.exec.launchBudget != tickLaunchBudget {
		t.Fatalf("launchBudget = %d, want the engine constant %d", tick.exec.launchBudget, tickLaunchBudget)
	}
	run := budgetPhaseRun(t, module, tick, phase, "g1", "g2", "g3")
	if err := run.performBatches(nil); err != nil {
		t.Fatalf("performBatches: %v", err)
	}
	if got := len(cluster.launched()); got != 6 {
		t.Errorf("launched %d nodes, want all 6", got)
	}
	for _, execution := range run.outcome.Executions {
		if len(execution.Skipped) != 0 || len(execution.Performed) == 0 {
			t.Errorf("execution %+v, want the launch performed and nothing skipped", execution)
		}
	}
	if footer := budgetFooter(tick); strings.Contains(footer, "launch budget") {
		t.Errorf("footer = %q, want no budget line under the budget", footer)
	}
}

func TestTickLaunchBudgetDefaultVersionStartsEveryLaunch(t *testing.T) {
	t.Parallel()
	cluster := newFakeCluster()
	module, _, phase := budgetTick(t, cluster, 1)
	spec, err := module.resolveSpec(engineRootDict())
	if err != nil {
		t.Fatalf("resolveSpec: %v", err)
	}
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.OnGetVersion(tickLaunchBudgetChangeID, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
	wf := func(ctx workflow.Context) error {
		tick, err := module.beginTick(ctx, spec, liveScope(t), false)
		if err != nil {
			return err
		}
		if tick.exec.launchBudget != 0 {
			return fmt.Errorf("launchBudget = %d, want no cap before the change", tick.exec.launchBudget)
		}
		run := budgetPhaseRun(t, module, tick, phase, "g1", "g2", "g3")
		if err := run.performBatches(ctx); err != nil {
			return err
		}
		if got := len(cluster.launched()); got != 6 {
			return fmt.Errorf("launched %d nodes, want every launch started", got)
		}
		if footer := budgetFooter(tick); strings.Contains(footer, "launch budget") {
			return fmt.Errorf("footer = %q, want no budget line before the change", footer)
		}
		return nil
	}
	env.RegisterWorkflow(wf)
	env.ExecuteWorkflow(wf)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
}

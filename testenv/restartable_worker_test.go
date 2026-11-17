// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package testenv

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/worker"
)

// The exported mock has no lifecycle or registration-order observations.
// Embed it so the spy only replaces the boundaries exercised here.
type replacementWorkerSpy struct {
	worker.Worker
	registrations []string
	starts        int
	stops         int
	startErr      error
	stopHook      func()
}

func newReplacementWorkerSpy() *replacementWorkerSpy {
	return &replacementWorkerSpy{Worker: worker.NewMockWorker()}
}

func (w *replacementWorkerSpy) RegisterActivity(name string, fn any) {
	w.registrations = append(w.registrations, fmt.Sprintf("activity:%s:%v", name, fn))
}

func (w *replacementWorkerSpy) RegisterWorkflow(name string, fn any) {
	w.registrations = append(w.registrations, fmt.Sprintf("workflow:%s:%v", name, fn))
}

func (w *replacementWorkerSpy) RegisterDynamicActivity(fn any) {
	w.registrations = append(w.registrations, fmt.Sprintf("dynamic-activity:%v", fn))
}

func (w *replacementWorkerSpy) RegisterDynamicWorkflow(fn any) {
	w.registrations = append(w.registrations, fmt.Sprintf("dynamic-workflow:%v", fn))
}

func (w *replacementWorkerSpy) Start() (func(), error) {
	w.starts++
	if w.startErr != nil {
		return nil, w.startErr
	}
	return w.Stop, nil
}

func (w *replacementWorkerSpy) Stop() {
	w.stops++
	if w.stopHook != nil {
		w.stopHook()
	}
}

func TestRestartableWorkerPreservesRegistrationOrder(t *testing.T) {
	var generations []*replacementWorkerSpy
	w := newRestartableWorker(func() worker.Worker {
		generation := newReplacementWorkerSpy()
		generations = append(generations, generation)
		return generation
	})
	w.RegisterWorkflow("first", 1)
	w.RegisterDynamicActivity(2)
	w.RegisterActivity("third", 3)
	w.RegisterDynamicWorkflow(4)
	w.RegisterActivity("last", 5)
	shutdown, err := w.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(shutdown)
	if err := w.restart(); err != nil {
		t.Fatal(err)
	}
	want := []string{"workflow:first:1", "dynamic-activity:2", "activity:third:3", "dynamic-workflow:4", "activity:last:5"}
	if len(generations) != 2 || generations[0] == generations[1] {
		t.Fatalf("replacement did not construct a fresh worker: %v", generations)
	}
	for i, generation := range generations {
		if !slices.Equal(generation.registrations, want) {
			t.Errorf("generation %d registrations = %v, want %v", i, generation.registrations, want)
		}
		if generation.starts != 1 {
			t.Errorf("generation %d starts = %d, want 1", i, generation.starts)
		}
	}
	if generations[0].stops != 1 || generations[1].stops != 0 {
		t.Fatalf("replacement stops = [%d, %d], want [1, 0]", generations[0].stops, generations[1].stops)
	}
	if w.TaskQueue() != "mock-task-queue" {
		t.Fatalf("task queue changed: %s", w.TaskQueue())
	}
	shutdown()
	w.Stop()
	if generations[1].stops != 1 {
		t.Fatalf("stable shutdown stopped replacement %d times, want 1", generations[1].stops)
	}
}

func TestEnvironmentRestartFailureRemainsClosableAndRetryable(t *testing.T) {
	startErr := errors.New("replacement start failed")
	first, failed, recovered := newReplacementWorkerSpy(), newReplacementWorkerSpy(), newReplacementWorkerSpy()
	failed.startErr = startErr
	generations := []*replacementWorkerSpy{first, failed, recovered}
	next := 0
	w := newRestartableWorker(func() worker.Worker {
		generation := generations[next]
		next++
		return generation
	})
	shutdown, err := w.Start()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	env := &Environment{
		ctx: ctx, cancel: cancel, TemporalWorker: w, restartableWorker: w,
		cleanups: []func() error{func() error { shutdown(); return nil }},
	}
	t.Cleanup(func() {
		if err := env.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := env.RestartTemporalWorker(); !errors.Is(err, startErr) {
		t.Fatalf("restart error = %v, want %v", err, startErr)
	}
	if first.stops != 1 || failed.stops != 1 {
		t.Fatalf("failed restart stops = [%d, %d], want [1, 1]", first.stops, failed.stops)
	}
	if err := env.RestartTemporalWorker(); err != nil {
		t.Fatal(err)
	}
	if env.TemporalWorker != w {
		t.Fatal("restart replaced the stable worker interface")
	}
	if err := env.Close(); err != nil {
		t.Fatal(err)
	}
	if first.stops != 1 || failed.stops != 1 || recovered.stops != 1 {
		t.Fatalf("cleanup stops = [%d, %d, %d], want [1, 1, 1]", first.stops, failed.stops, recovered.stops)
	}
	if err := env.RestartTemporalWorker(); err == nil {
		t.Fatal("restart after Close succeeded")
	}
	if next != 3 {
		t.Fatalf("restart after Close created a generation: %d", next)
	}
}

func TestRestartableWorkerFailedInitialStartStopsOnlyOnce(t *testing.T) {
	generation := newReplacementWorkerSpy()
	generation.startErr = errors.New("initial start failed")
	w := newRestartableWorker(func() worker.Worker { return generation })
	if _, err := w.Start(); !errors.Is(err, generation.startErr) {
		t.Fatalf("start error = %v, want %v", err, generation.startErr)
	}
	w.Stop()
	w.Stop()
	if generation.stops != 1 {
		t.Fatalf("failed generation stopped %d times, want 1", generation.stops)
	}
}

func TestEnvironmentRestartRequiresInitializedWorker(t *testing.T) {
	if err := (&Environment{}).RestartTemporalWorker(); err == nil {
		t.Fatal("restart without a worker succeeded")
	}
}

func TestEnvironmentRestartRejectsCanceledContext(t *testing.T) {
	generation := newReplacementWorkerSpy()
	created := 0
	w := newRestartableWorker(func() worker.Worker {
		created++
		return generation
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	env := &Environment{ctx: ctx, cancel: cancel, TemporalWorker: w, restartableWorker: w}
	if err := env.RestartTemporalWorker(); !errors.Is(err, context.Canceled) {
		t.Fatalf("restart error = %v, want context.Canceled", err)
	}
	if created != 1 {
		t.Fatalf("canceled environment created %d workers, want 1", created)
	}
}

func TestRestartableWorkerShutdownCanReadTaskQueue(t *testing.T) {
	generation := newReplacementWorkerSpy()
	w := newRestartableWorker(func() worker.Worker { return generation })
	generation.stopHook = func() {
		// Running schedule activities consult TaskQueue during worker shutdown.
		if got := w.TaskQueue(); got != "mock-task-queue" {
			t.Errorf("task queue = %q, want mock-task-queue", got)
		}
	}
	done := make(chan struct{})
	go func() {
		w.Stop()
		close(done)
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("worker shutdown blocked an activity reading its task queue")
	}
}

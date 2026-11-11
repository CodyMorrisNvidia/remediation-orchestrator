// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Command docsync copies the generated documentation into the source tree.
// Run it with "bazel run //docs:sync".
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dsx-ai-factory/remediation-orchestrator/docs/internal/docsync"
)

type listFlag []string

func (l *listFlag) String() string     { return fmt.Sprint(*l) }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

func main() {
	var mounts, specs listFlag
	flag.Var(&mounts, "mount", "generated directory as path=dir, repeatable; path is relative to docs/docs")
	flag.Var(&specs, "openapi", "OpenAPI document as name=file, repeatable; written to fern/apis/<name>/openapi/")
	flag.Parse()
	if err := run(mounts, specs); err != nil {
		fmt.Fprintln(os.Stderr, "docsync:", err)
		os.Exit(1)
	}
}

func run(mounts, specs listFlag) error {
	// bazel run starts in the runfiles tree; the sources are in the workspace.
	root := os.Getenv("BUILD_WORKSPACE_DIRECTORY")
	if root == "" {
		return fmt.Errorf("run it with bazel run //docs:sync")
	}
	parsedMounts, err := docsync.MountFlag(mounts)
	if err != nil {
		return err
	}
	parsedSpecs, err := docsync.SpecFlag(specs)
	if err != nil {
		return err
	}
	return docsync.Sync(filepath.Join(root, "docs", "docs"), filepath.Join(root, "fern"), parsedMounts, parsedSpecs)
}

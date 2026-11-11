// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"flag"
	"fmt"
	"os"

	"github.com/dsx-ai-factory/remediation-orchestrator/docs/internal/starlarkreference"
)

// Run generates the Starlark reference from os.Args and exits the process on
// failure. extraModuleConfig is appended to the -module-config file, so a
// binary that links more modules can document their tables too.
func Run(extraModuleConfig string) {
	outJSON := flag.String("out-json", "", "optional output JSON file of the reference data")
	outDocsDir := flag.String("out-docs-dir", "", "output directory for generated Fern MDX pages")
	moduleConfig := flag.String("module-config", "", "Remediation Orchestrator module TOML config for static module docs")
	flag.Parse()

	if *outDocsDir == "" {
		exitf("-out-docs-dir is required")
	}
	var moduleConfigData []byte
	if *moduleConfig != "" {
		var err error
		moduleConfigData, err = os.ReadFile(*moduleConfig)
		if err != nil {
			exitf("read module config: %v", err)
		}
	}

	ref, err := starlarkreference.Generate(string(moduleConfigData) + "\n" + extraModuleConfig)
	if err != nil {
		exitf("%v", err)
	}

	if err := starlarkreference.WritePages(*outDocsDir, ref); err != nil {
		exitf("%v", err)
	}
	// WritePages replaces the directory, so the data goes in afterward.
	if *outJSON != "" {
		if err := starlarkreference.WriteJSON(*outJSON, ref); err != nil {
			exitf("%v", err)
		}
	}
}

func exitf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "genstarlarkreference: "+format+"\n", args...)
	os.Exit(1)
}

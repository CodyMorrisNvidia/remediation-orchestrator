// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package starlarkreference

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dsx-ai-factory/remediation-orchestrator/sdk/scriptrt"
)

func TestGenerateIncludesExpectedSections(t *testing.T) {
	ref, err := Generate()
	if err != nil {
		t.Fatalf("Generate() failed: %v", err)
	}

	if ref.SchemaVersion != 3 {
		t.Fatalf("SchemaVersion = %d, want 3", ref.SchemaVersion)
	}
	if len(ref.CoreModules) != 3 {
		t.Fatalf("CoreModules length = %d, want 3", len(ref.CoreModules))
	}
	if ref.MaestroGlobals.Name != "" {
		t.Fatalf("MaestroGlobals.Name = %q, want empty builtin module name", ref.MaestroGlobals.Name)
	}

	assertFunction(t, ref.MaestroGlobals.Functions, "register_workflow")
	assertFunction(t, ref.MaestroGlobals.Functions, "sleep")
	assertFunction(t, ref.MaestroGlobals.Functions, "result")
	assertFunction(t, ref.MaestroGlobals.Functions, "ok")
	assertFunction(t, ref.MaestroGlobals.Functions, "err")
	assertType(t, ref.MaestroGlobals.Types, "Result")
}

func TestGenerateIncludesConfiguredMaestroModules(t *testing.T) {
	ref, err := Generate(`
[modules.http]
timeout = "5s"
`)
	if err != nil {
		t.Fatalf("Generate() failed: %v", err)
	}

	assertModule(t, ref.MaestroModules, "http")
	assertModule(t, ref.MaestroModules, "temporal")
	assertModule(t, ref.MaestroModules, "featureflags")
}

func TestMarshalIsStableJSON(t *testing.T) {
	ref, err := Generate()
	if err != nil {
		t.Fatalf("Generate() failed: %v", err)
	}

	got, err := Marshal(ref)
	if err != nil {
		t.Fatalf("Marshal() failed: %v", err)
	}
	if !json.Valid(got) {
		t.Fatalf("Marshal() produced invalid JSON: %s", got)
	}
	if got[len(got)-1] != '\n' {
		t.Fatal("Marshal() output should end with newline")
	}
}

func TestWritePagesUsesCategoryRoutes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "starlark")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll() failed: %v", err)
	}
	staleFiles := []string{
		"index.mdx",
		"language.mdx",
		"built-ins.mdx",
		"core-modules.mdx",
		"maestro-globals.mdx",
		"globals/index.mdx",
		"built-ins/type-methods/string.mdx",
	}
	for _, staleFile := range staleFiles {
		path := filepath.Join(dir, staleFile)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("MkdirAll() failed: %v", err)
		}
		if err := os.WriteFile(path, []byte("stale"), 0o644); err != nil {
			t.Fatalf("WriteFile() failed: %v", err)
		}
	}

	ref, err := Generate()
	if err != nil {
		t.Fatalf("Generate() failed: %v", err)
	}

	if err := WritePages(dir, ref); err != nil {
		t.Fatalf("WritePages() failed: %v", err)
	}

	globalsPage := filepath.Join(dir, "globals.mdx")
	content, readErr := os.ReadFile(globalsPage)
	if readErr != nil {
		t.Fatalf("ReadFile(%q) failed: %v", globalsPage, readErr)
	}
	if !strings.Contains(string(content), `title: "Globals"`) {
		t.Fatalf("globals page did not contain expected heading: %s", content)
	}
	for _, language := range []string{"globals/constants.mdx", "globals/language-functions.mdx", "types/dict.mdx"} {
		if _, err := os.Stat(filepath.Join(dir, language)); !os.IsNotExist(err) {
			t.Errorf("%s documents the Starlark language, which the reference omits (err %v)", language, err)
		}
	}
	generatedFiles := []string{
		"overview.mdx",
		"globals.mdx",
		"modules/overview.mdx",
		"modules/math.mdx",
		"types/overview.mdx",
		"types/result.mdx",
	}
	for _, generatedFile := range generatedFiles {
		if _, err := os.Stat(filepath.Join(dir, generatedFile)); err != nil {
			t.Fatalf("%s should be generated, got err %v", generatedFile, err)
		}
	}
	for generatedFile, want := range map[string]string{
		"modules/math.mdx":   "<StarlarkMember signature=\"math.",
		"globals.mdx":        "<StarlarkParam name=",
		"types/overview.mdx": "[Result](./result.mdx)",
		NavFile:              "path: " + NavRoot + "/modules/math.mdx",
	} {
		content, err := os.ReadFile(filepath.Join(dir, generatedFile))
		if err != nil {
			t.Fatalf("ReadFile(%q) failed: %v", generatedFile, err)
		}
		if !strings.Contains(string(content), want) {
			t.Errorf("%s did not contain %q", generatedFile, want)
		}
	}
	for generatedFile, want := range map[string]string{
		"globals.mdx":      `import { StarlarkMember } from "../../../../components/StarlarkMember";`,
		"modules/math.mdx": `import { StarlarkParam } from "../../../../../components/StarlarkParam";`,
	} {
		content, err := os.ReadFile(filepath.Join(dir, generatedFile))
		if err != nil {
			t.Fatalf("ReadFile(%q) failed: %v", generatedFile, err)
		}
		if !strings.Contains(string(content), want) {
			t.Errorf("%s did not contain %q", generatedFile, want)
		}
	}
	if err := filepath.Walk(dir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() || filepath.Ext(path) != ".mdx" {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(string(content), "---\ntitle: ") {
			t.Errorf("%s did not start with a title", path)
		}
		if strings.Contains(string(content), "StarlarkReference") {
			t.Errorf("%s still embeds the client-side reference component", path)
		}
		return nil
	}); err != nil {
		t.Fatalf("Walk(%q) failed: %v", dir, err)
	}
	for _, staleFile := range staleFiles {
		if _, err := os.Stat(filepath.Join(dir, staleFile)); !os.IsNotExist(err) {
			t.Fatalf("%s should not be generated, got err %v", staleFile, err)
		}
	}
}

func TestWritePagesRejectsDuplicateTypePages(t *testing.T) {
	ref := &Reference{
		MaestroGlobals: scriptrt.StarModuleDoc{
			Types: []scriptrt.StarTypeDoc{{
				Name: "Duplicate",
			}},
		},
		MaestroModules: []scriptrt.StarModuleDoc{{
			Name: "example",
			Types: []scriptrt.StarTypeDoc{{
				Name: "Duplicate",
			}},
		}},
	}

	err := WritePages(filepath.Join(t.TempDir(), "starlark"), ref)
	if err == nil {
		t.Fatal("WritePages() succeeded, want duplicate page error")
	}
	if !strings.Contains(err.Error(), `duplicate generated page path "types/duplicate.mdx"`) {
		t.Fatalf("WritePages() error = %v, want duplicate type page path", err)
	}
}

func assertFunction(t *testing.T, docs []scriptrt.StarFnDoc, name string) {
	t.Helper()
	for _, doc := range docs {
		if doc.Name == name {
			return
		}
	}
	t.Fatalf("missing function %q", name)
}

func assertModule(t *testing.T, docs []scriptrt.StarModuleDoc, name string) {
	t.Helper()
	for _, doc := range docs {
		if doc.Name == name {
			return
		}
	}
	t.Fatalf("missing module %q", name)
}

func assertType(t *testing.T, docs []scriptrt.StarTypeDoc, name string) {
	t.Helper()
	for _, doc := range docs {
		if doc.Name == name {
			return
		}
	}
	t.Fatalf("missing type %q", name)
}

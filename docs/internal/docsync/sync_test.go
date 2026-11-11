// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package docsync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) (docs, fern, generated string) {
	t.Helper()
	root := t.TempDir()
	docs, fern, generated = filepath.Join(root, "docs"), filepath.Join(root, "fern"), filepath.Join(root, "generated")
	write(t, docs, "index.yml", "# header\nnavigation:\n  - section: Reference\n    contents:\n      # BEGIN generated: reference/gen\n      - page: Stale\n        path: reference/gen/stale.md\n      # END generated: reference/gen\n      - page: Last\n        path: last.md\n")
	write(t, docs, "reference/gen/stale.md", "stale")
	write(t, generated, "nav.yml", "- page: Generated\n  path: reference/gen/page.md\n")
	write(t, generated, "page.md", "generated")
	write(t, generated, "data.json", "{}")
	write(t, generated, "spec.json", `{"swagger":"2.0"}`)
	return docs, fern, generated
}

func TestSyncSplicesNavigationAndReplacesPages(t *testing.T) {
	docs, fern, generated := fixture(t)
	spec := Spec{Name: "rest", File: filepath.Join(generated, "spec.json")}
	if err := Sync(docs, fern, []Mount{{Path: "reference/gen", Dir: generated}}, []Spec{spec}); err != nil {
		t.Fatal(err)
	}
	index, err := os.ReadFile(filepath.Join(docs, "index.yml"))
	if err != nil {
		t.Fatal(err)
	}
	want := "      # BEGIN generated: reference/gen\n      - page: Generated\n        path: reference/gen/page.md\n      # END generated: reference/gen\n"
	if !strings.Contains(string(index), want) || strings.Contains(string(index), "Stale") || !strings.Contains(string(index), "# header") {
		t.Errorf("index.yml = %q", index)
	}
	for name, present := range map[string]bool{
		"docs/reference/gen/page.md":          true,
		"docs/reference/gen/stale.md":         false,
		"docs/reference/gen/nav.yml":          false,
		"docs/reference/gen/data.json":        false,
		"fern/apis/rest/openapi/openapi.json": true,
	} {
		root := filepath.Dir(docs)
		_, err := os.Stat(filepath.Join(root, filepath.FromSlash(name)))
		if (err == nil) != present {
			t.Errorf("%s present = %v, want %v", name, err == nil, present)
		}
	}
	// A second run leaves the tree unchanged.
	if err := Sync(docs, fern, []Mount{{Path: "reference/gen", Dir: generated}}, []Spec{spec}); err != nil {
		t.Fatal(err)
	}
	again, _ := os.ReadFile(filepath.Join(docs, "index.yml"))
	if string(again) != string(index) {
		t.Errorf("index.yml changed on the second run: %q", again)
	}
}

func TestSyncRejectsMissingMarkersAndBadPaths(t *testing.T) {
	docs, fern, generated := fixture(t)
	if err := Sync(docs, fern, []Mount{{Path: "other", Dir: generated}}, nil); err == nil || !strings.Contains(err.Error(), "markers") {
		t.Errorf("Sync() without markers = %v, want marker error", err)
	}
	if err := Sync(docs, fern, []Mount{{Path: "../escape", Dir: generated}}, nil); err == nil {
		t.Error("Sync() accepted a mount outside the documentation root")
	}
}

func TestCanonicalSpecMergesTwinDefinitions(t *testing.T) {
	// The same model appears as "_.Run" and package-qualified, and the two
	// documents differ only in which name a reference uses.
	a := `{"paths":{"/runs":{"get":{"schema":{"$ref":"#/definitions/_.Run"}}}},"definitions":{"_.Run":{"type":"object"},"pkg_a.Run":{"type":"object"},"store.Item":{"type":"string"}}}`
	b := `{"definitions":{"store.Item":{"type":"string"},"pkg_a.Run":{"type":"object"},"_.Run":{"type":"object"}},"paths":{"/runs":{"get":{"schema":{"$ref":"#/definitions/pkg_a.Run"}}}}}`
	gotA, err := CanonicalSpec([]byte(a))
	if err != nil {
		t.Fatal(err)
	}
	gotB, err := CanonicalSpec([]byte(b))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotA) != string(gotB) {
		t.Errorf("documents differ:\n%s\n%s", gotA, gotB)
	}
	for _, want := range []string{`"#/definitions/Run"`, `"Item"`} {
		if !strings.Contains(string(gotA), want) {
			t.Errorf("canonical document lacks %s:\n%s", want, gotA)
		}
	}
	if strings.Contains(string(gotA), "pkg_a") || strings.Contains(string(gotA), "_.Run") {
		t.Errorf("canonical document keeps a qualifier:\n%s", gotA)
	}
}

func TestCanonicalSpecRejectsDifferingTwins(t *testing.T) {
	spec := `{"definitions":{"_.Run":{"type":"object"},"pkg.Run":{"type":"string"}}}`
	if _, err := CanonicalSpec([]byte(spec)); err == nil || !strings.Contains(err.Error(), "Run") {
		t.Errorf("err = %v, want a conflict on Run", err)
	}
}

func TestSyncRejectsTheDocumentationRootAsAMount(t *testing.T) {
	docs, fern, generated := fixture(t)
	if err := Sync(docs, fern, []Mount{{Path: ".", Dir: generated}}, nil); err == nil || !strings.Contains(err.Error(), "invalid mount path") {
		t.Errorf("err = %v, want an invalid mount path error", err)
	}
	if _, err := os.Stat(filepath.Join(docs, "reference", "gen", "stale.md")); err != nil {
		t.Errorf("the documentation tree changed: %v", err)
	}
}

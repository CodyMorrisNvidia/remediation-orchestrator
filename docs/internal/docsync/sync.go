// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package docsync copies the generated documentation into the source tree, so
// the Fern site builds from committed files without Bazel.
package docsync

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

const (
	// NavFile is the navigation fragment each generated directory carries.
	NavFile = "nav.yml"
	// IndexFile is the navigation file of the hand-written pages, below the
	// documentation root.
	IndexFile = "index.yml"
)

// Mount places a generated directory in the documentation tree.
type Mount struct {
	// Path is the directory's place below the documentation root, such as
	// "reference/starlark". The navigation file brackets its items with
	// "# BEGIN generated: <Path>" and "# END generated: <Path>" lines.
	Path string
	// Dir holds the generated pages and their navigation fragment.
	Dir string
}

// Spec places a generated OpenAPI document in the API the Fern configuration
// declares under fern/apis/<Name>.
type Spec struct {
	Name string
	File string
}

// Sync replaces each mounted directory below docsRoot with its generated pages,
// splices the navigation fragments into docsRoot/index.yml, and writes the
// OpenAPI documents below fernDir in the form CanonicalSpec produces. Generated JSON data is not copied: only pages
// belong in the tree.
func Sync(docsRoot, fernDir string, mounts []Mount, specs []Spec) error {
	index, err := os.ReadFile(filepath.Join(docsRoot, IndexFile))
	if err != nil {
		return err
	}
	for _, mount := range mounts {
		if err := validPath(mount.Path); err != nil {
			return err
		}
		fragment, err := os.ReadFile(filepath.Join(mount.Dir, NavFile))
		if err != nil {
			return err
		}
		if index, err = Splice(index, mount.Path, string(fragment)); err != nil {
			return fmt.Errorf("%s: %w", IndexFile, err)
		}
	}
	for _, mount := range mounts {
		target := filepath.Join(docsRoot, filepath.FromSlash(mount.Path))
		if err := os.RemoveAll(target); err != nil {
			return err
		}
		if err := copyTree(mount.Dir, target, func(rel string) bool {
			return rel == NavFile || filepath.Ext(rel) == ".json"
		}); err != nil {
			return err
		}
	}
	for _, spec := range specs {
		if spec.Name == "" || strings.ContainsAny(spec.Name, "/\\") || spec.Name == ".." {
			return fmt.Errorf("invalid API name %q", spec.Name)
		}
		raw, err := os.ReadFile(spec.File)
		if err != nil {
			return err
		}
		data, err := CanonicalSpec(raw)
		if err != nil {
			return fmt.Errorf("%s: %w", spec.File, err)
		}
		target := filepath.Join(fernDir, "apis", spec.Name, "openapi", "openapi.json")
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, data, 0o644); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(docsRoot, IndexFile), index, 0o644)
}

func validPath(p string) error {
	// "." would name the whole documentation root, and Sync replaces a mounted
	// directory wholesale.
	if p == "" || p == "." || path.IsAbs(p) || path.Clean(p) != p || p == ".." || strings.HasPrefix(p, "../") {
		return fmt.Errorf("invalid mount path %q", p)
	}
	return nil
}

// Splice replaces the lines between the BEGIN and END markers of name with the
// fragment, indented to match the BEGIN marker. Both markers must exist.
func Splice(index []byte, name, fragment string) ([]byte, error) {
	begin, end := "# BEGIN generated: "+name, "# END generated: "+name
	lines := strings.Split(string(index), "\n")
	first, last := -1, -1
	for i, line := range lines {
		switch strings.TrimSpace(line) {
		case begin:
			first = i
		case end:
			last = i
		}
	}
	if first < 0 || last < first {
		return nil, fmt.Errorf("missing %q and %q markers", begin, end)
	}
	indent := lines[first][:len(lines[first])-len(strings.TrimLeft(lines[first], " "))]
	var out []string
	out = append(out, lines[:first+1]...)
	for _, line := range strings.Split(strings.TrimRight(fragment, "\n"), "\n") {
		if line == "" {
			out = append(out, "")
			continue
		}
		out = append(out, indent+line)
	}
	out = append(out, lines[last:]...)
	return []byte(strings.Join(out, "\n")), nil
}

// copyTree copies the files under src to dst, skipping those for which skip
// reports true.
func copyTree(src, dst string, skip func(rel string) bool) error {
	// Runfiles are staged as symbolic links.
	src, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	return filepath.WalkDir(src, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, file)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "." || (skip != nil && skip(rel)) {
			if entry.IsDir() && rel != "." {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return os.MkdirAll(filepath.Join(dst, filepath.FromSlash(rel)), 0o755)
		}
		info, err := os.Stat(file)
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file", file)
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}

// MountFlag parses "path=dir" mount arguments.
func MountFlag(values []string) ([]Mount, error) {
	mounts := make([]Mount, 0, len(values))
	for _, value := range values {
		mountPath, dir, ok := strings.Cut(value, "=")
		if !ok || mountPath == "" || dir == "" {
			return nil, fmt.Errorf("mount %q must be path=dir", value)
		}
		mounts = append(mounts, Mount{Path: mountPath, Dir: dir})
	}
	slices.SortFunc(mounts, func(a, b Mount) int { return strings.Compare(a.Path, b.Path) })
	return mounts, nil
}

// SpecFlag parses "name=file" OpenAPI arguments.
func SpecFlag(values []string) ([]Spec, error) {
	specs := make([]Spec, 0, len(values))
	for _, value := range values {
		name, file, ok := strings.Cut(value, "=")
		if !ok || name == "" || file == "" {
			return nil, fmt.Errorf("openapi %q must be name=file", value)
		}
		specs = append(specs, Spec{Name: name, File: file})
	}
	return specs, nil
}

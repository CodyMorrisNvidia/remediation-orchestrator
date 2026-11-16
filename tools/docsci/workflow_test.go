// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package docsci

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bazelbuild/rules_go/go/runfiles"
	"gopkg.in/yaml.v3"
)

type docsStep struct {
	Name string            `yaml:"name"`
	If   string            `yaml:"if"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	With map[string]any    `yaml:"with"`
	Env  map[string]string `yaml:"env"`
}

func TestFernPublishingRequiresTrustedRevisionAndExplicitActivation(t *testing.T) {
	var workflow struct {
		On   map[string]any `yaml:"on"`
		Jobs map[string]struct {
			If    string     `yaml:"if"`
			Steps []docsStep `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(publicFile(t, ".github/workflows/fern.yml"), &workflow); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"pull_request", "pull_request_target", "merge_group"} {
		if _, ok := workflow.On[event]; ok {
			t.Errorf("credential-bearing workflow must not publish on %s", event)
		}
	}
	job := workflow.Jobs["publish"]
	for _, guard := range []string{
		"github.repository == 'dsx-ai-factory/remediation-orchestrator'",
		"github.event.repository.default_branch",
		"vars.DOCS_FERN_PRODUCTION_ENABLED == 'true'",
		"github.event_name == 'workflow_dispatch' && inputs.target == 'production'",
	} {
		if !strings.Contains(job.If, guard) {
			t.Errorf("missing publishing guard %q", guard)
		}
	}
	foundPublish := false
	for _, step := range job.Steps {
		if step.Name == "Publish" {
			foundPublish = true
			if step.Env["FERN_NO_VERSION_REDIRECTION"] != "true" {
				t.Error("publishing must use the installed CLI rather than the tag's version pin")
			}
			if step.Env["FERN_TOKEN"] == "" || !strings.Contains(step.Run, "--preview") || !strings.Contains(step.Run, `c.organization = "nvidia"`) {
				t.Error("publishing must distinguish authenticated preview and public production")
			}
		} else {
			for key, value := range step.Env {
				if strings.Contains(key, "FERN_TOKEN") || strings.Contains(value, "secrets.FERN_TOKEN") {
					t.Errorf("%s receives a publishing credential", step.Name)
				}
			}
		}
	}
	if !foundPublish {
		t.Fatal("missing Fern publishing step")
	}
}

func TestFernProductionSelectsOnlyReleasedDefaultBranchHistory(t *testing.T) {
	var workflow struct {
		Jobs map[string]struct {
			Steps []docsStep `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(publicFile(t, ".github/workflows/fern.yml"), &workflow); err != nil {
		t.Fatal(err)
	}
	var script string
	for _, step := range workflow.Jobs["publish"].Steps {
		if step.Name == "Select reviewed production revision" {
			script = step.Run
		}
	}
	if script == "" {
		t.Fatal("missing release revision selection")
	}
	for _, tt := range []struct {
		name, target, tag string
		wantErr           bool
	}{
		{name: "release", target: "production", tag: "v1.2.3"},
		{name: "docs correction", target: "production", tag: "docs-v1.2.3-1"},
		{name: "missing tag", target: "production", wantErr: true},
		{name: "branch", target: "production", tag: "main", wantErr: true},
		{name: "outside main", target: "production", tag: "v9.9.9", wantErr: true},
		{name: "preview tag", target: "preview", tag: "v1.2.3", wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			git := func(args ...string) string {
				t.Helper()
				cmd := exec.Command("git", append([]string{"-c", "user.name=Docs Test", "-c", "user.email=docs@example.com", "-c", "commit.gpgsign=false"}, args...)...)
				cmd.Dir = root
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v: %s", args, err, out)
				}
				return strings.TrimSpace(string(out))
			}
			git("init", "-q", "-b", "main")
			git("commit", "-q", "--allow-empty", "-m", "initial")
			want := git("rev-parse", "HEAD")
			git("tag", "v1.2.3")
			git("tag", "docs-v1.2.3-1")
			git("commit", "-q", "--allow-empty", "-m", "next")
			git("update-ref", "refs/remotes/origin/main", "HEAD")
			git("checkout", "-q", "--orphan", "other")
			git("commit", "-q", "--allow-empty", "-m", "unrelated")
			git("tag", "v9.9.9")
			git("checkout", "-q", "main")
			cmd := exec.Command("bash", "-c", script)
			cmd.Dir = root
			cmd.Env = append(os.Environ(), "DOCS_TARGET="+tt.target, "DOCS_RELEASE_TAG="+tt.tag, "DEFAULT_BRANCH=main", "GITHUB_STEP_SUMMARY="+filepath.Join(root, "summary"))
			out, err := cmd.CombinedOutput()
			if (err != nil) != tt.wantErr {
				t.Fatalf("selection error=%v, want failure %t: %s", err, tt.wantErr, out)
			}
			if !tt.wantErr && git("rev-parse", "HEAD") != want {
				t.Fatal("published revision differs from the release tag")
			}
		})
	}
}

func TestFernProductionValidatesHistoricalContentWithCurrentCheckers(t *testing.T) {
	var workflow struct {
		Jobs map[string]struct {
			Steps []docsStep `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(publicFile(t, ".github/workflows/fern.yml"), &workflow); err != nil {
		t.Fatal(err)
	}
	steps := make(map[string]docsStep)
	indices := make(map[string]int)
	for i, step := range workflow.Jobs["publish"].Steps {
		steps[step.Name], indices[step.Name] = step, i
	}
	order := []string{"Preserve trusted Fern validators", "Select reviewed production revision", "Verify generated documentation", "Install pinned Fern CLI", "Validate Fern documentation", "Publish"}
	for i, name := range order {
		if _, ok := indices[name]; !ok {
			t.Fatalf("missing step %q", name)
		}
		if i > 0 && indices[name] <= indices[order[i-1]] {
			t.Fatalf("%s must run after %s", name, order[i-1])
		}
	}
	for _, tt := range []struct {
		name, page, module, rejection string
	}{
		{name: "valid release", page: "# Guide\n", module: "http"},
		{name: "obsolete path checker", page: "![file](../../secret)\n", module: "http", rejection: "leaves the docs directory"},
		{name: "obsolete host policy", page: "https://internal.corp.invalid/guide\n", module: "http", rejection: "unreviewed URL host"},
		{name: "obsolete module policy", page: "# Guide\n", module: "unreviewed", rejection: "unreviewed module"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "checkout")
			runnerTemp := t.TempDir()
			write := func(name string, content []byte, mode os.FileMode) {
				t.Helper()
				file := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, content, mode); err != nil {
					t.Fatal(err)
				}
			}
			git := func(args ...string) string {
				t.Helper()
				cmd := exec.Command("git", append([]string{"-c", "user.name=Docs Test", "-c", "user.email=docs@example.com", "-c", "commit.gpgsign=false"}, args...)...)
				cmd.Dir = root
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v: %s", args, err, out)
				}
				return strings.TrimSpace(string(out))
			}
			// The tag's validators do nothing, and its policy accepts the unsafe content.
			for name, content := range map[string]string{
				"docs/check-fern.sh":                             "touch legacy-validator-used\n",
				".github/scripts/check_docs_scope.py":            "from pathlib import Path\nPath('legacy-validator-used').touch()\n",
				"tools/check-docs-paths":                         "from pathlib import Path\nPath('legacy-validator-used').touch()\n",
				"docs/public-scope.json":                         `{"modules":{"http":"http","unreviewed":"unreviewed"},"external_hosts":["internal.corp.invalid"]}`,
				"fern/fern.config.json":                          `{"version":"0.0.0"}`,
				"fern/guide.md":                                  tt.page,
				"out/bin/docs/fern-data/starlark-reference.json": `{"maestroModules":[{"name":"` + tt.module + `"}]}`,
			} {
				write(name, []byte(content), 0o644)
			}
			git("init", "-q", "-b", "main")
			git("add", ".")
			git("commit", "-q", "-m", "historical docs")
			release := git("rev-parse", "HEAD")
			git("tag", "v1.2.3")
			for _, name := range []string{"docs/check-fern.sh", ".github/scripts/check_docs_scope.py", "tools/check-docs-paths", "docs/public-scope.json", "fern/fern.config.json"} {
				write(name, publicFile(t, name), 0o644)
			}
			git("add", ".")
			git("commit", "-q", "-m", "current validators")
			git("update-ref", "refs/remotes/origin/main", "HEAD")
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "fern"), []byte("#!/bin/sh\ntest \"$FERN_NO_VERSION_REDIRECTION\" = true || exit 1\npwd >> \"$RUNNER_TEMP/fern-calls\"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"Preserve trusted Fern validators", "Select reviewed production revision", "Validate Fern documentation"} {
				cmd := exec.Command("bash", "-euc", steps[name].Run)
				cmd.Dir = root
				cmd.Env = append(os.Environ(), "RUNNER_TEMP="+runnerTemp, "GITHUB_WORKSPACE="+root,
					"DOCS_TARGET=production", "DOCS_RELEASE_TAG=v1.2.3", "DEFAULT_BRANCH=main",
					"FERN_NO_VERSION_REDIRECTION="+steps[name].Env["FERN_NO_VERSION_REDIRECTION"],
					"GITHUB_STEP_SUMMARY="+filepath.Join(runnerTemp, "summary"), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
				out, err := cmd.CombinedOutput()
				if name == "Validate Fern documentation" && tt.rejection != "" {
					if err == nil || !strings.Contains(string(out), tt.rejection) {
						t.Fatalf("validation error=%v, want %q: %s", err, tt.rejection, out)
					}
				} else if err != nil {
					t.Fatalf("%s: %v: %s", name, err, out)
				}
			}
			if git("rev-parse", "HEAD") != release {
				t.Fatal("validation must inspect the selected release tag")
			}
			if _, err := os.Stat(filepath.Join(root, "legacy-validator-used")); !os.IsNotExist(err) {
				t.Fatalf("a validator from the release tag ran: %v", err)
			}
			calls, err := os.ReadFile(filepath.Join(runnerTemp, "fern-calls"))
			if tt.rejection == "" {
				if err != nil || string(calls) != strings.Repeat(root+"\n", 3) {
					t.Fatalf("Fern must validate the tagged content directory: %v: %s", err, calls)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("Fern CLI ran before rejecting the unsafe tree: %v: %s", err, calls)
			}
		})
	}
}

func TestDocsWorkflowDeploymentBoundary(t *testing.T) {
	data := publicFile(t, ".github/workflows/docs.yml")
	var workflow struct {
		On          map[string]any    `yaml:"on"`
		Permissions map[string]string `yaml:"permissions"`
		Concurrency struct {
			CancelInProgress string `yaml:"cancel-in-progress"`
		} `yaml:"concurrency"`
		Jobs map[string]struct {
			Needs       string            `yaml:"needs"`
			If          string            `yaml:"if"`
			Permissions map[string]string `yaml:"permissions"`
			Outputs     map[string]string `yaml:"outputs"`
			Environment struct {
				Name string `yaml:"name"`
			} `yaml:"environment"`
			Steps []docsStep `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	if len(workflow.Permissions) != 1 || workflow.Permissions["contents"] != "read" {
		t.Fatalf("unexpected workflow permissions: %v", workflow.Permissions)
	}
	if _, ok := workflow.On["pull_request_target"]; ok {
		t.Fatal("docs must not execute candidate code in a privileged PR context")
	}
	if workflow.Concurrency.CancelInProgress != "${{ github.ref != format('refs/heads/{0}', github.event.repository.default_branch) }}" {
		t.Fatal("default-branch documentation deployments must not be cancelled by a newer workflow run")
	}
	build, deploy := workflow.Jobs["build"], workflow.Jobs["deploy"]
	if build.Permissions["pages"] != "read" || build.Permissions["contents"] != "read" || build.Permissions["id-token"] != "write" || len(build.Permissions) != 3 {
		t.Errorf("build must have only read permissions and the remote cache's token: %v", build.Permissions)
	}
	if deploy.Permissions["pages"] != "write" || deploy.Permissions["id-token"] != "write" || len(deploy.Permissions) != 2 {
		t.Errorf("unexpected deployment permissions: %v", deploy.Permissions)
	}
	if deploy.Needs != "build" || deploy.If != "needs.build.outputs.deploy == 'true'" || deploy.Environment.Name != "github-pages" {
		t.Fatal("deployment must depend on an eligible successful build and the protected Pages environment")
	}
	if build.Outputs["deploy"] != "${{ steps.pages.outcome == 'success' }}" {
		t.Fatal("deployment must require successful Pages configuration")
	}
	if _, ok := workflow.Jobs["fern"]; !ok {
		t.Fatal("Fern validation must run independently of the Pages build")
	}
	for _, step := range build.Steps {
		if strings.Contains(strings.ToLower(step.Name), "fern") {
			t.Fatal("Pages publication must not depend on Fern validation")
		}
	}
	foundConfiguration := false
	for _, step := range build.Steps {
		if step.Name != "Read Pages configuration" {
			continue
		}
		foundConfiguration = true
		for _, guard := range []string{
			"github.repository == 'dsx-ai-factory/remediation-orchestrator'",
			"github.ref == format('refs/heads/{0}', github.event.repository.default_branch)",
			"vars.DOCS_PAGES_ENABLED == 'true'",
			"(github.event_name == 'push' || github.event_name == 'workflow_dispatch')",
		} {
			if !strings.Contains(step.If, guard) {
				t.Errorf("Pages configuration is missing eligibility guard %q", guard)
			}
		}
		if step.With["enablement"] != false {
			t.Error("workflow must not enable Pages or select its access policy")
		}
	}
	if !foundConfiguration {
		t.Fatal("missing Pages configuration step")
	}
	for _, job := range workflow.Jobs {
		for _, step := range job.Steps {
			if step.Uses != "" {
				_, revision, _ := strings.Cut(step.Uses, "@")
				if len(revision) != 40 {
					t.Errorf("action must be pinned by commit: %q", step.Uses)
				}
			}
		}
	}
	if len(deploy.Steps) != 1 || !strings.HasPrefix(deploy.Steps[0].Uses, "actions/deploy-pages@") || deploy.Steps[0].Run != "" {
		t.Error("the write-enabled job must only deploy the built artifact")
	}
}

func TestDocsBuildFailureCannotProduceDeployableArtifact(t *testing.T) {
	data := publicFile(t, ".github/workflows/docs.yml")
	var workflow struct {
		Jobs map[string]struct {
			Steps []docsStep `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	var script string
	for _, step := range workflow.Jobs["build"].Steps {
		if step.Name == "Build site and generated references" {
			script = step.Run
		}
	}
	if script == "" {
		t.Fatal("missing build step")
	}
	for _, tt := range []struct {
		name     string
		bazel    string
		basePath string
		wantErr  bool
	}{
		{name: "complete site", bazel: "mkdir -p out/bin/docs/pages/docs\necho '<a href=\"/preview/docs/\">Guide</a><a href=\"/preview/docker-compose.yml\">Compose</a>' > out/bin/docs/pages/index.html\necho guide > out/bin/docs/pages/docs/index.html\necho services > out/bin/docs/pages/docker-compose.yml"},
		{name: "site root", bazel: "mkdir -p out/bin/docs/pages\necho '<a href=\"/docker-compose.yml\">Compose</a>' > out/bin/docs/pages/index.html\necho services > out/bin/docs/pages/docker-compose.yml", basePath: "/"},
		{name: "broken rendered download", bazel: "mkdir -p out/bin/docs/pages\necho '<a href=\"undefined/\">Compose</a>' > out/bin/docs/pages/index.html", wantErr: true},
		{name: "asset outside base path", bazel: "mkdir -p out/bin/docs/pages\necho '<a href=\"/docker-compose.yml\">Compose</a>' > out/bin/docs/pages/index.html\necho services > out/bin/docs/pages/docker-compose.yml", wantErr: true},
		{name: "unreviewed reference module", bazel: "mkdir -p out/bin/docs/pages\necho home > out/bin/docs/pages/index.html\necho '{\"maestroModules\":[{\"name\":\"unreviewed\"}]}' > out/bin/docs/pages/data/starlark-reference.json", wantErr: true},
		{name: "internal URL in prose", bazel: "mkdir -p out/bin/docs/pages\necho 'https://internal.corp.invalid/config' > out/bin/docs/pages/index.html", wantErr: true},
		{name: "internal URL in generated JSON", bazel: "mkdir -p out/bin/docs/pages\necho home > out/bin/docs/pages/index.html\necho '{\"maestroModules\":[{\"name\":\"http\",\"doc\":\"https://internal.corp.invalid/api\"}]}' > out/bin/docs/pages/data/starlark-reference.json", wantErr: true},
		{name: "failed build", bazel: "exit 17", wantErr: true},
		{name: "missing index", bazel: "exit 0", wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeDocsAuditInputs(t, root)
			if err := os.WriteFile(filepath.Join(root, "bazelisk"), []byte("#!/bin/bash\nset -e\n"+tt.bazel+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", "-c", script)
			cmd.Dir = root
			basePath := tt.basePath
			if basePath == "" {
				basePath = "/preview/"
			}
			cmd.Env = append(os.Environ(), "RUNNER_TEMP="+root,
				"DOCS_SITE_URL=https://docs.example.com", "DOCS_BASE_URL="+basePath)
			output, err := cmd.CombinedOutput()
			if (err != nil) != tt.wantErr {
				t.Fatalf("build step error = %v, want failure %t: %s", err, tt.wantErr, output)
			}
		})
	}
}

func writeDocsAuditInputs(t *testing.T, root string) {
	t.Helper()
	validator := publicFile(t, ".github/scripts/check_docs_links.py")
	for name, content := range map[string]string{
		".github/scripts/check_docs_links.py":             string(validator),
		"docs/public-scope.json":                          `{"modules":{"http":"http"},"external_hosts":[]}`,
		"out/bin/docs/pages/data/starlark-reference.json": `{"maestroModules":[{"name":"http"}]}`,
		"out/bin/docs/pages/swagger.json":                 `{}`,
		"out/bin/docs/pages/docker-compose.yml":           "services: {}\n",
	} {
		file := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func publicFile(t *testing.T, rel string) []byte {
	t.Helper()
	repo := runfiles.CurrentRepository()
	if repo == "" {
		repo = "_main"
	}
	file, err := runfiles.Rlocation(repo + "/" + rel)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestLicenseHeadersRunsForApprovedMirrorsAndMergeQueue(t *testing.T) {
	var workflow struct {
		On struct {
			Push struct {
				Branches []string `yaml:"branches"`
			} `yaml:"push"`
			MergeGroup  *struct{} `yaml:"merge_group"`
			PullRequest *struct{} `yaml:"pull_request"`
		} `yaml:"on"`
	}
	if err := yaml.Unmarshal(publicFile(t, ".github/workflows/license-headers.yml"), &workflow); err != nil {
		t.Fatal(err)
	}
	if workflow.On.PullRequest != nil || workflow.On.MergeGroup == nil {
		t.Fatal("license headers must use approved mirror pushes and merge groups")
	}
	for _, ref := range []string{"main", "pull-request/44"} {
		matched := false
		for _, pattern := range workflow.On.Push.Branches {
			ok, err := filepath.Match(pattern, ref)
			if err != nil {
				t.Fatal(err)
			}
			matched = matched || ok
		}
		if !matched {
			t.Errorf("license headers do not run for %s", ref)
		}
	}
}

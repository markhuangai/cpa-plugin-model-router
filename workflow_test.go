package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

var workflowPaths = []string{
	".github/workflows/test.yml",
	".github/workflows/codeql.yml",
	".github/workflows/release.yml",
	".github/workflows/promote.yml",
	".github/workflows/remote-dev.yml",
}

func TestWorkflowYAML(t *testing.T) {
	for _, path := range workflowPaths {
		t.Run(path, func(t *testing.T) {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var document yaml.Node
			if err := yaml.Unmarshal(raw, &document); err != nil {
				t.Fatalf("invalid workflow YAML: %v", err)
			}
			if len(document.Content) != 1 || len(document.Content[0].Content) == 0 {
				t.Fatal("workflow YAML is empty")
			}
		})
	}
}

func TestWorkflowRunnersAndActionRuntimes(t *testing.T) {
	allowedRunners := map[string]map[string]bool{
		".github/workflows/test.yml": {
			"ubuntu-latest":  true,
			"windows-latest": true,
		},
		".github/workflows/codeql.yml": {
			"ubuntu-latest": true,
		},
		".github/workflows/promote.yml": {"ubuntu-latest": true},
		".github/workflows/release.yml": {
			"ubuntu-latest": true,
		},
	}
	expectedRunners := map[string]int{
		".github/workflows/test.yml":       2,
		".github/workflows/codeql.yml":     2,
		".github/workflows/release.yml":    3,
		".github/workflows/promote.yml":    1,
		".github/workflows/remote-dev.yml": 0,
	}
	allowedActions := map[string]bool{
		"actions/checkout@v7":          true,
		"actions/setup-go@v7":          true,
		"actions/setup-node@v7":        true,
		"actions/upload-artifact@v7":   true,
		"actions/download-artifact@v8": true,
		"actions/github-script@v9":     true,
	}

	for _, path := range workflowPaths {
		var workflow workflowDefinition
		readWorkflowYAML(t, path, &workflow)
		runnerCount := 0
		for _, job := range workflow.Jobs {
			if job.RunsOn != "" {
				if !allowedRunners[path][job.RunsOn] {
					t.Errorf("%s uses unsupported runner %q", path, job.RunsOn)
				}
				runnerCount++
			}
			for _, step := range job.Steps {
				if strings.HasPrefix(step.Uses, "actions/") && !allowedActions[step.Uses] {
					t.Errorf("%s uses an action without the approved Node 24 runtime: %s", path, step.Uses)
				}
			}
		}
		if runnerCount != expectedRunners[path] {
			t.Errorf("%s runner count = %d, want %d", path, runnerCount, expectedRunners[path])
		}
	}
}

type workflowDefinition struct {
	Name        string
	On          map[string]any
	Permissions map[string]string
	Jobs        map[string]struct {
		Name        string
		If          string
		Needs       string
		RunsOn      string `yaml:"runs-on"`
		Uses        string
		With        map[string]any
		Secrets     map[string]string
		Permissions map[string]string
		Concurrency map[string]any
		Strategy    struct {
			FailFast bool `yaml:"fail-fast"`
			Matrix   struct {
				Include []struct {
					Language  string
					BuildMode string `yaml:"build-mode"`
				}
			}
		}
		Steps []struct {
			Name string
			Uses string
			If   string
			Run  string
			With map[string]any
			Env  map[string]string
		}
	}
}

func TestCodeQLLanguageMatrixAndAggregate(t *testing.T) {
	var workflow workflowDefinition
	readWorkflowYAML(t, ".github/workflows/codeql.yml", &workflow)
	if workflow.Name != "CodeQL" {
		t.Fatal("CodeQL must have the documented workflow name")
	}
	languages := workflow.Jobs["analyze"]
	modes := map[string]string{}
	for _, entry := range languages.Strategy.Matrix.Include {
		modes[entry.Language] = entry.BuildMode
	}
	if len(languages.Strategy.Matrix.Include) != 3 || languages.Strategy.FailFast ||
		!reflect.DeepEqual(modes, map[string]string{"actions": "none", "go": "manual", "javascript-typescript": "none"}) {
		t.Fatalf("all three independent language analyses are required: %v", modes)
	}
	if languages.Name != "Analyze (${{ matrix.language }})" {
		t.Fatal("language job names must match the aggregate gate")
	}
	var initialized, built, analyzed bool
	matrixIdentity := "${{ matrix.language == 'go' && '{}' || toJSON(matrix) }}"
	for _, step := range languages.Steps {
		switch step.Uses {
		case "github/codeql-action/init@v4":
			initialized = step.With["languages"] == "${{ matrix.language }}" && step.With["build-mode"] == "${{ matrix.build-mode }}" &&
				step.With["matrix"] == matrixIdentity
		case "github/codeql-action/analyze@v4":
			analyzed = step.With["category"] == "${{ matrix.language == 'go' && '.github/workflows/codeql.yml:analyze' || format('/language:{0}', matrix.language) }}" &&
				step.With["matrix"] == matrixIdentity
		}
		if step.Name == "Build plugin" {
			built = step.If == "matrix.language == 'go'" && strings.Contains(step.Run, "CGO_ENABLED=1 go build -trimpath -buildmode=c-shared")
		}
	}
	if !initialized || !built || !analyzed {
		t.Fatal("CodeQL v4 must retain native CGO extraction, the existing Go scan identity, and distinct language categories")
	}
	aggregate := workflow.Jobs["gate"]
	if aggregate.Name != "analyze" || aggregate.Needs != "analyze" || aggregate.If != "always()" || len(aggregate.Steps) != 1 ||
		!reflect.DeepEqual(aggregate.Permissions, map[string]string{"actions": "read"}) {
		t.Fatal("the existing analyze check must aggregate every language even after a failure")
	}
}

func TestCodeQLAggregateExecutionPolicy(t *testing.T) {
	var workflow workflowDefinition
	readWorkflowYAML(t, ".github/workflows/codeql.yml", &workflow)
	script, ok := workflow.Jobs["gate"].Steps[0].With["script"].(string)
	if !ok {
		t.Fatal("aggregate check script is missing")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("Node.js is required for workflow policy tests")
	}
	job := func(language string, attempt int, conclusion string) map[string]any {
		return map[string]any{"name": "Analyze (" + language + ")", "run_attempt": attempt, "status": "completed", "conclusion": conclusion}
	}
	passed := func() []map[string]any {
		return []map[string]any{job("actions", 1, "success"), job("go", 1, "success"), job("javascript-typescript", 1, "success")}
	}
	cases := []struct {
		name string
		jobs []map[string]any
		fail bool
	}{
		{"all languages passed", passed(), false},
		{"missing Actions analysis", passed()[1:], true},
		{"missing Go analysis", []map[string]any{job("actions", 1, "success"), job("javascript-typescript", 1, "success")}, true},
		{"missing JavaScript analysis", passed()[:2], true},
		{"skipped analysis", []map[string]any{job("actions", 1, "success"), job("go", 1, "skipped"), job("javascript-typescript", 1, "success")}, true},
		{"latest rerun failed", append(passed(), job("go", 2, "failure")), true},
		{"latest rerun repaired", []map[string]any{job("actions", 1, "success"), job("go", 1, "failure"), job("go", 2, "success"), job("javascript-typescript", 1, "success")}, false},
		{"duplicate latest execution", append(passed(), job("go", 1, "success")), true},
		{"future attempt cannot override current failure", append(passed(), job("go", 2, "failure"), job("go", 3, "success")), true},
	}
	program := `
import { readFileSync } from 'node:fs';
const { script, jobs } = JSON.parse(readFileSync(0, 'utf8'));
const failures = [];
const github = { rest: { actions: { listJobsForWorkflowRun: null } }, paginate: async () => jobs };
const context = { repo: { owner: 'fixture', repo: 'fixture' }, runId: 707 };
const core = { setFailed: message => failures.push(message) };
const AsyncFunction = Object.getPrototypeOf(async function () {}).constructor;
await new AsyncFunction('github', 'context', 'core', script)(github, context, core);
process.stdout.write(JSON.stringify(failures));
`
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			input, err := json.Marshal(map[string]any{"script": script, "jobs": tc.jobs})
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(node, "--input-type=module", "--eval", program)
			cmd.Env = append(os.Environ(), "GITHUB_RUN_ATTEMPT=2")
			cmd.Stdin = strings.NewReader(string(input))
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("aggregate policy execution failed: %v\n%s", err, output)
			}
			var failures []string
			if err := json.Unmarshal(output, &failures); err != nil {
				t.Fatal(err)
			}
			if (len(failures) > 0) != tc.fail {
				t.Fatalf("unexpected aggregate result: %v", failures)
			}
		})
	}
}

func readWorkflowYAML(t *testing.T, path string, target any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(raw, target); err != nil {
		t.Fatal(err)
	}
}

func TestRemoteDevelopmentWorkflow(t *testing.T) {
	var workflow workflowDefinition
	readWorkflowYAML(t, ".github/workflows/remote-dev.yml", &workflow)
	dispatch, _ := workflow.On["workflow_dispatch"].(map[string]any)
	inputs, _ := dispatch["inputs"].(map[string]any)
	if len(workflow.On) != 1 || len(inputs) != 3 {
		t.Fatal("remote development must accept only manual dispatch with its three task inputs")
	}
	runner, _ := inputs["runner"].(map[string]any)
	if runner["type"] != "choice" || runner["default"] != "codex" ||
		!reflect.DeepEqual(runner["options"], []any{"codex", "claude"}) {
		t.Fatalf("unexpected runner input: %v", runner)
	}
	for _, name := range []string{"plan", "resume-run-id"} {
		input, _ := inputs[name].(map[string]any)
		if input["type"] != "string" || input["required"] == true {
			t.Fatalf("%s must be an optional string input", name)
		}
	}

	job := workflow.Jobs["run"]
	if len(workflow.Jobs) != 1 || len(job.Steps) != 0 ||
		job.Uses != "markhuangai/agent-remote-dev/.github/workflows/remote-dev.yml@3930ee1ed5704803b33ab63b781ff90bcf1810a1" {
		t.Fatal("remote development must call the pinned reusable workflow directly")
	}
	if !reflect.DeepEqual(workflow.Permissions, map[string]string{"contents": "read", "actions": "write"}) || len(job.Permissions) != 0 {
		t.Fatalf("unexpected remote development permissions: %v", workflow.Permissions)
	}
	if !reflect.DeepEqual(job.With, map[string]any{
		"runner":          "${{ inputs.runner }}",
		"plan":            "${{ inputs.plan }}",
		"resume-run-id":   "${{ inputs.resume-run-id }}",
		"runs-on":         `["ubuntu-latest"]`,
		"timeout-minutes": 360,
	}) {
		t.Fatalf("unexpected reusable workflow inputs: %v", job.With)
	}
	if !reflect.DeepEqual(job.Secrets, map[string]string{
		"codex-config":    "${{ secrets.CODEX_CONFIG_TOML }}",
		"codex-api-key":   "${{ secrets.CODEX_API_KEY }}",
		"claude-settings": "${{ secrets.CLAUDE_SETTINGS_JSON }}",
		"claude-api-key":  "${{ secrets.ANTHROPIC_API_KEY }}",
		"github-token":    "${{ secrets.REMOTE_DEV_PAT }}",
	}) {
		t.Fatal("remote development must forward only the named runner and GitHub secrets")
	}
}

func TestRemoteDevelopmentProjectConfiguration(t *testing.T) {
	type skillSource struct {
		Repository string
		Ref        string
		Names      []string
	}
	var config struct {
		AllowedActors []string `yaml:"allowed-actors"`
		Skills        []skillSource
		AutoContinue  *bool `yaml:"auto-continue"`
	}
	readWorkflowYAML(t, ".remote-dev.yml", &config)
	if !reflect.DeepEqual(config.AllowedActors, []string{"Z-M-Huang"}) || config.AutoContinue == nil || *config.AutoContinue {
		t.Fatal("remote development must admit only Z-M-Huang and require manual continuation")
	}
	if !reflect.DeepEqual(config.Skills, []skillSource{{
		Repository: "markhuangai/agent-remote-dev-skills",
		Ref:        "21591711c35d84ef7e4d67afe30828265574e4e4",
		Names:      []string{"sdlc-plan", "sdlc-plan-implementation", "plan-audit", "pr-review-loop"},
	}}) {
		t.Fatalf("unexpected remote development skills: %v", config.Skills)
	}
}

func TestWorkflowPinsMinimumCPAIntegration(t *testing.T) {
	raw, err := os.ReadFile(".github/workflows/test.yml")
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(raw)
	for _, required := range []string{
		"repository: router-for-me/CLIProxyAPI",
		"ref: 1c0d1cd5fea1cb2aeda5a06358bf74ae9277a3cd",
		"path: .cpa-source",
		"ref: 5fc1bdc70047df08950ac3855b1af2fb69ea1357",
		"path: .router-v071",
		`CPA_SOURCE: ${{ github.workspace }}/.cpa-source`,
		`MODEL_ROUTER_V071_SOURCE: ${{ github.workspace }}/.router-v071`,
		`MODEL_ROUTER_RELEASE_BIN: ${{ runner.temp }}/model-router-v071.so`,
		"run: go test -tags=integration ./... -count=1",
	} {
		if !strings.Contains(workflow, required) {
			t.Errorf("test workflow is missing %q", required)
		}
	}
}

func TestReleaseWorkflowCoversAllStorePlatforms(t *testing.T) {
	releaseScriptRaw, err := os.ReadFile(".github/xgo/release.sh")
	if err != nil {
		t.Fatal(err)
	}
	releaseScript := string(releaseScriptRaw)
	for _, required := range []string{
		"TARGETS=linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64",
		`"windows|arm64|$dist_dir/raw/$plugin_id-windows-*-arm64.dll|dll"`,
		`"${plugin_id}_${version}_windows_arm64.zip"`,
		`[[ "${#archives[@]}" -ne 6 ]]`,
	} {
		if !strings.Contains(releaseScript, required) {
			t.Errorf("release script is missing %q", required)
		}
	}
}

func TestReleaseCandidatePromotion(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("release jobs use Linux tools")
	}
	run := func(ok bool, args ...string) {
		t.Helper()
		out, err := exec.Command("bash", append([]string{".github/xgo/prepare-release.sh"}, args...)...).CombinedOutput()
		if (err == nil) != ok {
			t.Fatalf("prepare %v: %v %s", args, err, out)
		}
	}
	for _, tag := range []string{"v0.8.0", "v0.8.0-beta.1", "v0.8.0-rc.0", "v0.8.0-rc.01", "v0.8.0-rc.1+dev"} {
		run(false, tag)
	}
	const rc = "v0.8.0-rc.2"
	run(true, rc)
	dir := t.TempDir()
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	var source, stable strings.Builder
	for _, platform := range []string{"darwin", "linux", "windows"} {
		for _, arch := range []string{"amd64", "arm64"} {
			var buf bytes.Buffer
			z := zip.NewWriter(&buf)
			extension := map[string]string{"darwin": "dylib", "linux": "so", "windows": "dll"}[platform]
			entry, err := z.Create("model-router." + extension)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fmt.Fprint(entry, platform, arch); err != nil {
				t.Fatal(err)
			}
			if err := z.Close(); err != nil {
				t.Fatal(err)
			}
			name := "model-router_0.8.0-rc.2_" + platform + "_" + arch + ".zip"
			write(name, buf.Bytes())
			sum := sha256.Sum256(buf.Bytes())
			fmt.Fprintf(&source, "%x  %s\n", sum, name)
			fmt.Fprintf(&stable, "%x  %s\n", sum, strings.Replace(name, "-rc.2", "", 1))
		}
	}
	write("checksums.txt", []byte(source.String()))
	missing := filepath.Join(dir, "model-router_0.8.0-rc.2_linux_arm64.zip")
	if err := os.Rename(missing, missing+".bak"); err != nil {
		t.Fatal(err)
	}
	run(false, rc, dir, "promote")
	if err := os.Rename(missing+".bak", missing); err != nil {
		t.Fatal(err)
	}
	write("checksums.txt", []byte(source.String()[1:]))
	run(false, rc, dir, "promote")
	write("checksums.txt", []byte(source.String()))
	run(true, rc, dir)
	run(true, rc, dir, "promote")
	got, err := os.ReadFile(filepath.Join(dir, "checksums.txt"))
	if err != nil || string(got) != stable.String() {
		t.Fatalf("promotion changed archive digests or names: %v %s", err, got)
	}
}

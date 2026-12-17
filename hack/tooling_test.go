// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Run the real Taskfile with external services replaced, so argument forwarding,
// phase ordering, and cleanup are checked without touching a Kubernetes cluster.
type taskFixture struct {
	root, task, bin, log string
}

func newTaskFixture(t *testing.T) taskFixture {
	t.Helper()

	root, err := filepath.Abs("..")
	require.NoError(t, err)
	task, err := exec.LookPath("task")
	require.NoError(t, err, "run tooling tests in the Devbox environment")
	bin := t.TempDir()
	f := taskFixture{root: root, task: task, bin: bin, log: filepath.Join(bin, "calls")}
	stub := `#!/usr/bin/env bash
set -euo pipefail
tool=${0##*/}
{
  printf '%s' "$tool"
  for arg in "$@"; do printf '\t%s' "$arg"; done
  printf '\n'
} >> "$TASK_TEST_LOG"
if [[ "$tool:${1:-}" == ko:build ]]; then printf '%s' "${LD_FLAGS:-}" > "$TASK_TEST_LOG.ldflags"; fi
case "$tool:${1:-}" in
  go:env) printf 'arm64\n' ;;
  go:tool)
    if [[ "${2:-}" == ginkgo && "${3:-}" != version && "${FAIL_TESTS:-}" == true ]]; then exit 7; fi ;;
  kind:get) printf '%s' "${EXISTING_CLUSTERS:-}" ;;
  kind:create) if [[ "${FAIL_CREATE:-}" == true ]]; then exit 8; fi ;;
  helm:upgrade) if [[ "${FAIL_INSTALL:-}" == true ]]; then exit 9; fi ;;
esac
`
	for _, tool := range []string{"go", "kind", "helm", "kubectl", "ko", "docker", "podman", "sudo"} {
		require.NoError(t, os.WriteFile(filepath.Join(bin, tool), []byte(stub), 0o700))
	}

	return f
}

func (f taskFixture) run(t *testing.T, env []string, args ...string) (string, error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, f.task, args...)
	cmd.Dir = f.root
	cmd.Env = append(os.Environ(), "PATH="+f.bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TASK_TEST_LOG="+f.log)
	cmd.Env = append(cmd.Env, env...)
	output, err := cmd.CombinedOutput()

	return string(output), err
}

func (f taskFixture) calls(t *testing.T, tool string) [][]string {
	t.Helper()

	data, err := os.ReadFile(f.log)
	require.NoError(t, err)
	var calls [][]string
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		args := strings.Split(line, "\t")
		if args[0] == tool {
			calls = append(calls, args[1:])
		}
	}

	return calls
}

func TestTaskE2EPhases(t *testing.T) {
	for _, phase := range []string{"all", "parallel", "config", "invalid"} {
		t.Run(phase, func(t *testing.T) {
			f := newTaskFixture(t)
			output, err := f.run(t, nil, "e2e:exec", "E2E_PHASE="+phase, "E2E_PROCS=3", "FILTER=&& !skip && namespace", "--", "--seed=12345")
			if phase == "invalid" {
				require.Error(t, err)
				require.Contains(t, output, "E2E_PHASE must be all, parallel or config")
			} else {
				require.NoError(t, err, output)
			}
			var runs [][]string
			for _, args := range f.calls(t, "go") {
				if len(args) > 1 && args[0] == "tool" && args[1] == "ginkgo" {
					runs = append(runs, args)
				}
			}
			if phase == "invalid" {
				require.Empty(t, runs)
				return
			}
			expected := []string{phase}
			if phase == "all" {
				expected = []string{"parallel", "config"}
			}
			require.Len(t, runs, len(expected))
			for i, name := range expected {
				require.Contains(t, runs[i], "--seed=12345", "selection arguments must reach each phase")
				if name == "parallel" {
					require.Contains(t, runs[i], "--procs=3")
					require.Contains(t, runs[i], "--label-filter=!config && !skip && namespace")
				} else {
					require.NotContains(t, runs[i], "--procs=3")
					require.NotContains(t, runs[i], "-p")
					require.Contains(t, runs[i], "--label-filter=config && !skip && namespace")
				}
			}
		})
	}
}

func TestTaskE2ECleanup(t *testing.T) {
	for _, failure := range []string{"", "FAIL_CREATE=true", "FAIL_INSTALL=true", "FAIL_TESTS=true"} {
		t.Run(failure, func(t *testing.T) {
			f := newTaskFixture(t)
			env := []string{"E2E_PHASE=parallel", "KUBECONFIG=" + filepath.Join(f.bin, "original-kubeconfig")}
			if failure != "" {
				env = append(env, failure)
			}
			output, err := f.run(t, env, "e2e", "CLUSTER_NAME=task-test", "VERSION=task-test", "CAPSULE_IMG=localhost:5000/custom/capsule")
			if failure == "" {
				require.NoError(t, err, output)
			} else {
				require.Error(t, err, "setup and test failures must remain failures")
			}
			calls := f.calls(t, "kind")
			require.Contains(t, calls, []string{"delete", "cluster", "--name", "task-test"}, output)
			if failure != "" {
				require.Contains(t, calls, []string{"export", "logs", "--name", "task-test", "dist/e2e/kind"})
			}
			if failure == "" || failure == "FAIL_TESTS=true" {
				require.Contains(t, calls, []string{"load", "docker-image", "localhost:5000/custom/capsule:task-test", "--name", "task-test"})
				var upgrade []string
				for _, args := range f.calls(t, "helm") {
					if len(args) > 0 && args[0] == "upgrade" {
						upgrade = args
					}
				}
				require.Contains(t, upgrade, "manager.image.registry=localhost:5000")
				require.Contains(t, upgrade, "manager.image.repository=custom/capsule")
				require.Contains(t, upgrade, "manager.image.tag=task-test")
			}
		})
	}
}

func TestTaskE2EPreservesExistingCluster(t *testing.T) {
	f := newTaskFixture(t)
	output, err := f.run(t, []string{"EXISTING_CLUSTERS=task-test\n"}, "e2e", "CLUSTER_NAME=task-test")
	require.Error(t, err)
	require.Contains(t, output, "Cluster task-test already exists")
	require.Equal(t, [][]string{{"get", "clusters"}}, f.calls(t, "kind"), "an existing cluster must never be removed")
}

func TestTaskOpenShiftSetup(t *testing.T) {
	for version, tag := range map[string]string{
		"4.21": "4.21.0_g29f429c21_4.21.0_okd_scos.ec.15",
		"4.22": "4.22.0_202612010625_ge84984c70_4.22.0_okd_scos.ec.16",
		"5.0":  "5.0.0_202610291612.p0_g0f0de241c_5.0.0_okd_scos.7",
	} {
		t.Run(version, func(t *testing.T) {
			f := newTaskFixture(t)
			output, err := f.run(t, nil, "e2e:build-openshift", "MICROSHIFT_VERSION="+version, "MICROSHIFT_CLIENT_KUBECONFIG="+filepath.Join(f.bin, "microshift.kubeconfig"))
			require.NoError(t, err, output)
			calls := f.calls(t, "sudo")
			require.Len(t, calls, 3, "only installation, copying the admin kubeconfig, and loading CRI-O storage require root")
			require.Equal(t, "env", calls[0][0])
			require.Contains(t, calls[0][1], "PATH=")
			require.Equal(t, []string{"./hack/microshift/install.sh", tag, "4.22.0_202612010625_ge84984c70_4.22.0_okd_scos.ec.16"}, calls[0][2:])
			require.Equal(t, []string{"cat", "/var/lib/microshift/resources/kubeadmin/kubeconfig"}, calls[1])
			require.Equal(t, []string{"podman", "load"}, calls[2])
			info, err := os.Stat(filepath.Join(f.bin, "microshift.kubeconfig"))
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		})
	}
}

func TestTaskLocalImageDoesNotPublish(t *testing.T) {
	f := newTaskFixture(t)
	output, err := f.run(t, nil, "image:build", "CAPSULE_IMG=localhost:5000/custom/capsule", "VERSION=task-test", "KO_PLATFORM=linux/arm64")
	require.NoError(t, err, output)
	calls := f.calls(t, "ko")
	require.Len(t, calls, 1)
	require.Contains(t, calls[0], "./cmd/controller")
	require.Contains(t, calls[0], "--local")
	require.Contains(t, calls[0], "--push=false")
	require.Contains(t, calls[0], "--platform=linux/arm64")
	require.Contains(t, calls[0], "--tags=latest,task-test")
	metadata, err := os.ReadFile(f.log + ".ldflags")
	require.NoError(t, err)
	require.Contains(t, string(metadata), "-X github.com/projectcapsule/capsule/internal/version.Version=task-test")
	require.Contains(t, string(metadata), "-X github.com/projectcapsule/capsule/internal/version.GitCommit=")
}

func TestTaskImagePushRetainsMetadata(t *testing.T) {
	f := newTaskFixture(t)
	output, err := f.run(t, nil, "image:push", "VERSION=task-test")
	require.NoError(t, err, output)
	calls := f.calls(t, "ko")
	require.Len(t, calls, 1)
	require.Contains(t, calls[0], "--push=true")
	require.Contains(t, calls[0], "--platform=linux/amd64,linux/arm64")
	metadata, err := os.ReadFile(f.log + ".ldflags")
	require.NoError(t, err)
	require.Contains(t, string(metadata), "-X github.com/projectcapsule/capsule/internal/version.Version=task-test")
	require.Contains(t, string(metadata), "-X github.com/projectcapsule/capsule/internal/version.GitCommit=")
}

func TestTaskTracingKeepsInstrumentedImage(t *testing.T) {
	f := newTaskFixture(t)
	output, err := f.run(t, nil, "trace:e2e", "CAPSULE_IMG=localhost:5000/custom/capsule", "VERSION=task-test", "E2E_PHASE=parallel")
	require.NoError(t, err, output)
	// A normal e2e install would rebuild and overwrite the tracing tag.
	require.Len(t, f.calls(t, "ko"), 1)
	require.Contains(t, f.calls(t, "kind"), []string{"load", "docker-image", "localhost:5000/custom/capsule:tracing", "--name", "capsule-tracing"})
	require.Contains(t, f.calls(t, "kind"), []string{"delete", "cluster", "--name", "capsule-tracing"})
	var upgrade []string
	for _, args := range f.calls(t, "helm") {
		if len(args) > 0 && args[0] == "upgrade" {
			upgrade = args
		}
	}
	require.Contains(t, upgrade, "charts/capsule/ci/tracing.yaml")
}

func TestTaskBenchmarkArguments(t *testing.T) {
	f := newTaskFixture(t)
	output, err := f.run(t, nil, "bench:controllers", "BENCH_TIME=1x", "BENCH_COUNT=1", "BENCH_FILTER=^BenchmarkControllerTest$", "--", "-race")
	require.NoError(t, err, output)
	var benchmark []string
	for _, args := range f.calls(t, "go") {
		if len(args) > 0 && args[0] == "test" {
			benchmark = args
		}
	}
	require.Contains(t, benchmark, "1x", "CI fixture checks must not run full-duration benchmarks")
	require.Contains(t, benchmark, "1")
	require.Contains(t, benchmark, "^BenchmarkControllerTest$")
	require.Contains(t, benchmark, "-race")
}

func TestTaskImageExportRejectsDockerLoadingMode(t *testing.T) {
	f := newTaskFixture(t)
	destination := filepath.Join(f.bin, "export")
	output, err := f.run(t, nil, "image:export", "KO_DOCKER_REPO=ko.local/capsule", "EXPORT_DIR="+destination)
	require.Error(t, err)
	require.Contains(t, output, "ko.local loads Docker images")
	require.NoDirExists(t, destination)
}

func TestTaskEnterpriseDryRunDoesNotPublish(t *testing.T) {
	for _, channel := range []string{"enterprise", "prereleases"} {
		t.Run(channel, func(t *testing.T) {
			f := newTaskFixture(t)
			output, err := f.run(t, nil, "enterprise:release", "CHANNEL="+channel, "ENTERPRISE_VERSION=v0.16.0-ee", "DRY_RUN=true")
			require.NoError(t, err, output)
			require.Contains(t, output, "CAPSULE_IMG=registry.projectcapsule.dev/"+channel+"/capsule")
			require.Contains(t, output, "VERSION=v0.16.0-ee")
			require.NotContains(t, output, "vv0.16.0-ee")
			require.Empty(t, f.calls(t, "ko"))
			require.Empty(t, f.calls(t, "helm"))
		})
	}
}

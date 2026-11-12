/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package utils

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2" //nolint:staticcheck
)

// Run executes a test command from the repository root and returns combined output.
func Run(cmd *exec.Cmd) (string, error) {
	dir, err := GetProjectDir()
	if err != nil {
		return "", err
	}
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GO111MODULE=on")
	command := strings.Join(cmd.Args, " ")
	_, _ = fmt.Fprintf(GinkgoWriter, "running: %q\n", command)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return string(output), fmt.Errorf("%q failed with output %q: %w", command, string(output), err)
	}
	return string(output), nil
}

// LoadImageToKindClusterWithName loads the controller image into the declared
// disposable cluster. Both values are fixed by the E2E harness, not user input.
func LoadImageToKindClusterWithName(name string) error {
	cluster := os.Getenv("KIND_CLUSTER")
	if cluster == "" {
		ctxOut, err := Run(exec.Command("kubectl", "config", "current-context"))
		if err == nil {
			currentCtx := strings.TrimSpace(ctxOut)
			if k3dCluster, ok := strings.CutPrefix(currentCtx, "k3d-"); ok && k3dCluster != "" {
				// #nosec G204,G702 -- arguments are bounded to fixed E2E harness values.
				_, err := Run(exec.Command("k3d", "image", "import", name, "-c", k3dCluster))
				return err
			}
		}
		return fmt.Errorf("KIND_CLUSTER must identify the disposable test cluster")
	}
	// #nosec G204,G702 -- arguments are bounded to fixed E2E harness values.
	_, err := Run(exec.Command("kind", "load", "docker-image", name, "--name", cluster))
	return err
}

// GetProjectDir returns the repository root from any package beneath test/.
func GetProjectDir() (string, error) {
	workingDirectory, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("get working directory: %w", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(workingDirectory, "PROJECT")); err == nil {
			return workingDirectory, nil
		}
		parent := filepath.Dir(workingDirectory)
		if parent == workingDirectory {
			return "", fmt.Errorf("repository root not found from %s", workingDirectory)
		}
		workingDirectory = parent
	}
}

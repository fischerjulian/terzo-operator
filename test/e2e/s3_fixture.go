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

package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/fischerjulian/terzo-operator/test/utils"
)

const (
	e2eS3Image       = "terzo-e2e-s3:local"
	e2eS3ServiceName = "e2e-s3"
	e2eS3Endpoint    = "http://e2e-s3.default.svc.cluster.local:9000"
)

// buildAndDeployHermeticS3 builds the zero-dependency in-memory S3 server as a
// static FROM scratch image, loads it into the Kind cluster, and deploys it as
// Service e2e-s3.default.svc.cluster.local:9000.
func buildAndDeployHermeticS3(tempDir string) error {
	projectDir, err := utils.GetProjectDir()
	if err != nil {
		return err
	}
	buildDir := filepath.Join(tempDir, "s3build")
	if err := os.MkdirAll(buildDir, 0o700); err != nil {
		return err
	}
	binPath := filepath.Join(buildDir, "s3server")
	goArch := runtime.GOARCH
	// #nosec G204 -- fixed E2E build path.
	buildCmd := exec.Command("go", "build", "-trimpath", "-o", binPath, "./test/e2e/s3server")
	buildCmd.Dir = projectDir
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+goArch)
	if out, err := buildCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build hermetic e2e s3 server: %s: %w", string(out), err)
	}

	dockerfile := "FROM scratch\nCOPY s3server /s3server\nUSER 65532:65532\nEXPOSE 9000\nENTRYPOINT [\"/s3server\"]\n"
	if err := os.WriteFile(filepath.Join(buildDir, "Dockerfile"), []byte(dockerfile), 0o600); err != nil {
		return err
	}
	// #nosec G204 -- fixed E2E image tag and TempDir.
	dockerCmd := exec.Command("docker", "build", "-t", e2eS3Image, buildDir)
	if out, err := dockerCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("docker build %s: %s: %w", e2eS3Image, string(out), err)
	}
	if err := utils.LoadImageToKindClusterWithName(e2eS3Image); err != nil {
		return fmt.Errorf("load %s into Kind: %w", e2eS3Image, err)
	}

	manifest := fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %s
  namespace: default
spec:
  replicas: 1
  selector:
    matchLabels:
      app: %s
  template:
    metadata:
      labels:
        app: %s
    spec:
      automountServiceAccountToken: false
      nodeSelector:
        node-role.kubernetes.io/control-plane: ""
      tolerations:
        - key: node-role.kubernetes.io/control-plane
          operator: Exists
          effect: NoSchedule
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        runAsGroup: 65532
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: s3
          image: %s
          imagePullPolicy: IfNotPresent
          ports:
            - containerPort: 9000
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: ["ALL"]
          readinessProbe:
            httpGet:
              path: /healthz
              port: 9000
            initialDelaySeconds: 1
            periodSeconds: 2
---
apiVersion: v1
kind: Service
metadata:
  name: %s
  namespace: default
spec:
  selector:
    app: %s
  ports:
    - name: http
      port: 9000
      targetPort: 9000
`, e2eS3ServiceName, e2eS3ServiceName, e2eS3ServiceName, e2eS3Image, e2eS3ServiceName, e2eS3ServiceName)

	manifestPath := filepath.Join(tempDir, "e2e-s3.yaml")
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o600); err != nil {
		return err
	}
	// #nosec G204 -- manifestPath in Ginkgo TempDir.
	_, err = utils.Run(exec.Command("kubectl", "apply", "-f", manifestPath))
	return err
}

func deleteHermeticS3() {
	_, _ = utils.Run(exec.Command("kubectl", "delete", "deployment", e2eS3ServiceName, "--ignore-not-found=true"))
	_, _ = utils.Run(exec.Command("kubectl", "delete", "service", e2eS3ServiceName, "--ignore-not-found=true"))
}

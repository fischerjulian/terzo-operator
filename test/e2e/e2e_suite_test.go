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
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/fischerjulian/terzo-operator/test/utils"
)

const (
	projectImage        = "terzo-operator:e2e"
	defaultOperandImage = "ghcr.io/fischerjulian/terzo:latest"
	operandUpgradeImage = "ghcr.io/fischerjulian/terzo:upgrade-e2e"
)

var operandImage = func() string {
	if img := os.Getenv("TERZO_IMAGE"); img != "" {
		return img
	}
	return defaultOperandImage
}()

func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Terzo Operator E2E Suite")
}

var _ = BeforeSuite(func() {
	if os.Getenv("TERZO_E2E_SELF_MANAGED_CLUSTERS") == "1" {
		return
	}
	By("building the current controller image")
	_, err := utils.Run(exec.Command("make", "docker-build", fmt.Sprintf("IMG=%s", projectImage)))
	Expect(err).NotTo(HaveOccurred())

	By("loading the controller image into the declared Kind cluster")
	Expect(utils.LoadImageToKindClusterWithName(projectImage)).To(Succeed())

	By("loading the Terzo operand image into the declared Kind cluster")
	Expect(utils.LoadImageToKindClusterWithName(operandImage)).To(Succeed())

	By("tagging and loading the Terzo upgrade operand image into the declared Kind cluster")
	_, err = utils.Run(exec.Command("docker", "tag", operandImage, operandUpgradeImage))
	Expect(err).NotTo(HaveOccurred())
	Expect(utils.LoadImageToKindClusterWithName(operandUpgradeImage)).To(Succeed())
})

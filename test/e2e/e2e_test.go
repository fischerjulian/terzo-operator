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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/fischerjulian/terzo-operator/test/utils"
)

const namespace = "terzo-operator-system"

var _ = Describe("Primary kustomize install", Ordered, func() {
	var controllerPodName string

	BeforeAll(func() {
		By("deploying the controller manager from config/default")
		_, err := utils.Run(exec.Command("make", "deploy", fmt.Sprintf("IMG=%s", projectImage)))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("make", "undeploy", "ignore-not-found=true"))
	})

	AfterEach(func() {
		if !CurrentSpecReport().Failed() {
			return
		}
		for _, args := range [][]string{
			{"get", "pods", "-A", "-o", "wide"},
			{"get", "events", "-A", "--sort-by=.lastTimestamp"},
			{"logs", "-n", namespace, "deployment/terzo-operator-controller-manager"},
		} {
			output, _ := utils.Run(exec.Command("kubectl", args...))
			_, _ = fmt.Fprintf(GinkgoWriter, "kubectl %v:\n%s\n", args, output)
		}
	})

	SetDefaultEventuallyTimeout(3 * time.Minute)
	SetDefaultEventuallyPollingInterval(time.Second)

	It("starts one ready controller manager", func() {
		Eventually(func(g Gomega) {
			output, err := utils.Run(exec.Command(
				"kubectl", "get", "pods", "-n", namespace,
				"-l", "control-plane=controller-manager",
				"-o", "jsonpath={.items[0].metadata.name}",
			))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(output).NotTo(BeEmpty())
			controllerPodName = output
			ready, err := utils.Run(exec.Command(
				"kubectl", "get", "pod", controllerPodName, "-n", namespace,
				"-o", "jsonpath={.status.containerStatuses[0].ready}",
			))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(ready).To(Equal("true"))
		}).Should(Succeed())
	})

	It("surfaces a missing Secret as Degraded without creating an operand", func() {
		manifest := `apiVersion: database.terzo.io/v1alpha1
kind: Terzo
metadata:
  name: blocked
  namespace: default
spec:
  image: invalid.example/terzo:v0
  usersSecretName: absent-users
`
		path := filepath.Join(GinkgoT().TempDir(), "blocked.yaml")
		Expect(os.WriteFile(path, []byte(manifest), 0o600)).To(Succeed())
		_, err := utils.Run(exec.Command("kubectl", "apply", "-f", path))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			phase, err := utils.Run(exec.Command("kubectl", "get", "terzo", "blocked", "-o", "jsonpath={.status.phase}"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(phase).To(Equal("Degraded"))
			_, err = utils.Run(exec.Command("kubectl", "get", "statefulset", "blocked"))
			g.Expect(err).To(HaveOccurred())
		}).Should(Succeed())

		_, _ = utils.Run(exec.Command("kubectl", "delete", "-f", path, "--ignore-not-found=true"))
	})
})

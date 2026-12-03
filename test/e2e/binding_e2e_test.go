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
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/fischerjulian/terzo-operator/test/utils"
)

const (
	bindClusterName  = "terzo-bind-e2e"
	bindInstanceName = "bind-db"
	bindDBName       = "BINDDB"
)

type singleNodeKindEnv struct {
	tempDir   string
	kubeCfg   string
	caCertPEM []byte
	certPath  string
	keyPath   string
	usersPath string
	terzoRef  string
}

func bootstrapSingleNodeKindWithOperator(clusterName, kubeFile string) singleNodeKindEnv {
	projectDir, err := utils.GetProjectDir()
	Expect(err).NotTo(HaveOccurred())
	tempDir := GinkgoT().TempDir()
	kubeCfg := filepath.Join(tempDir, kubeFile)

	pinRaw, err := os.ReadFile(filepath.Join(projectDir, "dist", "image-pin.terzo-operator.txt"))
	Expect(err).NotTo(HaveOccurred())
	pinLines := strings.Split(strings.TrimSpace(string(pinRaw)), "\n")
	Expect(pinLines).NotTo(BeEmpty())
	opRef := strings.TrimSpace(pinLines[0])
	_, opDigest, _ := strings.Cut(opRef, "@")

	terzoDigOut, err := utils.Run(exec.Command(
		"docker", "image", "inspect", operandImage, "--format", "{{.Id}}",
	))
	Expect(err).NotTo(HaveOccurred())
	terzoDig := strings.TrimSpace(terzoDigOut)
	terzoRef := "ghcr.io/fischerjulian/terzo@" + terzoDig

	_, certPath, keyPath, caCertPEM := writeClusterMTLSBundle(tempDir)
	usersPath := generateUsersFileWithOperand(tempDir, operandImage, haFlightUser, haFlightPass)

	createDrillCluster(clusterName, kubeCfg, opRef, opDigest, terzoRef, terzoDig)

	_, err = utils.Run(exec.Command(
		"kubectl", "--kubeconfig", kubeCfg, "apply", "-f", filepath.Join(projectDir, "dist", "install.yaml"),
	))
	Expect(err).NotTo(HaveOccurred())
	_, err = utils.Run(exec.Command(
		"kubectl", "--kubeconfig", kubeCfg, "-n", "terzo-operator-system",
		"rollout", "status", "deployment/terzo-operator-controller-manager", "--timeout=180s",
	))
	Expect(err).NotTo(HaveOccurred())

	return singleNodeKindEnv{
		tempDir:   tempDir,
		kubeCfg:   kubeCfg,
		caCertPEM: caCertPEM,
		certPath:  certPath,
		keyPath:   keyPath,
		usersPath: usersPath,
		terzoRef:  terzoRef,
	}
}

var _ = Describe("UC-CSB & UC-DSB Live Service Binding", Ordered, func() {
	var env singleNodeKindEnv

	BeforeAll(func() {
		env = bootstrapSingleNodeKindWithOperator(bindClusterName, "kube-bind.yaml")
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kind", "delete", "cluster", "--name", bindClusterName))
	})

	It("proves least-privilege, rotation, credential-reference, instant revocation & zero-restart isolation", func() {
		kubeCfg := env.kubeCfg
		tempDir := env.tempDir
		caCertPEM := env.caCertPEM
		certPath := env.certPath
		keyPath := env.keyPath
		usersPath := env.usersPath
		terzoRef := env.terzoRef

		By("provisioning TLS-secured Terzo instance bind-db and seeding BINDDB as admin")
		_, err := utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeCfg, "create", "secret", "tls", "bind-tls",
			"--cert="+certPath, "--key="+keyPath,
		))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeCfg, "create", "secret", "generic", "bind-admin-users",
			"--from-file=users.txt="+usersPath,
		))
		Expect(err).NotTo(HaveOccurred())

		instYAML := fmt.Sprintf(`apiVersion: database.terzo.io/v1alpha1
kind: Terzo
metadata:
  name: %s
  namespace: default
spec:
  image: %s
  imagePullPolicy: IfNotPresent
  usersSecretName: bind-admin-users
  tlsSecretName: bind-tls
  storage:
    size: 1Gi
`, bindInstanceName, terzoRef)
		applyYAMLWithKubeconfig(kubeCfg, tempDir, "bind-inst.yaml", instYAML)
		Eventually(func(g Gomega) {
			g.Expect(kctlJSONPath(kubeCfg, "default", "terzo", bindInstanceName, "{.status.phase}")).To(Equal("Ready"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		podUIDInitial := kctlJSONPath(kubeCfg, "default", "pod", bindInstanceName+"-0", "{.metadata.uid}")
		Expect(podUIDInitial).NotTo(BeEmpty())

		pf, err := startServicePortForwardWithKubeconfig(kubeCfg, bindInstanceName)
		Expect(err).NotTo(HaveOccurred())
		defer pf.Stop()

		adminClient, err := dialFlightSQL(pf.addr, caCertPEM, bindInstanceName+".default.svc")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = adminClient.Close() }()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		adminTok, _, err := adminClient.Handshake(ctx, haFlightUser, haFlightPass)
		Expect(err).NotTo(HaveOccurred())
		_, err = adminClient.Execute(ctx, adminTok, "", 0, "create database "+strings.ToLower(bindDBName))
		Expect(err).NotTo(HaveOccurred())
		_, err = adminClient.Execute(ctx, adminTok, bindDBName, 0, "let AdminSeed = 100")
		Expect(err).NotTo(HaveOccurred())
		cancel()

		By("creating two distinct credential bindings (read-write app-writer & read-only app-reader)")
		bindingsYAML := fmt.Sprintf(`apiVersion: database.terzo.io/v1alpha1
kind: TerzoBinding
metadata:
  name: app-writer
  namespace: default
spec:
  instanceName: %s
  role: read-write
  database: %s
---
apiVersion: database.terzo.io/v1alpha1
kind: TerzoBinding
metadata:
  name: app-reader
  namespace: default
spec:
  instanceName: %s
  role: read-only
  database: %s
`, bindInstanceName, strings.ToLower(bindDBName), bindInstanceName, strings.ToLower(bindDBName))
		applyYAMLWithKubeconfig(kubeCfg, tempDir, "bindings.yaml", bindingsYAML)

		for _, bName := range []string{"app-writer", "app-reader"} {
			Eventually(func(g Gomega) {
				g.Expect(kctlJSONPath(kubeCfg, "default", "terzobinding", bName, "{.status.phase}")).To(Equal("Ready"))
				g.Expect(kctlJSONPath(kubeCfg, "default", "terzobinding", bName, "{.status.backendGranted}")).To(Equal("true"))
				g.Expect(kctlJSONPath(kubeCfg, "default", "terzobinding", bName, "{.status.published}")).To(Equal("true"))
				g.Expect(kctlJSONPath(kubeCfg, "default", "terzobinding", bName,
					"{.status.binding.name}")).To(Equal(bName + "-binding"))
			}, 2*time.Minute, 2*time.Second).Should(Succeed())
		}

		writerUser := decodeDefaultSecretKey(kubeCfg, "app-writer-binding", "username")
		writerPwV1 := decodeDefaultSecretKey(kubeCfg, "app-writer-binding", "password")
		writerCA := []byte(decodeDefaultSecretKey(kubeCfg, "app-writer-binding", "ca.crt"))
		readerUser := decodeDefaultSecretKey(kubeCfg, "app-reader-binding", "username")
		readerPw := decodeDefaultSecretKey(kubeCfg, "app-reader-binding", "password")
		Expect(writerUser).NotTo(Equal(readerUser))
		Expect(writerPwV1).NotTo(Equal(readerPw))
		Expect(writerCA).NotTo(BeEmpty())

		By("proving live Flight SQL TLS least-privilege: app-writer writes, app-reader reads & write is rejected")
		writerClient, err := dialFlightSQL(pf.addr, writerCA, bindInstanceName+".default.svc")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = writerClient.Close() }()
		wCtx, wCancel := context.WithTimeout(context.Background(), 20*time.Second)
		writerTokV1, _, err := writerClient.Handshake(wCtx, writerUser, writerPwV1)
		Expect(err).NotTo(HaveOccurred())
		_, err = writerClient.Execute(wCtx, writerTokV1, bindDBName, 0, "let BoundSentinel = 12345")
		Expect(err).NotTo(HaveOccurred())
		wCancel()

		readerClient, err := dialFlightSQL(pf.addr, writerCA, bindInstanceName+".default.svc")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = readerClient.Close() }()
		rCtx, rCancel := context.WithTimeout(context.Background(), 20*time.Second)
		readerTok, _, err := readerClient.Handshake(rCtx, readerUser, readerPw)
		Expect(err).NotTo(HaveOccurred())
		res, err := readerClient.Execute(rCtx, readerTok, bindDBName, 0, "query BoundSentinel")
		Expect(err).NotTo(HaveOccurred())
		val, err := decodeScalarInt64(res)
		Expect(err).NotTo(HaveOccurred())
		Expect(val).To(Equal(int64(12345)))
		_, writeErr := readerClient.Execute(rCtx, readerTok, bindDBName, 0, "let IllegalWrite = 999")
		Expect(writeErr).To(HaveOccurred(), "read-only binding must be refused write access by Terzo")
		rCancel()
		_, _ = fmt.Fprintf(GinkgoWriter, "MEASURED_BINDING_LEAST_PRIVILEGE=PASS writer=%s reader=%s ro_write_rejected=true\n",
			writerUser, readerUser)

		By("rotating app-writer in-place (rotationGeneration=1) and proving old session+password rejected")
		_, err = utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeCfg, "patch", "terzobinding", "app-writer",
			"--type=merge", "-p", `{"spec":{"rotationGeneration":1}}`,
		))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(kctlJSONPath(kubeCfg, "default", "terzobinding", "app-writer",
				"{.status.observedRotationGeneration}")).To(Equal("1"))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		writerPwV2 := decodeDefaultSecretKey(kubeCfg, "app-writer-binding", "password")
		Expect(writerPwV2).NotTo(Equal(writerPwV1))

		// Old open session AND old password must fail immediately after rotation!
		rotCtx, rotCancel := context.WithTimeout(context.Background(), 20*time.Second)
		_, oldSessErr := writerClient.Execute(rotCtx, writerTokV1, bindDBName, 0, "query BoundSentinel")
		Expect(oldSessErr).To(HaveOccurred(), "pre-rotation open session must be invalidated immediately")
		_, _, oldPwErr := writerClient.Handshake(rotCtx, writerUser, writerPwV1)
		Expect(oldPwErr).To(HaveOccurred(), "pre-rotation password must be rejected")

		// New rotated password succeeds and writes RotatedMarker=777!
		writerTokV2, _, err := writerClient.Handshake(rotCtx, writerUser, writerPwV2)
		Expect(err).NotTo(HaveOccurred())
		_, err = writerClient.Execute(rotCtx, writerTokV2, bindDBName, 0, "let RotatedMarker = 777")
		Expect(err).NotTo(HaveOccurred())

		// Surviving reader's ORIGINAL open session still works uninterrupted!
		rotReadRes, err := readerClient.Execute(rotCtx, readerTok, bindDBName, 0, "query RotatedMarker")
		Expect(err).NotTo(HaveOccurred())
		rotVal, err := decodeScalarInt64(rotReadRes)
		Expect(err).NotTo(HaveOccurred())
		Expect(rotVal).To(Equal(int64(777)))
		rotCancel()
		_, _ = fmt.Fprintf(
			GinkgoWriter,
			"MEASURED_BINDING_ROTATION=PASS old_session_revoked=true reader_uninterrupted=true\n",
		)

		By("proving credential-reference binding adopts existing Secret without password duplication")
		_, err = utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeCfg, "create", "secret", "generic", "ext-creds",
			"--from-literal=username=ext_reader",
			"--from-literal=password=ext-pass-2026",
		))
		Expect(err).NotTo(HaveOccurred())
		refBindYAML := fmt.Sprintf(`apiVersion: database.terzo.io/v1alpha1
kind: TerzoBinding
metadata:
  name: app-ext-ref
  namespace: default
spec:
  instanceName: %s
  type: credential-reference
  role: read-only
  database: %s
  credentialsSecretRef:
    name: ext-creds
`, bindInstanceName, strings.ToLower(bindDBName))
		applyYAMLWithKubeconfig(kubeCfg, tempDir, "ref-binding.yaml", refBindYAML)
		Eventually(func(g Gomega) {
			g.Expect(kctlJSONPath(kubeCfg, "default", "terzobinding", "app-ext-ref", "{.status.phase}")).To(Equal("Ready"))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		Expect(decodeDefaultSecretKey(kubeCfg, "app-ext-ref-binding", "credentialsSecretRef")).To(Equal("ext-creds"))
		Expect(kctlJSONPath(kubeCfg, "default", "secret", "app-ext-ref-binding", "{.data.password}")).To(BeEmpty())

		extClient, err := dialFlightSQL(pf.addr, writerCA, bindInstanceName+".default.svc")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = extClient.Close() }()
		eCtx, eCancel := context.WithTimeout(context.Background(), 20*time.Second)
		extTok, _, err := extClient.Handshake(eCtx, "ext_reader", "ext-pass-2026")
		Expect(err).NotTo(HaveOccurred())
		extRes, err := extClient.Execute(eCtx, extTok, bindDBName, 0, "query RotatedMarker")
		Expect(err).NotTo(HaveOccurred())
		extVal, err := decodeScalarInt64(extRes)
		Expect(err).NotTo(HaveOccurred())
		Expect(extVal).To(Equal(int64(777)))
		eCancel()

		By("deleting app-writer (UC-DSB) and proving instant active-session + handshake revocation with zero Pod restart")
		unbindStart := time.Now()
		_, err = utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeCfg, "delete", "terzobinding", "app-writer", "--wait=true",
		))
		Expect(err).NotTo(HaveOccurred())
		unbindDuration := time.Since(unbindStart).Round(time.Millisecond)

		// Consumer Secret must be deleted (DSB-5).
		_, secErr := utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeCfg, "get", "secret", "app-writer-binding",
		))
		Expect(secErr).To(HaveOccurred(), "deleted binding consumer Secret must not remain")

		// BOTH already-open session (writerTokV2) AND fresh DoHandshake must be rejected immediately (DSB-6)!
		revCtx, revCancel := context.WithTimeout(context.Background(), 20*time.Second)
		_, activeRevErr := writerClient.Execute(revCtx, writerTokV2, bindDBName, 0, "query RotatedMarker")
		Expect(activeRevErr).To(HaveOccurred(), "revoked binding open session must be rejected immediately")
		_, _, freshRevErr := writerClient.Handshake(revCtx, writerUser, writerPwV2)
		Expect(freshRevErr).To(HaveOccurred(), "revoked binding credentials must fail new handshake")

		// Surviving bindings keep working on original sessions with ZERO Pod restart!
		survRes, err := readerClient.Execute(revCtx, readerTok, bindDBName, 0, "query RotatedMarker")
		Expect(err).NotTo(HaveOccurred())
		survVal, err := decodeScalarInt64(survRes)
		Expect(err).NotTo(HaveOccurred())
		Expect(survVal).To(Equal(int64(777)))
		revCancel()

		podUIDFinal := kctlJSONPath(kubeCfg, "default", "pod", bindInstanceName+"-0", "{.metadata.uid}")
		Expect(podUIDFinal).To(Equal(podUIDInitial), "binding create/rotate/revoke must NOT restart Terzo Pod")

		_, _ = fmt.Fprintf(
			GinkgoWriter,
			"MEASURED_BINDING_UNBIND_DSB6=PASS duration=%s active_session_revoked=true zero_pod_restart=true pod_uid=%s\n",
			unbindDuration, podUIDFinal,
		)
	})
})

func decodeDefaultSecretKey(kubeconfigPath, secretName, key string) string {
	expr := fmt.Sprintf("{.data.%s}", strings.ReplaceAll(key, ".", `\.`))
	b64 := kctlJSONPath(kubeconfigPath, "default", "secret", secretName, expr)
	Expect(b64).NotTo(BeEmpty(), "secret default/%s missing key %s", secretName, key)
	raw, err := base64.StdEncoding.DecodeString(b64)
	Expect(err).NotTo(HaveOccurred())
	return string(raw)
}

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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/fischerjulian/terzo-operator/test/utils"
)

const (
	drillClusterA     = "terzo-drill-a"
	drillClusterB     = "terzo-drill-b"
	drillS3Container  = "terzo-drill-s3"
	drillInstanceName = "drill-db"
	drillDBName       = "DRILLDB"
	drillReleaseTag   = "v0.8.0-rc.1"
	drillPrevTag      = "v0.7.0-rc.1"
	drillPrevCommit   = "812cb71"
	drillPrevOpDigest = "sha256:a5a8657f28a0e0fae7395d68d1a911a912027fa47dca53c7a7f7a16b38079118"
	drillPrevOpRef    = "ghcr.io/fischerjulian/terzo-operator@" + drillPrevOpDigest
	drillArchiveURL   = "s3://terzo-drill/cluster-loss"
	drillKindImage    = "kindest/node:v1.33.1@sha256:050072256b9a903bd914c0b2866828150cb229cea0efe5892e2b644d5dd3b34f"
)

var _ = Describe("DS-33 Cluster-Loss Recovery Drill", Ordered, func() {
	var (
		tempDir    string
		projectDir string
		assetsDir  string
		infraFile  string
		kubeA      string
		kubeB      string
		s3Endpoint string
		caCertPEM  []byte
		certPath   string
		keyPath    string
		usersPath  string
		opRef      string
		opDigest   string
		terzoRef   string
		terzoDig   string
	)

	BeforeAll(func() {
		var err error
		projectDir, err = utils.GetProjectDir()
		Expect(err).NotTo(HaveOccurred())
		tempDir = GinkgoT().TempDir()
		kubeA = filepath.Join(tempDir, "kube-a.yaml")
		kubeB = filepath.Join(tempDir, "kube-b.yaml")

		By("reading digest-pinned operator image from dist/image-pin.terzo-operator.txt and local terzo operand digest")
		pinRaw, err := os.ReadFile(filepath.Join(projectDir, "dist", "image-pin.terzo-operator.txt"))
		Expect(err).NotTo(HaveOccurred())
		pinLines := strings.Split(strings.TrimSpace(string(pinRaw)), "\n")
		Expect(pinLines).NotTo(BeEmpty())
		opRef = strings.TrimSpace(pinLines[0])
		_, opDigest, _ = strings.Cut(opRef, "@")
		Expect(opDigest).To(HavePrefix("sha256:"))

		terzoDigOut, err := utils.Run(exec.Command(
			"docker", "image", "inspect", operandImage, "--format", "{{.Id}}",
		))
		Expect(err).NotTo(HaveOccurred())
		terzoDig = strings.TrimSpace(terzoDigOut)
		Expect(terzoDig).To(HavePrefix("sha256:"))
		terzoRef = "ghcr.io/fischerjulian/terzo@" + terzoDig

		By("preparing temporary verified --assets directory with dist/install.yaml, dist/lifecycle.sh & image-pin")
		assetsDir = filepath.Join(tempDir, "assets")
		Expect(os.MkdirAll(assetsDir, 0o700)).To(Succeed())
		copyFile(filepath.Join(projectDir, "dist", "install.yaml"), filepath.Join(assetsDir, "install.yaml"), 0o600)
		copyFile(filepath.Join(projectDir, "dist", "lifecycle.sh"), filepath.Join(assetsDir, "lifecycle.sh"), 0o700)
		copyFile(
			filepath.Join(projectDir, "dist", "image-pin.terzo-operator.txt"),
			filepath.Join(assetsDir, "image-pin.terzo-operator.txt"),
			0o600,
		)
		evPath := filepath.Join(assetsDir, "evidence-bundle.yaml")
		Expect(os.WriteFile(evPath, []byte("summary: drill-provisional\nverdict: PASS\n"), 0o600)).To(Succeed())

		manifestYAML := fmt.Sprintf(`kind: data_service_release_manifest
version: 3
release:
  tag: %s
  version: %s
artifacts:
  - kind: image
    ref: ghcr.io/fischerjulian/terzo-operator
    digest: %s
    signature:
      identity: https://github.com/fischerjulian/terzo-operator/.github/workflows/release.yml@refs/tags/%s
      issuer: https://token.actions.githubusercontent.com
      bundle_ref: image-pin.terzo-operator.txt
  - kind: image-pin
    ref: image-pin.terzo-operator.txt
    digest: %s
    signature:
      identity: https://github.com/fischerjulian/terzo-operator/.github/workflows/release.yml@refs/tags/%s
      issuer: https://token.actions.githubusercontent.com
      bundle_ref: image-pin.terzo-operator.txt.sigstore.json
  - kind: install-manifest
    ref: install.yaml
    digest: %s
    signature:
      identity: https://github.com/fischerjulian/terzo-operator/.github/workflows/release.yml@refs/tags/%s
      issuer: https://token.actions.githubusercontent.com
      bundle_ref: install.yaml.sigstore.json
  - kind: lifecycle
    ref: lifecycle.sh
    digest: %s
    signature:
      identity: https://github.com/fischerjulian/terzo-operator/.github/workflows/release.yml@refs/tags/%s
      issuer: https://token.actions.githubusercontent.com
      bundle_ref: lifecycle.sh.sigstore.json
  - kind: evidence
    ref: evidence-bundle.yaml
    digest: %s
    signature:
      identity: https://github.com/fischerjulian/terzo-operator/.github/workflows/release.yml@refs/tags/%s
      issuer: https://token.actions.githubusercontent.com
      bundle_ref: evidence-bundle.yaml.sigstore.json
components:
  - name: terzo
    version: "0.1.0"
    digest: %s
    role: operand
configuration_points: []
upgrade:
  from:
    - v0.7.0-rc.1
`,
			drillReleaseTag, strings.TrimPrefix(drillReleaseTag, "v"),
			opDigest, drillReleaseTag,
			sha256Path(filepath.Join(assetsDir, "image-pin.terzo-operator.txt")), drillReleaseTag,
			sha256Path(filepath.Join(assetsDir, "install.yaml")), drillReleaseTag,
			sha256Path(filepath.Join(assetsDir, "lifecycle.sh")), drillReleaseTag,
			sha256Path(evPath), drillReleaseTag,
			terzoDig,
		)
		Expect(os.WriteFile(filepath.Join(assetsDir, "release-manifest.yaml"), []byte(manifestYAML), 0o600)).To(Succeed())

		By("generating platform-owned ECDSA TLS bundle and Argon2id users.txt (reused unchanged across Cluster A -> B)")
		_, certPath, keyPath, caCertPEM = writeClusterMTLSBundle(tempDir)
		usersPath = generateUsersFileWithOperand(tempDir, operandImage, haFlightUser, haFlightPass)

		By("building static off-cluster S3 image terzo-e2e-s3:local")
		Expect(buildHermeticS3Image(projectDir, tempDir)).To(Succeed())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kind", "delete", "cluster", "--name", drillClusterA))
		_, _ = utils.Run(exec.Command("kind", "delete", "cluster", "--name", drillClusterB))
		_, _ = utils.Run(exec.Command("docker", "rm", "-f", drillS3Container))
	})

	It("executes DS-33 Cluster-Loss Drill (Cluster A -> destroy -> Cluster B), DS-38 idempotency & live SRT", func() {
		By("PHASE 1: creating Cluster A (terzo-drill-a) and external off-cluster S3 container outside Kubernetes")
		createDrillCluster(drillClusterA, kubeA, opRef, opDigest, terzoRef, terzoDig)
		s3Endpoint = startExternalS3OnKindNetwork()

		infraFile = filepath.Join(tempDir, "infrastructure.yaml")
		infraYAML := fmt.Sprintf(`kind: installation_infrastructure
version: 1
items:
  - name: object-store
    kind: s3-object-store
    endpoint: %s
    credential_ref: secret://default/drill-s3-creds
    values:
      bucket: terzo-drill
      region: us-east-1
      prefix: cluster-loss
`, s3Endpoint)
		Expect(os.WriteFile(infraFile, []byte(infraYAML), 0o600)).To(Succeed())

		By("installing terzo-operator in Cluster A via dist/lifecycle.sh install and verifying DS-38 idempotency")
		outA := filepath.Join(tempDir, "out-a")
		runLifecycleVerb(assetsDir, "install", kubeA, "kind-"+drillClusterA, outA, infraFile)
		podUIDBefore := kctlJSONPath(kubeA, "terzo-operator-system", "pods", "",
			"{.items[0].metadata.uid}", "-l", "control-plane=controller-manager")
		Expect(podUIDBefore).NotTo(BeEmpty())

		// DS-38 Q-J: second-run install AND reconcile upgrade at same release must not replace the controller Pod.
		runLifecycleVerb(assetsDir, "install", kubeA, "kind-"+drillClusterA, outA, infraFile)
		runLifecycleVerb(assetsDir, "upgrade", kubeA, "kind-"+drillClusterA, outA, infraFile)
		podUIDAfter := kctlJSONPath(kubeA, "terzo-operator-system", "pods", "",
			"{.items[0].metadata.uid}", "-l", "control-plane=controller-manager")
		Expect(podUIDAfter).To(Equal(podUIDBefore), "DS-38 idempotent install/upgrade must not replace unchanged Pod")
		_, _ = fmt.Fprintf(GinkgoWriter, "MEASURED_DS38_IDEMPOTENT_POD_UID=%s unchanged=true\n", podUIDAfter)

		By("running live DS-31/DS-32 6-step service-round-trip in Cluster A")
		runLifecycleVerb(assetsDir, "service-round-trip", kubeA, "kind-"+drillClusterA, outA, infraFile)
		srtBytes, err := os.ReadFile(filepath.Join(outA, "service-round-trip.json"))
		Expect(err).NotTo(HaveOccurred())
		srtDigest := sha256Path(filepath.Join(outA, "service-round-trip.json"))
		Expect(string(srtBytes)).To(ContainSubstring(`"suite_id": "service-round-trip"`))
		Expect(string(srtBytes)).NotTo(ContainSubstring(`"FAIL"`))
		_, _ = fmt.Fprintf(GinkgoWriter, "MEASURED_LIVE_SRT_JSON_DIGEST=%s\n", srtDigest)

		By("provisioning drill-db in Cluster A, writing data over Flight SQL TLS & backing up to external S3")
		applyDrillSecrets(kubeA, certPath, keyPath, usersPath)
		drillInstYAML := fmt.Sprintf(`apiVersion: database.terzo.io/v1alpha1
kind: Terzo
metadata:
  name: %s
  namespace: default
spec:
  image: %s
  imagePullPolicy: IfNotPresent
  usersSecretName: drill-users
  tlsSecretName: drill-tls
  storage:
    size: 1Gi
`, drillInstanceName, terzoRef)
		applyYAMLWithKubeconfig(kubeA, tempDir, "drill-inst-a.yaml", drillInstYAML)
		Eventually(func(g Gomega) {
			g.Expect(kctlJSONPath(kubeA, "default", "terzo", drillInstanceName, "{.status.phase}")).To(Equal("Ready"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		pfA, err := startServicePortForwardWithKubeconfig(kubeA, drillInstanceName)
		Expect(err).NotTo(HaveOccurred())
		clientA, err := dialFlightSQL(pfA.addr, caCertPEM, drillInstanceName+".default.svc")
		Expect(err).NotTo(HaveOccurred())
		wCtx, wCancel := context.WithTimeout(context.Background(), 30*time.Second)
		tokA, _, err := clientA.Handshake(wCtx, haFlightUser, haFlightPass)
		Expect(err).NotTo(HaveOccurred())
		_, err = clientA.Execute(wCtx, tokA, "", 0, "create database "+strings.ToLower(drillDBName))
		Expect(err).NotTo(HaveOccurred())
		_, err = clientA.Execute(wCtx, tokA, drillDBName, 0, "let ClusterLossSentinel = 424242")
		Expect(err).NotTo(HaveOccurred())
		_, err = clientA.Execute(wCtx, tokA, drillDBName, 0,
			"let Tracks = intstream(1, 75) namedtransformstream[Id] consume")
		Expect(err).NotTo(HaveOccurred())
		wCancel()
		_ = clientA.Close()
		pfA.Stop()

		bkpYAML := fmt.Sprintf(`apiVersion: database.terzo.io/v1alpha1
kind: TerzoBackup
metadata:
  name: drill-dr-backup-1
  namespace: default
spec:
  instanceName: %s
  databaseName: %s
  deletionPolicy: Retain
  objectStore:
    url: %s
    endpoint: %s
    region: us-east-1
    credentialsSecretName: drill-s3-creds
    allowHTTP: true
`, drillInstanceName, drillDBName, drillArchiveURL, s3Endpoint)
		applyYAMLWithKubeconfig(kubeA, tempDir, "drill-bkp-a.yaml", bkpYAML)
		Eventually(func(g Gomega) {
			phase := kctlJSONPath(kubeA, "default", "terzobackup", "drill-dr-backup-1", "{.status.phase}")
			if phase == "Failed" {
				jobLogs, _ := utils.Run(exec.Command(
					"kubectl", "--kubeconfig", kubeA, "-n", "default", "logs", "job/drill-dr-backup-1-backup", "--all-containers=true",
				))
				bkpDesc, _ := utils.Run(exec.Command(
					"kubectl", "--kubeconfig", kubeA, "-n", "default", "describe", "terzobackup", "drill-dr-backup-1",
				))
				StopTrying(fmt.Sprintf("TerzoBackup entered Failed:\n%s\nJob logs:\n%s", bkpDesc, jobLogs)).Now()
			}
			g.Expect(phase).To(Equal("Succeeded"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		By("verifying DS-33 store-alone listing via terzo pitr-window against external S3")
		listOut := runPitrWindowOnKindNetwork(operandImage, drillDBName, drillArchiveURL, s3Endpoint)
		Expect(listOut).To(ContainSubstring(`"backups"`))
		Expect(listOut).To(ContainSubstring(`"backup_count": 1`))
		Expect(listOut).To(ContainSubstring(`bkp_`))
		_, _ = fmt.Fprintf(GinkgoWriter, "MEASURED_DS33_STORE_LISTING=%s\n", strings.TrimSpace(listOut))

		By("PHASE 2 (DS-33 LOSS STEP): completely destroying Cluster A (kind delete cluster)")
		lossStart := time.Now()
		_, err = utils.Run(exec.Command("kind", "delete", "cluster", "--name", drillClusterA))
		Expect(err).NotTo(HaveOccurred())
		clustersOut, err := utils.Run(exec.Command("kind", "get", "clusters"))
		Expect(err).NotTo(HaveOccurred())
		Expect(clustersOut).NotTo(ContainSubstring(drillClusterA))
		_, _ = fmt.Fprintf(GinkgoWriter, "MEASURED_DS33_CLUSTER_A_DESTROYED=%s survivor=object-store(%s)\n",
			time.Since(lossStart).Round(time.Millisecond), s3Endpoint)

		By("PHASE 3: creating brand-new Cluster B (terzo-drill-b) and installing from published assets")
		recStart := time.Now()
		createDrillCluster(drillClusterB, kubeB, opRef, opDigest, terzoRef, terzoDig)
		outB := filepath.Join(tempDir, "out-b")
		runLifecycleVerb(assetsDir, "install", kubeB, "kind-"+drillClusterB, outB, infraFile)
		runLifecycleVerb(assetsDir, "health", kubeB, "kind-"+drillClusterB, outB, infraFile)

		By("restoring into Cluster B strictly through TerzoRestore.spec.pointInTime from external S3 alone")
		applyDrillSecrets(kubeB, certPath, keyPath, usersPath)
		applyYAMLWithKubeconfig(kubeB, tempDir, "drill-inst-b.yaml", drillInstYAML)
		Eventually(func(g Gomega) {
			g.Expect(kctlJSONPath(kubeB, "default", "terzo", drillInstanceName, "{.status.phase}")).To(Equal("Ready"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		_, err = utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeB, "patch", "terzo", drillInstanceName,
			"--type=merge", "-p", `{"spec":{"suspended":true}}`,
		))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(kctlJSONPath(kubeB, "default", "terzo", drillInstanceName, "{.status.phase}")).To(Equal("Suspended"))
		}, 2*time.Minute, time.Second).Should(Succeed())

		// Restore references ONLY the external S3 store and database name — zero Cluster A objects.
		rstYAML := fmt.Sprintf(`apiVersion: database.terzo.io/v1alpha1
kind: TerzoRestore
metadata:
  name: drill-cluster-loss-rst
  namespace: default
spec:
  instanceName: %s
  pointInTime:
    databaseName: %s
    targetLatest: true
    archiveStore:
      url: %s
      endpoint: %s
      region: us-east-1
      credentialsSecretName: drill-s3-creds
      allowHTTP: true
`, drillInstanceName, drillDBName, drillArchiveURL, s3Endpoint)
		applyYAMLWithKubeconfig(kubeB, tempDir, "drill-rst-b.yaml", rstYAML)
		Eventually(func(g Gomega) {
			phase := kctlJSONPath(kubeB, "default", "terzorestore", "drill-cluster-loss-rst", "{.status.phase}")
			tdb := kctlJSONPath(kubeB, "default", "terzorestore", "drill-cluster-loss-rst", "{.status.targetDatabase}")
			g.Expect(phase).To(Equal("Succeeded"))
			g.Expect(tdb).To(Equal(drillDBName))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		_, err = utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeB, "patch", "terzo", drillInstanceName,
			"--type=merge", "-p", `{"spec":{"suspended":false}}`,
		))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(kctlJSONPath(kubeB, "default", "terzo", drillInstanceName, "{.status.phase}")).To(Equal("Ready"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		By("verifying pre-loss data on Cluster B via Flight SQL TLS with zero consumer changes")
		pfB, err := startServicePortForwardWithKubeconfig(kubeB, drillInstanceName)
		Expect(err).NotTo(HaveOccurred())
		defer pfB.Stop()
		clientB, err := dialFlightSQL(pfB.addr, caCertPEM, drillInstanceName+".default.svc")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = clientB.Close() }()
		rCtx, rCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer rCancel()
		tokB, _, err := clientB.Handshake(rCtx, haFlightUser, haFlightPass)
		Expect(err).NotTo(HaveOccurred())

		sentRes, err := clientB.Execute(rCtx, tokB, drillDBName, 0, "query ClusterLossSentinel")
		Expect(err).NotTo(HaveOccurred())
		sentVal, err := decodeScalarInt64(sentRes)
		Expect(err).NotTo(HaveOccurred())
		Expect(sentVal).To(Equal(int64(424242)))

		tracksRes, err := clientB.Execute(rCtx, tokB, drillDBName, 0, "query Tracks count")
		Expect(err).NotTo(HaveOccurred())
		tracksVal, err := decodeScalarInt64(tracksRes)
		Expect(err).NotTo(HaveOccurred())
		Expect(tracksVal).To(Equal(int64(75)))
		_, _ = fmt.Fprintf(
			GinkgoWriter,
			"MEASURED_DS33_CLUSTER_LOSS_RECOVERY=%s sentinel=%d tracks=%d consumer_changes=0\n",
			time.Since(recStart).Round(time.Millisecond), sentVal, tracksVal,
		)

		By("verifying diagnostics and clean lifecycle.sh uninstall in Cluster B")
		runLifecycleVerb(assetsDir, "diagnostics", kubeB, "kind-"+drillClusterB, outB, infraFile)
		_, _ = utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeB, "delete", "terzorestore", "drill-cluster-loss-rst",
			"--ignore-not-found=true",
		))
		_, _ = utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeB, "delete", "terzo", drillInstanceName,
			"--ignore-not-found=true", "--wait=true",
		))
		runLifecycleVerb(assetsDir, "uninstall", kubeB, "kind-"+drillClusterB, outB, infraFile)

		By("PHASE 4 (DS-32/DS-38): live v0.7.0-rc.1 -> v0.8.0-rc.1 upgrade, install refusal & rollback on Cluster B")
		loadPrevOperatorIntoCluster(drillClusterB)
		prevAssetsDir := preparePrevReleaseAssets(projectDir, tempDir)
		outUpg := filepath.Join(tempDir, "out-upgrade")

		// 1. Install predecessor v0.7.0-rc.1 via its own published assets.
		runLifecycleVerb(prevAssetsDir, "install", kubeB, "kind-"+drillClusterB, outUpg, infraFile)
		prevImg := kctlJSONPath(kubeB, "terzo-operator-system", "deployment",
			"terzo-operator-controller-manager", "{.spec.template.spec.containers[0].image}")
		Expect(prevImg).To(Equal(drillPrevOpRef))

		// 2. DS-38 Q-J: v0.8.0-rc.1 install over installed v0.7.0-rc.1 MUST refuse and name `upgrade`.
		refOut, refErr := runLifecycleVerbRaw(assetsDir, "install", kubeB, "kind-"+drillClusterB, outUpg, infraFile)
		Expect(refErr).To(HaveOccurred(), "v0.8.0-rc.1 install over v0.7.0-rc.1 must refuse per DS-38 Q-J")
		Expect(refOut).To(ContainSubstring("upgrade"))
		Expect(kctlJSONPath(kubeB, "terzo-operator-system", "deployment",
			"terzo-operator-controller-manager", "{.spec.template.spec.containers[0].image}")).To(Equal(drillPrevOpRef))

		// 3. Live operator upgrade v0.7.0-rc.1 -> v0.8.0-rc.1 + idempotent second-run upgrade.
		runLifecycleVerb(assetsDir, "upgrade", kubeB, "kind-"+drillClusterB, outUpg, infraFile)
		upgPodUID := kctlJSONPath(kubeB, "terzo-operator-system", "pods", "",
			"{.items[0].metadata.uid}", "-l", "control-plane=controller-manager")
		Expect(upgPodUID).NotTo(BeEmpty())
		Expect(kctlJSONPath(kubeB, "terzo-operator-system", "deployment",
			"terzo-operator-controller-manager", "{.spec.template.spec.containers[0].image}")).To(Equal(opRef))

		runLifecycleVerb(assetsDir, "upgrade", kubeB, "kind-"+drillClusterB, outUpg, infraFile)
		upgPodUID2 := kctlJSONPath(kubeB, "terzo-operator-system", "pods", "",
			"{.items[0].metadata.uid}", "-l", "control-plane=controller-manager")
		Expect(upgPodUID2).To(Equal(upgPodUID), "second-run upgrade at v0.8.0-rc.1 must not replace Pod")

		// 4. Live DS-32 rollback v0.8.0-rc.1 -> v0.7.0-rc.1 using v0.7.0-rc.1's OWN lifecycle.sh rollback.
		runLifecycleVerb(prevAssetsDir, "rollback", kubeB, "kind-"+drillClusterB, outUpg, infraFile)
		Expect(kctlJSONPath(kubeB, "terzo-operator-system", "deployment",
			"terzo-operator-controller-manager", "{.spec.template.spec.containers[0].image}")).To(Equal(drillPrevOpRef))
		runLifecycleVerb(prevAssetsDir, "health", kubeB, "kind-"+drillClusterB, outUpg, infraFile)
		runLifecycleVerb(prevAssetsDir, "uninstall", kubeB, "kind-"+drillClusterB, outUpg, infraFile)
		_, _ = fmt.Fprintf(
			GinkgoWriter,
			"MEASURED_LIVE_UPGRADE_ROLLBACK=PASS from=%s to=%s install_refusal=PASS pod_uid=%s rollback_tested=true\n",
			drillPrevTag, drillReleaseTag, upgPodUID2,
		)
	})
})

func buildHermeticS3Image(projectDir, tempDir string) error {
	buildDir := filepath.Join(tempDir, "drill-s3build")
	if err := os.MkdirAll(buildDir, 0o700); err != nil {
		return err
	}
	binPath := filepath.Join(buildDir, "s3server")
	// #nosec G204 -- fixed E2E build path.
	buildCmd := exec.Command("go", "build", "-trimpath", "-o", binPath, "./test/e2e/s3server")
	buildCmd.Dir = projectDir
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+runtime.GOARCH)
	if out, err := buildCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build s3server: %s: %w", string(out), err)
	}
	dockerfile := "FROM scratch\nCOPY s3server /s3server\nUSER 65532:65532\nEXPOSE 9000\nENTRYPOINT [\"/s3server\"]\n"
	if err := os.WriteFile(filepath.Join(buildDir, "Dockerfile"), []byte(dockerfile), 0o600); err != nil {
		return err
	}
	// #nosec G204 -- fixed image tag and TempDir.
	dockerCmd := exec.Command("docker", "build", "-t", e2eS3Image, buildDir)
	if out, err := dockerCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("docker build %s: %s: %w", e2eS3Image, string(out), err)
	}
	return nil
}

func startExternalS3OnKindNetwork() string {
	_, _ = utils.Run(exec.Command("docker", "rm", "-f", drillS3Container))
	_, err := utils.Run(exec.Command(
		"docker", "run", "-d", "--name", drillS3Container, "--network", "kind", e2eS3Image,
	))
	Expect(err).NotTo(HaveOccurred())
	ipOut, err := utils.Run(exec.Command(
		"docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", drillS3Container,
	))
	Expect(err).NotTo(HaveOccurred())
	ip := strings.TrimSpace(ipOut)
	Expect(ip).NotTo(BeEmpty())
	return fmt.Sprintf("http://%s:9000", ip)
}

func createDrillCluster(name, kubeconfigPath, opRef, opDigest, terzoRef, terzoDig string) {
	_, _ = utils.Run(exec.Command("kind", "delete", "cluster", "--name", name))
	// #nosec G204 -- fixed disposable Kind cluster name and TempDir kubeconfig.
	_, err := utils.Run(exec.Command(
		"kind", "create", "cluster", "--name", name, "--image", drillKindImage, "--kubeconfig", kubeconfigPath,
	))
	Expect(err).NotTo(HaveOccurred())

	opTag := "ghcr.io/fischerjulian/terzo-operator:" + drillReleaseTag
	// #nosec G204 -- fixed image and cluster names.
	_, err = utils.Run(exec.Command("kind", "load", "docker-image", opTag, "--name", name))
	Expect(err).NotTo(HaveOccurred())
	// #nosec G204 -- fixed image and cluster names.
	_, err = utils.Run(exec.Command("kind", "load", "docker-image", operandImage, "--name", name))
	Expect(err).NotTo(HaveOccurred())

	nodeName := name + "-control-plane"
	for _, pair := range [][2]string{{opTag, opRef}, {operandImage, terzoRef}} {
		// #nosec G204 -- tag air-gapped local digest references inside Kind node containerd.
		_, _ = utils.Run(exec.Command(
			"docker", "exec", nodeName, "ctr", "-n", "k8s.io", "images", "tag", "--force", pair[0], pair[1],
		))
	}
	Expect(opDigest).To(HavePrefix("sha256:"))
	Expect(terzoDig).To(HavePrefix("sha256:"))
}

func runLifecycleVerb(assetsDir, verb, kubeconfigPath, contextName, outDir, infraFile string) {
	out, err := runLifecycleVerbRaw(assetsDir, verb, kubeconfigPath, contextName, outDir, infraFile)
	Expect(err).NotTo(HaveOccurred(), "lifecycle.sh %s failed: %s", verb, out)
}

func runLifecycleVerbRaw(assetsDir, verb, kubeconfigPath, contextName, outDir, infraFile string) (string, error) {
	// #nosec G204 -- verified lifecycle.sh entry point with DS-31 five-input shape.
	cmd := exec.Command(
		filepath.Join(assetsDir, "lifecycle.sh"), verb,
		"--kubeconfig", kubeconfigPath,
		"--context", contextName,
		"--assets", assetsDir,
		"--out", outDir,
		"--infrastructure", infraFile,
	)
	return utils.Run(cmd)
}

func loadPrevOperatorIntoCluster(clusterName string) {
	prevTag := "ghcr.io/fischerjulian/terzo-operator:" + drillPrevTag
	// #nosec G204 -- fixed predecessor release image and disposable Kind cluster name.
	_, err := utils.Run(exec.Command("kind", "load", "docker-image", prevTag, "--name", clusterName))
	Expect(err).NotTo(HaveOccurred())
	nodeName := clusterName + "-control-plane"
	// #nosec G204 -- tag air-gapped predecessor digest inside Kind containerd.
	_, err = utils.Run(exec.Command(
		"docker", "exec", nodeName, "ctr", "-n", "k8s.io", "images", "tag", "--force", prevTag, drillPrevOpRef,
	))
	Expect(err).NotTo(HaveOccurred())
}

func preparePrevReleaseAssets(projectDir, tempDir string) string {
	dir := filepath.Join(tempDir, "assets-v070")
	Expect(os.MkdirAll(dir, 0o700)).To(Succeed())
	files := []struct {
		gitPath string
		dstName string
		mode    os.FileMode
	}{
		{"dist/install.yaml", "install.yaml", 0o600},
		{"dist/lifecycle.sh", "lifecycle.sh", 0o700},
		{"dist/image-pin.terzo-operator.txt", "image-pin.terzo-operator.txt", 0o600},
		{"release-manifest.yaml", "release-manifest.yaml", 0o600},
		{"evidence/slice-25/bundle.yaml", "evidence-bundle.yaml", 0o600},
	}
	for _, f := range files {
		// #nosec G204 -- fixed committed git ref for v0.7.0-rc.1 published assets.
		cmd := exec.Command("git", "-C", projectDir, "show", drillPrevCommit+":"+f.gitPath)
		raw, err := cmd.Output()
		Expect(err).NotTo(HaveOccurred(), "git show %s:%s failed", drillPrevCommit, f.gitPath)
		Expect(os.WriteFile(filepath.Join(dir, f.dstName), raw, f.mode)).To(Succeed())
	}
	return dir
}

func runPitrWindowOnKindNetwork(image, dbName, archiveURL, endpoint string) string {
	// #nosec G204 -- fixed E2E image and external S3 drill endpoint.
	cmd := exec.Command(
		"docker", "run", "--rm", "--network", "kind",
		"-e", "AWS_ACCESS_KEY_ID=e2e-ak",
		"-e", "AWS_SECRET_ACCESS_KEY=e2e-sk",
		image, "pitr-window",
		"--db", dbName,
		"--archive-store", archiveURL,
		"--endpoint", endpoint,
		"--region", "us-east-1",
		"--allow-http",
		"--json",
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	Expect(cmd.Run()).To(Succeed(), "terzo pitr-window failed: %s", out.String())
	return out.String()
}

func applyDrillSecrets(kubeconfigPath, certPath, keyPath, usersPath string) {
	// #nosec G204 -- TempDir secret paths against disposable Kind kubeconfig.
	_, err := utils.Run(exec.Command(
		"kubectl", "--kubeconfig", kubeconfigPath, "create", "secret", "tls", "drill-tls",
		"--cert="+certPath, "--key="+keyPath,
	))
	Expect(err).NotTo(HaveOccurred())
	// #nosec G204 -- TempDir secret path against disposable Kind kubeconfig.
	_, err = utils.Run(exec.Command(
		"kubectl", "--kubeconfig", kubeconfigPath, "create", "secret", "generic", "drill-users",
		"--from-file=users.txt="+usersPath,
	))
	Expect(err).NotTo(HaveOccurred())
	// #nosec G204 -- DS-38 standard S3 credential keys.
	_, err = utils.Run(exec.Command(
		"kubectl", "--kubeconfig", kubeconfigPath, "create", "secret", "generic", "drill-s3-creds",
		"--from-literal=AWS_ACCESS_KEY_ID=e2e-ak",
		"--from-literal=AWS_SECRET_ACCESS_KEY=e2e-sk",
	))
	Expect(err).NotTo(HaveOccurred())
}

func applyYAMLWithKubeconfig(kubeconfigPath, dir, filename, content string) {
	path := filepath.Join(dir, filename)
	Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
	// #nosec G204 -- TempDir manifest applied to disposable Kind kubeconfig.
	_, err := utils.Run(exec.Command("kubectl", "--kubeconfig", kubeconfigPath, "apply", "-f", path))
	Expect(err).NotTo(HaveOccurred())
}

func kctlJSONPath(kubeconfigPath, ns, kind, name, jsonpath string, extra ...string) string {
	args := []string{"--kubeconfig", kubeconfigPath, "-n", ns, kubectlGetVerb, kind}
	if name != "" {
		args = append(args, name)
	}
	args = append(args, extra...)
	args = append(args, "-o", "jsonpath="+jsonpath)
	// #nosec G204 -- bounded test query parameters.
	out, err := utils.Run(exec.Command("kubectl", args...))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func startServicePortForwardWithKubeconfig(kubeconfigPath, svcName string) (*portForwardHandle, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	localPort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	// #nosec G204 -- fixed disposable Kind kubeconfig and service name.
	cmd := exec.Command(
		"kubectl", "--kubeconfig", kubeconfigPath, "port-forward", "-n", "default",
		"svc/"+svcName, fmt.Sprintf("%d:50051", localPort),
	)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	addr := fmt.Sprintf("127.0.0.1:%d", localPort)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		c, dialErr := net.DialTimeout("tcp", addr, 250*time.Millisecond)
		if dialErr == nil {
			_ = c.Close()
			return &portForwardHandle{cmd: cmd, addr: addr}, nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}
	return nil, fmt.Errorf("timed out waiting for port-forward to svc/%s", svcName)
}

func copyFile(src, dst string, mode os.FileMode) {
	raw, err := os.ReadFile(src) // #nosec G304 -- fixed project dist/ asset path
	Expect(err).NotTo(HaveOccurred())
	Expect(os.WriteFile(dst, raw, mode)).To(Succeed())
}

func sha256Path(path string) string {
	raw, err := os.ReadFile(path) // #nosec G304 -- fixed TempDir asset path
	Expect(err).NotTo(HaveOccurred())
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

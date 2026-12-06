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
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/fischerjulian/terzo-operator/test/utils"
)

const (
	ds24GuardName       = "ds24-guard"
	ds24DBName          = "DS24DB"
	drPrimaryName       = "dr-primary"
	drStandbyName       = "dr-standby"
	drDBName            = "DRDB"
	drFlightUser        = "dradmin"
	drFlightPass        = "dr-e2e-pass-31"
	drTLSSecret         = "dr-e2e-tls"
	drUsersSecret       = "dr-e2e-users"
	drS3CredsSecret     = "dr-e2e-s3-creds"
	drArchiveURL        = "s3://terzo-dr/primary"
	drPrimaryBkpName    = "dr-primary-s3-bkp"
	drProtectionFinName = "database.terzo.io/deletion-protection"
)

var _ = Describe("UC-DR & DS-24 Live Disaster Recovery", Ordered, func() {
	var (
		tempDir   string
		caCertPEM []byte
	)

	drField := func(name, jp string) string {
		return kubectlJSONPath(terzoResource, name, jp)
	}

	execFlightQuery := func(svc, db, query string) int64 {
		pf, err := startServicePortForward(svc)
		Expect(err).NotTo(HaveOccurred())
		defer pf.Stop()
		cli, err := dialFlightSQL(pf.addr, caCertPEM, svc+".default.svc")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = cli.Close() }()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		tok, _, err := cli.Handshake(ctx, drFlightUser, drFlightPass)
		Expect(err).NotTo(HaveOccurred())
		res, err := cli.Execute(ctx, tok, db, 0, query)
		Expect(err).NotTo(HaveOccurred())
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(query)), "query ") {
			v, decErr := decodeScalarInt64(res)
			Expect(decErr).NotTo(HaveOccurred())
			return v
		}
		return 0
	}

	BeforeAll(func() {
		tempDir = GinkgoT().TempDir()
		caCertPEM = deployOperatorS3AndSecrets(
			tempDir, drTLSSecret, drUsersSecret, drS3CredsSecret, drFlightUser, drFlightPass,
		)
	})

	AfterAll(func() {
		clearPatch := `{"spec":{"deletionProtection":false,"storage":{"retentionPolicy":"Delete"}}}`
		for _, inst := range []string{ds24GuardName, drPrimaryName, drStandbyName} {
			// #nosec G204 -- fixed E2E cleanup constants.
			_, _ = utils.Run(exec.Command("kubectl", "patch", terzoResource, inst, "--type=merge", "-p", clearPatch))
		}
		for _, res := range [][]string{
			{"terzobackup", drPrimaryBkpName},
			{terzoResource, ds24GuardName},
			{terzoResource, drStandbyName},
			{terzoResource, drPrimaryName},
			{kubectlSecretResource, drTLSSecret, drUsersSecret, drS3CredsSecret},
		} {
			args := append([]string{kubectlDeleteVerb}, res...)
			args = append(args, "--ignore-not-found=true")
			_, _ = utils.Run(exec.Command("kubectl", args...)) // #nosec G204 -- fixed E2E cleanup constants
		}
		deleteHermeticS3()
		_, _ = utils.Run(exec.Command("make", "undeploy", "ignore-not-found=true"))
	})

	AfterEach(func() {
		if !CurrentSpecReport().Failed() {
			return
		}
		for _, args := range [][]string{
			{kubectlGetVerb, "terzo,terzobackup,jobs,pods,pvc", "-A", "-o", kubectlOutputWide},
			{kubectlGetVerb, kubectlEventsResource, "-A", kubectlSortByLastTS},
			{kubectlLogsVerb, "-n", namespace, controllerManagerDeploy, kubectlTail120},
		} {
			out, _ := utils.Run(exec.Command("kubectl", args...)) // #nosec G204 -- fixed diagnostic commands
			_, _ = fmt.Fprintf(GinkgoWriter, "kubectl %v:\n%s\n", args, out)
		}
	})

	It("proves DS-24 lifecycle policy defaults (DL-001..DL-004) live against kube-apiserver and Flight SQL", func() {
		By("provisioning ds24-guard with deletionProtection=true and default retentionPolicy=Retain")
		guardYAML := fmt.Sprintf(`apiVersion: database.terzo.io/v1alpha1
kind: Terzo
metadata:
  name: %s
  namespace: default
spec:
  image: %s
  imagePullPolicy: IfNotPresent
  usersSecretName: %s
  tlsSecretName: %s
  deletionProtection: true
  storage:
    size: 1Gi
`, ds24GuardName, operandImage, drUsersSecret, drTLSSecret)
		applyYAML(tempDir, "ds24-guard.yaml", guardYAML)

		Eventually(func(g Gomega) {
			g.Expect(drField(ds24GuardName, "{.status.phase}")).To(Equal("Ready"))
			g.Expect(drField(ds24GuardName, "{.status.effectiveRetentionPolicy}")).To(Equal("Retain"))
			g.Expect(drField(ds24GuardName, "{.status.deletionProtection}")).To(Equal("true"))
			g.Expect(drField(ds24GuardName, "{.status.effectiveStuckCleanupWarningSeconds}")).To(Equal("600"))
			g.Expect(drField(ds24GuardName, "{.metadata.finalizers}")).To(ContainSubstring(drProtectionFinName))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		By("seeding DS24DB with GuardSentinel=4242 over live Arrow Flight SQL TLS")
		execFlightQuery(ds24GuardName, "", "create database "+strings.ToLower(ds24DBName))
		execFlightQuery(ds24GuardName, ds24DBName, "let GuardSentinel = 4242")
		Expect(execFlightQuery(ds24GuardName, ds24DBName, "query GuardSentinel")).To(Equal(int64(4242)))

		By("proving DL-002 live CEL: storage.size remains immutable while storage.retentionPolicy is mutable")
		_, sizeErr := utils.Run(exec.Command(
			"kubectl", "patch", terzoResource, ds24GuardName,
			"--type=merge", "-p", `{"spec":{"storage":{"size":"2Gi"}}}`,
		))
		Expect(sizeErr).To(HaveOccurred(), "kube-apiserver CEL must reject storage.size mutation")

		_, err := utils.Run(exec.Command(
			"kubectl", "patch", terzoResource, ds24GuardName,
			"--type=merge", "-p", `{"spec":{"storage":{"retentionPolicy":"Delete"}}}`,
		))
		Expect(err).NotTo(HaveOccurred(), "storage.retentionPolicy must be mutable (DL-002)")
		Eventually(func(g Gomega) {
			g.Expect(drField(ds24GuardName, "{.status.effectiveRetentionPolicy}")).To(Equal("Delete"))
		}, time.Minute, time.Second).Should(Succeed())

		_, err = utils.Run(exec.Command(
			"kubectl", "patch", terzoResource, ds24GuardName,
			"--type=merge", "-p", `{"spec":{"storage":{"retentionPolicy":"Retain"}}}`,
		))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(drField(ds24GuardName, "{.status.effectiveRetentionPolicy}")).To(Equal("Retain"))
		}, time.Minute, time.Second).Should(Succeed())

		By("proving DL-001 live deletionProtection blocks deletion until explicitly cleared")
		_, err = utils.Run(exec.Command("kubectl", "delete", terzoResource, ds24GuardName, "--wait=false"))
		Expect(err).NotTo(HaveOccurred())
		degReasonJP := "{.status.conditions[?(@.type=='Degraded')].reason}"
		degStatusJP := "{.status.conditions[?(@.type=='Degraded')].status}"
		Eventually(func(g Gomega) {
			g.Expect(drField(ds24GuardName, "{.metadata.deletionTimestamp}")).NotTo(BeEmpty())
			g.Expect(drField(ds24GuardName, degStatusJP)).To(Equal("True"))
			g.Expect(drField(ds24GuardName, degReasonJP)).To(Equal("DeletionProtected"))
			g.Expect(drField(ds24GuardName, "{.metadata.finalizers}")).To(ContainSubstring(drProtectionFinName))
		}, time.Minute, time.Second).Should(Succeed())

		_, err = utils.Run(exec.Command(
			"kubectl", "patch", terzoResource, ds24GuardName,
			"--type=merge", "-p", `{"spec":{"deletionProtection":false}}`,
		))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			_, getErr := utils.Run(exec.Command("kubectl", kubectlGetVerb, terzoResource, ds24GuardName))
			g.Expect(getErr).To(HaveOccurred())
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		By("verifying data-ds24-guard-0 PVC was retained and proving DL-003 refusal then explicit adoption")
		pvcName := "data-" + ds24GuardName + "-0"
		Expect(kubectlJSONPath("pvc", pvcName, "{.status.phase}")).To(Equal("Bound"))

		recreateYAML := fmt.Sprintf(`apiVersion: database.terzo.io/v1alpha1
kind: Terzo
metadata:
  name: %s
  namespace: default
spec:
  image: %s
  imagePullPolicy: IfNotPresent
  usersSecretName: %s
  tlsSecretName: %s
  storage:
    size: 1Gi
`, ds24GuardName, operandImage, drUsersSecret, drTLSSecret)
		applyYAML(tempDir, "ds24-recreate.yaml", recreateYAML)

		Eventually(func(g Gomega) {
			g.Expect(drField(ds24GuardName, "{.status.phase}")).To(Equal("Degraded"))
			g.Expect(drField(ds24GuardName, degReasonJP)).To(Equal("RetainedPVCExists"))
		}, time.Minute, time.Second).Should(Succeed())

		_, err = utils.Run(exec.Command(
			"kubectl", "patch", terzoResource, ds24GuardName,
			"--type=merge", "-p", `{"spec":{"storage":{"adoptExistingPVC":true}}}`,
		))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(drField(ds24GuardName, "{.status.phase}")).To(Equal("Ready"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		Expect(execFlightQuery(ds24GuardName, ds24DBName, "query GuardSentinel")).To(Equal(int64(4242)))

		By("cleaning up ds24-guard with mutable retentionPolicy=Delete and verifying PVC removal")
		_, err = utils.Run(exec.Command(
			"kubectl", "patch", terzoResource, ds24GuardName,
			"--type=merge", "-p", `{"spec":{"storage":{"retentionPolicy":"Delete"}}}`,
		))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(drField(ds24GuardName, "{.status.effectiveRetentionPolicy}")).To(Equal("Delete"))
		}, time.Minute, time.Second).Should(Succeed())
		_, err = utils.Run(exec.Command("kubectl", "delete", terzoResource, ds24GuardName))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			_, getErr := utils.Run(exec.Command("kubectl", kubectlGetVerb, "pvc", pvcName))
			g.Expect(getErr).To(HaveOccurred(), "PVC %s must be removed when retentionPolicy=Delete", pvcName)
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		_, _ = fmt.Fprintf(
			GinkgoWriter,
			"MEASURED_DS24_LIFECYCLE_POLICY=PASS dl001=blocked_then_cleared "+
				"dl002=mutable_retention dl003=refused_then_adopted sentinel=4242\n",
		)
	})

	It("proves UC-DR live off-cluster archive, non-disruptive rehearsal & cutover recovery (DR-1..DR-9)", func() {
		By("provisioning dr-primary with DR posture=pilot-light, site-loss scope, and off-cluster S3 archiveStore")
		drReadyJP := "{.status.conditions[?(@.type=='DisasterRecoveryReady')].status}"
		rpoHealthyJP := "{.status.conditions[?(@.type=='RPOHealthy')].status}"

		primaryYAML := fmt.Sprintf(`apiVersion: database.terzo.io/v1alpha1
kind: Terzo
metadata:
  name: %s
  namespace: default
spec:
  image: %s
  imagePullPolicy: IfNotPresent
  usersSecretName: %s
  tlsSecretName: %s
  storage:
    size: 1Gi
  backup:
    archiveStore:
      url: %s
      endpoint: %s
      region: us-east-1
      credentialsSecretName: %s
      allowHTTP: true
  disasterRecovery:
    enabled: true
    posture: pilot-light
    disasterScope: site-loss
    siteName: eu-central-a
    secondarySiteName: eu-west-b
    targetRPOSeconds: 120
    targetRTOSeconds: 300
    drillCadence: monthly
    emergencySecretNames:
      - %s
      - %s
      - %s
`,
			drPrimaryName, operandImage, drUsersSecret, drTLSSecret,
			drArchiveURL, e2eS3Endpoint, drS3CredsSecret,
			drUsersSecret, drTLSSecret, drS3CredsSecret,
		)
		applyYAML(tempDir, "dr-primary.yaml", primaryYAML)

		Eventually(func(g Gomega) {
			g.Expect(drField(drPrimaryName, "{.status.phase}")).To(Equal("Ready"))
			g.Expect(drField(drPrimaryName, "{.status.disasterRecovery.enabled}")).To(Equal("true"))
			g.Expect(drField(drPrimaryName, "{.status.disasterRecovery.effectivePosture}")).To(Equal("pilot-light"))
			g.Expect(drField(drPrimaryName, "{.status.disasterRecovery.emergencyInputsVerified}")).To(Equal("true"))
			g.Expect(drField(drPrimaryName, "{.status.disasterRecovery.drillStatus}")).To(Equal("not-drilled"))
			g.Expect(drField(drPrimaryName, drReadyJP)).To(Equal("True"))
			g.Expect(drField(drPrimaryName, rpoHealthyJP)).To(Equal("True"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		primaryPodUIDBefore := kubectlJSONPath("pod", drPrimaryName+"-0", "{.metadata.uid}")
		Expect(primaryPodUIDBefore).NotTo(BeEmpty())

		By("seeding DRDB with DRMarker=9001 on dr-primary over live Arrow Flight SQL TLS")
		execFlightQuery(drPrimaryName, "", "create database "+strings.ToLower(drDBName))
		execFlightQuery(drPrimaryName, drDBName, "let DRMarker = 9001")
		Expect(execFlightQuery(drPrimaryName, drDBName, "query DRMarker")).To(Equal(int64(9001)))

		By("uploading an off-cluster DR backup of DRDB into the surviving S3 archive")
		bkpYAML := fmt.Sprintf(`apiVersion: database.terzo.io/v1alpha1
kind: TerzoBackup
metadata:
  name: %s
  namespace: default
spec:
  instanceName: %s
  databaseName: %s
  objectStore:
    url: %s
    endpoint: %s
    region: us-east-1
    credentialsSecretName: %s
    allowHTTP: true
`, drPrimaryBkpName, drPrimaryName, drDBName, drArchiveURL, e2eS3Endpoint, drS3CredsSecret)
		applyYAML(tempDir, "dr-backup.yaml", bkpYAML)
		Eventually(func(g Gomega) {
			g.Expect(kubectlJSONPath("terzobackup", drPrimaryBkpName, "{.status.phase}")).To(Equal("Succeeded"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		By("triggering a non-disruptive declarative DR rehearsal Job on live dr-primary (DR-4, DR-8)")
		rehearsalPatch := `{"spec":{"disasterRecovery":{"failover":{"mode":"rehearsal","sourceSite":"eu-central-a",` +
			`"targetDatabase":"DRDB","targetLatest":true,"initiatedBy":"dr-e2e","reason":"slice-31-live-drill"}}}}`
		_, err := utils.Run(exec.Command(
			"kubectl", "patch", terzoResource, drPrimaryName, "--type=merge", "-p", rehearsalPatch,
		))
		Expect(err).NotTo(HaveOccurred())

		var rehearsalRTO int64
		Eventually(func(g Gomega) {
			g.Expect(drField(drPrimaryName, "{.status.disasterRecovery.failoverPhase}")).To(Equal("Verified"))
			g.Expect(drField(drPrimaryName, "{.status.disasterRecovery.drillStatus}")).To(Equal("current"))
			g.Expect(drField(drPrimaryName, "{.status.disasterRecovery.lastDrillAt}")).NotTo(BeEmpty())
			g.Expect(drField(drPrimaryName, "{.status.disasterRecovery.nextDrillDueAt}")).NotTo(BeEmpty())
			g.Expect(drField(drPrimaryName, drReadyJP)).To(Equal("True"))
			rtoStr := drField(drPrimaryName, "{.status.disasterRecovery.observedRTOSeconds}")
			rto, parseErr := strconv.ParseInt(rtoStr, 10, 64)
			g.Expect(parseErr).NotTo(HaveOccurred())
			g.Expect(rto).To(BeNumerically(">=", 0))
			rehearsalRTO = rto
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		Expect(kubectlJSONPath("pod", drPrimaryName+"-0", "{.metadata.uid}")).To(
			Equal(primaryPodUIDBefore), "DR rehearsal must never restart live primary Pod",
		)

		By("provisioning pilot-light DR target dr-standby and proving suspend-gate + live DR cutover (DR-5, DR-6)")
		standbyYAML := fmt.Sprintf(`apiVersion: database.terzo.io/v1alpha1
kind: Terzo
metadata:
  name: %s
  namespace: default
spec:
  image: %s
  imagePullPolicy: IfNotPresent
  usersSecretName: %s
  tlsSecretName: %s
  storage:
    size: 1Gi
  backup:
    archiveStore:
      url: %s
      endpoint: %s
      region: us-east-1
      credentialsSecretName: %s
      allowHTTP: true
  disasterRecovery:
    enabled: true
    posture: pilot-light
    disasterScope: site-loss
    siteName: eu-west-b
    secondarySiteName: eu-central-a
    targetRPOSeconds: 120
    targetRTOSeconds: 300
    drillCadence: monthly
    emergencySecretNames:
      - %s
      - %s
      - %s
`,
			drStandbyName, operandImage, drUsersSecret, drTLSSecret,
			drArchiveURL, e2eS3Endpoint, drS3CredsSecret,
			drUsersSecret, drTLSSecret, drS3CredsSecret,
		)
		applyYAML(tempDir, "dr-standby.yaml", standbyYAML)
		Eventually(func(g Gomega) {
			g.Expect(drField(drStandbyName, "{.status.phase}")).To(Equal("Ready"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		// Trigger cutover while running: operator must hold in Validating and refuse live PVC overwrite.
		cutoverPatch := `{"spec":{"disasterRecovery":{"failover":{"mode":"cutover","sourceSite":"eu-central-a",` +
			`"targetDatabase":"DRDB","targetLatest":true,"initiatedBy":"dr-e2e","reason":"slice-31-live-cutover"}}}}`
		_, err = utils.Run(exec.Command(
			"kubectl", "patch", terzoResource, drStandbyName, "--type=merge", "-p", cutoverPatch,
		))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(drField(drStandbyName, "{.status.disasterRecovery.failoverPhase}")).To(Equal("Validating"))
			g.Expect(drField(drStandbyName, drReadyJP)).To(Equal("False"))
		}, time.Minute, time.Second).Should(Succeed())

		// Suspend dr-standby so cutover reconstructs data-dr-standby-0 safely.
		_, err = utils.Run(exec.Command(
			"kubectl", "patch", terzoResource, drStandbyName, "--type=merge", "-p", `{"spec":{"suspended":true}}`,
		))
		Expect(err).NotTo(HaveOccurred())

		var cutoverRTO int64
		Eventually(func(g Gomega) {
			g.Expect(drField(drStandbyName, "{.status.disasterRecovery.failoverPhase}")).To(Equal("CutoverReady"))
			g.Expect(drField(drStandbyName, "{.status.disasterRecovery.drillStatus}")).To(Equal("current"))
			rtoStr := drField(drStandbyName, "{.status.disasterRecovery.observedRTOSeconds}")
			rto, parseErr := strconv.ParseInt(rtoStr, 10, 64)
			g.Expect(parseErr).NotTo(HaveOccurred())
			g.Expect(rto).To(BeNumerically(">=", 0))
			cutoverRTO = rto
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		By("clearing failover trigger, unsuspending dr-standby, and verifying DRMarker=9001 over live Flight SQL TLS")
		_, err = utils.Run(exec.Command(
			"kubectl", "patch", terzoResource, drStandbyName, "--type=merge", "-p",
			`{"spec":{"suspended":false,"disasterRecovery":{"failover":{"mode":"none"}}}}`,
		))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(drField(drStandbyName, "{.status.phase}")).To(Equal("Ready"))
			g.Expect(drField(drStandbyName, "{.status.disasterRecovery.failoverPhase}")).To(Equal("Idle"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		val2 := execFlightQuery(drStandbyName, drDBName, "query DRMarker")
		Expect(val2).To(Equal(int64(9001)))

		_, _ = fmt.Fprintf(
			GinkgoWriter,
			"MEASURED_UC_DR_LIVE=PASS rehearsal_rto_s=%d cutover_rto_s=%d "+
				"primary_pod_preserved=true recovered_marker=%d\n",
			rehearsalRTO, cutoverRTO, val2,
		)
	})
})

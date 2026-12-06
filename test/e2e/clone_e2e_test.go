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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/fischerjulian/terzo-operator/test/utils"
)

const (
	fcmSourceName  = "fcm-source"
	fcmForkName    = "fcm-fork"
	fcmMigrateName = "fcm-migrate"
	fcmDBName      = "FCMDB"
	fcmBackupPVC   = "fcm-backups"
	fcmPVCBkpName  = "fcm-pvc-bkp"
	fcmS3BkpName   = "fcm-s3-bkp"
	fcmTLSSecret   = "fcm-e2e-tls"
	fcmUsersSecret = "fcm-e2e-users"
	fcmS3CredsSec  = "fcm-e2e-s3-creds"
	fcmArchiveURL  = "s3://terzo-fcm/source"
	fcmFlightUser  = "fcmadmin"
	fcmFlightPass  = "fcm-e2e-pass-32"
)

var _ = Describe("UC-FCM Live Fork, Clone & Migration", Ordered, func() {
	var (
		tempDir   string
		caCertPEM []byte
	)

	fcmField := func(name, jp string) string {
		return kubectlJSONPath(terzoResource, name, jp)
	}

	execFCMQuery := func(svc, db, query string) (int64, error) {
		pf, err := startServicePortForward(svc)
		if err != nil {
			return 0, err
		}
		defer pf.Stop()
		cli, err := dialFlightSQL(pf.addr, caCertPEM, svc+".default.svc")
		if err != nil {
			return 0, err
		}
		defer func() { _ = cli.Close() }()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		tok, _, err := cli.Handshake(ctx, fcmFlightUser, fcmFlightPass)
		if err != nil {
			return 0, err
		}
		res, err := cli.Execute(ctx, tok, db, 0, query)
		if err != nil {
			return 0, err
		}
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(query)), "query ") {
			return decodeScalarInt64(res)
		}
		return 0, nil
	}

	BeforeAll(func() {
		tempDir = GinkgoT().TempDir()
		caCertPEM = deployOperatorS3AndSecrets(
			tempDir, fcmTLSSecret, fcmUsersSecret, fcmS3CredsSec, fcmFlightUser, fcmFlightPass,
		)
	})

	AfterAll(func() {
		clearPatch := `{"spec":{"storage":{"retentionPolicy":"Delete"}}}`
		for _, inst := range []string{fcmForkName, fcmMigrateName, fcmSourceName} {
			// #nosec G204 -- fixed E2E cleanup constants.
			_, _ = utils.Run(exec.Command("kubectl", "patch", terzoResource, inst, "--type=merge", "-p", clearPatch))
		}
		for _, res := range [][]string{
			{"terzobackup", fcmPVCBkpName, fcmS3BkpName},
			{terzoResource, fcmForkName, fcmMigrateName, fcmSourceName},
			{"pvc", fcmBackupPVC},
			{kubectlSecretResource, fcmTLSSecret, fcmUsersSecret, fcmS3CredsSec},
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
			{kubectlGetVerb, "terzo,terzobackup,pods,pvc", "-A", "-o", kubectlOutputWide},
			{kubectlGetVerb, kubectlEventsResource, "-A", kubectlSortByLastTS},
			{kubectlLogsVerb, "-n", namespace, controllerManagerDeploy, kubectlTail120},
		} {
			out, _ := utils.Run(exec.Command("kubectl", args...)) // #nosec G204 -- fixed diagnostic commands
			_, _ = fmt.Fprintf(GinkgoWriter, "kubectl %v:\n%s\n", args, out)
		}
	})

	It("proves live branch-fork coexistence (backup-pvc) and migration cutover (object-store-pitr)", func() {
		By("provisioning TLS-secured source fcm-source and backup PVC fcm-backups")
		srcYAML := fmt.Sprintf(`apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: %s
  namespace: default
spec:
  accessModes: ["ReadWriteOnce"]
  resources:
    requests:
      storage: 1Gi
---
apiVersion: database.terzo.io/v1alpha1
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
`, fcmBackupPVC, fcmSourceName, operandImage, fcmUsersSecret, fcmTLSSecret,
			fcmArchiveURL, e2eS3Endpoint, fcmS3CredsSec)
		applyYAML(tempDir, "fcm-source.yaml", srcYAML)
		Eventually(func(g Gomega) {
			g.Expect(fcmField(fcmSourceName, "{.status.phase}")).To(Equal("Ready"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		By("seeding FCMDB with BranchMarker=7001 and MigrateMarker=8002 over live Flight SQL TLS")
		_, err := execFCMQuery(fcmSourceName, "", "create database "+strings.ToLower(fcmDBName))
		Expect(err).NotTo(HaveOccurred())
		_, err = execFCMQuery(fcmSourceName, fcmDBName, "let BranchMarker = 7001")
		Expect(err).NotTo(HaveOccurred())
		_, err = execFCMQuery(fcmSourceName, fcmDBName, "let MigrateMarker = 8002")
		Expect(err).NotTo(HaveOccurred())
		v1, err := execFCMQuery(fcmSourceName, fcmDBName, "query BranchMarker")
		Expect(err).NotTo(HaveOccurred())
		Expect(v1).To(Equal(int64(7001)))

		By("capturing both a PVC backup (fcm-pvc-bkp) and an off-cluster S3 DR backup (fcm-s3-bkp)")
		bkpsYAML := fmt.Sprintf(`apiVersion: database.terzo.io/v1alpha1
kind: TerzoBackup
metadata:
  name: %s
  namespace: default
spec:
  instanceName: %s
  storageClaimName: %s
  databaseName: %s
---
apiVersion: database.terzo.io/v1alpha1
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
`, fcmPVCBkpName, fcmSourceName, fcmBackupPVC, fcmDBName,
			fcmS3BkpName, fcmSourceName, fcmDBName, fcmArchiveURL, e2eS3Endpoint, fcmS3CredsSec)
		applyYAML(tempDir, "fcm-backups.yaml", bkpsYAML)
		Eventually(func(g Gomega) {
			g.Expect(kubectlJSONPath("terzobackup", fcmPVCBkpName, "{.status.phase}")).To(Equal("Succeeded"))
			g.Expect(kubectlJSONPath("terzobackup", fcmS3BkpName, "{.status.phase}")).To(Equal("Succeeded"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		By("proving FCM-3 compatibility guard blocks insecure branch-fork until TLS/auth match source")
		insecureForkYAML := fmt.Sprintf(`apiVersion: database.terzo.io/v1alpha1
kind: Terzo
metadata:
  name: %s
  namespace: default
spec:
  image: %s
  imagePullPolicy: IfNotPresent
  storage:
    size: 1Gi
  bootstrapFrom:
    mode: branch-fork
    posture: side-by-side
    transferPath: backup-pvc
    sourceInstanceName: %s
    backupName: %s
    initiatedBy: fcm-e2e
    reason: slice-32-branch-fork
`, fcmForkName, operandImage, fcmSourceName, fcmPVCBkpName)
		applyYAML(tempDir, "fcm-fork-insecure.yaml", insecureForkYAML)
		bootReasonJP := "{.status.conditions[?(@.type=='BootstrapReady')].reason}"
		bootStatusJP := "{.status.conditions[?(@.type=='BootstrapReady')].status}"
		Eventually(func(g Gomega) {
			g.Expect(fcmField(fcmForkName, bootStatusJP)).To(Equal("False"))
			g.Expect(fcmField(fcmForkName, bootReasonJP)).To(Equal("BootstrapCompatibilityBlocked"))
		}, time.Minute, time.Second).Should(Succeed())

		By("matching TLS/auth on fcm-fork and proving live side-by-side isolation over Flight SQL TLS")
		patchAuth := fmt.Sprintf(`{"spec":{"usersSecretName":%q,"tlsSecretName":%q}}`, fcmUsersSecret, fcmTLSSecret)
		// #nosec G204 -- fixed E2E secret names.
		_, err = utils.Run(exec.Command("kubectl", "patch", terzoResource, fcmForkName, "--type=merge", "-p", patchAuth))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(fcmField(fcmForkName, "{.status.phase}")).To(Equal("Ready"))
			g.Expect(fcmField(fcmForkName, "{.status.bootstrap.phase}")).To(Equal("Ready"))
			g.Expect(fcmField(fcmForkName, "{.status.bootstrap.verified}")).To(Equal("true"))
			g.Expect(fcmField(fcmForkName, "{.status.bootstrap.sourcePosture}")).To(Equal("coexisting-active"))
			g.Expect(fcmField(fcmForkName, bootStatusJP)).To(Equal("True"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		forkMarker, err := execFCMQuery(fcmForkName, fcmDBName, "query BranchMarker")
		Expect(err).NotTo(HaveOccurred())
		Expect(forkMarker).To(Equal(int64(7001)))

		_, err = execFCMQuery(fcmForkName, fcmDBName, "let ForkOnly = 9999")
		Expect(err).NotTo(HaveOccurred())
		forkOnlyVal, err := execFCMQuery(fcmForkName, fcmDBName, "query ForkOnly")
		Expect(err).NotTo(HaveOccurred())
		Expect(forkOnlyVal).To(Equal(int64(9999)))

		// Source must remain unaffected and NOT see ForkOnly (FCM-2 side-by-side isolation).
		_, srcMissingErr := execFCMQuery(fcmSourceName, fcmDBName, "query ForkOnly")
		Expect(srcMissingErr).To(HaveOccurred(), "source must stay isolated from branch-fork mutations")

		By("provisioning migration target fcm-migrate via object-store-pitr with posture=cutover")
		migYAML := fmt.Sprintf(`apiVersion: database.terzo.io/v1alpha1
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
  bootstrapFrom:
    mode: migration
    posture: cutover
    transferPath: object-store-pitr
    sourceInstanceName: %s
    sourceRetentionPolicy: suspend-on-cutover
    pointInTime:
      databaseName: %s
      targetLatest: true
    initiatedBy: fcm-e2e
    reason: slice-32-live-migration
`, fcmMigrateName, operandImage, fcmUsersSecret, fcmTLSSecret, fcmSourceName, fcmDBName)
		applyYAML(tempDir, "fcm-migrate.yaml", migYAML)

		Eventually(func(g Gomega) {
			g.Expect(fcmField(fcmMigrateName, "{.status.phase}")).To(Equal("Ready"))
			g.Expect(fcmField(fcmMigrateName, "{.status.bootstrap.phase}")).To(Equal("Ready"))
			g.Expect(fcmField(fcmMigrateName, "{.status.bootstrap.verified}")).To(Equal("true"))
			g.Expect(fcmField(fcmMigrateName, "{.status.bootstrap.cutoverState}")).To(Equal("awaiting-approval"))
			g.Expect(fcmField(fcmMigrateName, bootStatusJP)).To(Equal("True"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		migMarker, err := execFCMQuery(fcmMigrateName, fcmDBName, "query MigrateMarker")
		Expect(err).NotTo(HaveOccurred())
		Expect(migMarker).To(Equal(int64(8002)))

		By("proving kube-apiserver CEL rejects bootstrapFrom.mode mutation while allowing cutoverApproved=true")
		_, celErr := utils.Run(exec.Command(
			"kubectl", "patch", terzoResource, fcmMigrateName,
			"--type=merge", "-p", `{"spec":{"bootstrapFrom":{"mode":"branch-fork"}}}`,
		))
		Expect(celErr).To(HaveOccurred(), "CEL must reject bootstrapFrom.mode mutation")

		_, err = utils.Run(exec.Command(
			"kubectl", "patch", terzoResource, fcmMigrateName,
			"--type=merge", "-p", `{"spec":{"bootstrapFrom":{"cutoverApproved":true}}}`,
		))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			g.Expect(fcmField(fcmMigrateName, "{.status.bootstrap.phase}")).To(Equal("CutoverComplete"))
			g.Expect(fcmField(fcmMigrateName, "{.status.bootstrap.cutoverState}")).To(Equal("completed"))
			g.Expect(fcmField(fcmMigrateName, "{.status.bootstrap.sourcePosture}")).To(Equal("suspended-on-cutover"))
			g.Expect(fcmField(fcmSourceName, "{.status.phase}")).To(Equal("Suspended"))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		migAfterCutover, err := execFCMQuery(fcmMigrateName, fcmDBName, "query MigrateMarker")
		Expect(err).NotTo(HaveOccurred())
		Expect(migAfterCutover).To(Equal(int64(8002)))

		_, _ = fmt.Fprintf(
			GinkgoWriter,
			"MEASURED_UC_FCM_LIVE=PASS fork_marker=%d fork_only=%d source_isolated=true "+
				"migrate_marker=%d cutover=completed source_suspended=true\n",
			forkMarker, forkOnlyVal, migAfterCutover,
		)
	})
})

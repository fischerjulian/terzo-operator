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
	mwmClusterName  = "terzo-mwm-e2e"
	mwmInstanceName = "mwm-db"
	mwmDBName       = "MWMDB"
	mwmBackupPVC    = "mwm-backups"
	mwmSchedName    = "mwm-coord-sched"
)

var _ = Describe("UC-MWM Live Maintenance Window", Ordered, func() {
	var env singleNodeKindEnv

	BeforeAll(func() {
		env = bootstrapSingleNodeKindWithOperator(mwmClusterName, "kube-mwm.yaml")
		// Tag the already-loaded local operand image as operandUpgradeImage inside Kind containerd
		// so image rollouts and rollbacks resolve instantaneously offline.
		nodeName := mwmClusterName + "-control-plane"
		// #nosec G204 -- fixed disposable Kind node and test operand image tags.
		_, err := utils.Run(exec.Command(
			"docker", "exec", nodeName, "ctr", "-n", "k8s.io", "images", "tag", "--force",
			operandImage, operandUpgradeImage,
		))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kind", "delete", "cluster", "--name", mwmClusterName))
	})

	It("proves closed-window deferral, audited security-override, window-open dispatch & backup coordination", func() {
		kubeCfg := env.kubeCfg
		tempDir := env.tempDir
		caCertPEM := env.caCertPEM
		terzoRef := env.terzoRef

		terzoField := func(jp string) string {
			return kctlJSONPath(kubeCfg, "default", "terzo", mwmInstanceName, jp)
		}
		podUID := func() string {
			return kctlJSONPath(kubeCfg, "default", "pod", mwmInstanceName+"-0", "{.metadata.uid}")
		}
		stsImage := func() string {
			return kctlJSONPath(kubeCfg, "default", "statefulset", mwmInstanceName,
				"{.spec.template.spec.containers[0].image}")
		}
		assertSentinel := func(expected int64) {
			pf, pfErr := startServicePortForwardWithKubeconfig(kubeCfg, mwmInstanceName)
			Expect(pfErr).NotTo(HaveOccurred())
			defer pf.Stop()
			cl, dialErr := dialFlightSQL(pf.addr, caCertPEM, mwmInstanceName+".default.svc")
			Expect(dialErr).NotTo(HaveOccurred())
			defer func() { _ = cl.Close() }()
			qCtx, qCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer qCancel()
			tok, _, hsErr := cl.Handshake(qCtx, haFlightUser, haFlightPass)
			Expect(hsErr).NotTo(HaveOccurred())
			res, execErr := cl.Execute(qCtx, tok, mwmDBName, 0, "query MwmSentinel")
			Expect(execErr).NotTo(HaveOccurred())
			val, decErr := decodeScalarInt64(res)
			Expect(decErr).NotTo(HaveOccurred())
			Expect(val).To(Equal(expected))
		}

		By("provisioning TLS-secured mwm-db with a closed maintenance window (12h offset in UTC)")
		_, err := utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeCfg, "create", "secret", "tls", "mwm-tls",
			"--cert="+env.certPath, "--key="+env.keyPath,
		))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeCfg, "create", "secret", "generic", "mwm-users",
			"--from-file=users.txt="+env.usersPath,
		))
		Expect(err).NotTo(HaveOccurred())

		closedHour := (time.Now().UTC().Hour() + 12) % 24
		closedSchedule := fmt.Sprintf("0 %d * * *", closedHour)
		setupYAML := fmt.Sprintf(`apiVersion: v1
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
  usersSecretName: mwm-users
  tlsSecretName: mwm-tls
  storage:
    size: 1Gi
  maintenanceWindow:
    enabled: true
    schedule: %q
    timeZone: "UTC"
    durationMinutes: 30
    blockScheduledBackups: true
`, mwmBackupPVC, mwmInstanceName, terzoRef, closedSchedule)
		applyYAMLWithKubeconfig(kubeCfg, tempDir, "mwm-setup.yaml", setupYAML)

		Eventually(func(g Gomega) {
			g.Expect(terzoField("{.status.phase}")).To(Equal("Ready"))
			g.Expect(terzoField("{.status.maintenanceWindow.enabled}")).To(Equal("true"))
			g.Expect(terzoField("{.status.maintenanceWindow.windowOpen}")).To(Equal("false"))
			g.Expect(terzoField("{.status.maintenanceWindow.nextWindowStart}")).NotTo(BeEmpty())
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		initialUID := podUID()
		Expect(initialUID).NotTo(BeEmpty())

		By("seeding MWMDB with MwmSentinel=101 over live Flight SQL TLS")
		pfSeed, err := startServicePortForwardWithKubeconfig(kubeCfg, mwmInstanceName)
		Expect(err).NotTo(HaveOccurred())
		seedClient, err := dialFlightSQL(pfSeed.addr, caCertPEM, mwmInstanceName+".default.svc")
		Expect(err).NotTo(HaveOccurred())
		seedCtx, seedCancel := context.WithTimeout(context.Background(), 30*time.Second)
		seedTok, _, err := seedClient.Handshake(seedCtx, haFlightUser, haFlightPass)
		Expect(err).NotTo(HaveOccurred())
		_, err = seedClient.Execute(seedCtx, seedTok, "", 0, "create database "+strings.ToLower(mwmDBName))
		Expect(err).NotTo(HaveOccurred())
		_, err = seedClient.Execute(seedCtx, seedTok, mwmDBName, 0, "let MwmSentinel = 101")
		Expect(err).NotTo(HaveOccurred())
		seedCancel()
		_ = seedClient.Close()
		pfSeed.Stop()

		By("Phase 1 (MWM-3/MWM-6): patching spec.image while closed defers rollout with zero restart")
		_, err = utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeCfg, "patch", "terzo", mwmInstanceName,
			"--type=merge", "-p", fmt.Sprintf(`{"spec":{"image":%q}}`, operandUpgradeImage),
		))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			g.Expect(terzoField("{.status.conditions[?(@.type=='MaintenanceDeferred')].status}")).To(Equal("True"))
			g.Expect(terzoField("{.status.conditions[?(@.type=='Available')].status}")).To(Equal("True"))
			g.Expect(terzoField("{.status.effectiveImage}")).To(Equal(terzoRef))
			g.Expect(terzoField("{.status.maintenanceWindow.pendingOperations[0].class}")).To(Equal("image-upgrade"))
			g.Expect(terzoField("{.status.maintenanceWindow.pendingOperations[0].waitingSince}")).NotTo(BeEmpty())
		}, 1*time.Minute, time.Second).Should(Succeed())

		Expect(stsImage()).To(Equal(terzoRef), "deferred image upgrade must not leak to live StatefulSet")
		Expect(podUID()).To(Equal(initialUID), "deferred image upgrade must not restart live Pod")
		assertSentinel(101)
		_, _ = fmt.Fprintf(
			GinkgoWriter,
			"MEASURED_MWM_DEFERRAL=PASS pending=image-upgrade pod_uid=%s unchanged=true\n",
			initialUID,
		)

		By("Phase 2 (MWM-4/MWM-5): explicit security-override dispatches immediately and records audit trail")
		curGen, err := strconv.ParseInt(terzoField("{.metadata.generation}"), 10, 64)
		Expect(err).NotTo(HaveOccurred())
		overridePatch := fmt.Sprintf(
			`{"spec":{"maintenanceWindow":{"override":{"class":"security-override",`+
				`"reason":"CVE-2026-99999 KEV patch","actor":"secops","generation":%d}}}}`,
			curGen+1,
		)
		_, err = utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeCfg, "patch", "terzo", mwmInstanceName,
			"--type=merge", "-p", overridePatch,
		))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			g.Expect(stsImage()).To(Equal(operandUpgradeImage))
			g.Expect(terzoField("{.status.phase}")).To(Equal("Ready"))
			g.Expect(terzoField("{.status.effectiveImage}")).To(Equal(operandUpgradeImage))
			g.Expect(terzoField("{.status.maintenanceWindow.windowOpen}")).To(Equal("false"))
			g.Expect(terzoField("{.status.maintenanceWindow.pendingOperations}")).To(BeEmpty())
			g.Expect(terzoField("{.status.maintenanceWindow.overrideAuditTrail[0].class}")).To(Equal("security-override"))
			g.Expect(terzoField("{.status.maintenanceWindow.overrideAuditTrail[0].actor}")).To(Equal("secops"))
			g.Expect(podUID()).NotTo(Equal(initialUID))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		afterOverrideUID := podUID()
		assertSentinel(101)
		_, _ = fmt.Fprintf(
			GinkgoWriter,
			"MEASURED_MWM_OVERRIDE=PASS class=security-override actor=secops old_uid=%s new_uid=%s\n",
			initialUID, afterOverrideUID,
		)

		By("Phase 3 (MWM-9): deferring rollback then shifting window open dispatches automatically")
		_, err = utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeCfg, "patch", "terzo", mwmInstanceName,
			"--type=merge", "-p", fmt.Sprintf(`{"spec":{"image":%q}}`, terzoRef),
		))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			g.Expect(terzoField("{.status.conditions[?(@.type=='MaintenanceDeferred')].status}")).To(Equal("True"))
			g.Expect(terzoField("{.status.maintenanceWindow.pendingOperations[0].class}")).To(Equal("image-upgrade"))
		}, 1*time.Minute, time.Second).Should(Succeed())
		Expect(stsImage()).To(Equal(operandUpgradeImage))
		Expect(podUID()).To(Equal(afterOverrideUID))

		// Update schedule to an immediately active window (MWM-9 non-disruptive re-evaluation).
		_, err = utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeCfg, "patch", "terzo", mwmInstanceName,
			"--type=merge", "-p", `{"spec":{"maintenanceWindow":{"schedule":"*/1 * * * *","durationMinutes":10}}}`,
		))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			g.Expect(terzoField("{.status.maintenanceWindow.windowOpen}")).To(Equal("true"))
			g.Expect(stsImage()).To(Equal(terzoRef))
			g.Expect(terzoField("{.status.phase}")).To(Equal("Ready"))
			g.Expect(terzoField("{.status.effectiveImage}")).To(Equal(terzoRef))
			g.Expect(terzoField("{.status.maintenanceWindow.pendingOperations}")).To(BeEmpty())
			g.Expect(podUID()).NotTo(Equal(afterOverrideUID))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		afterWindowUID := podUID()
		assertSentinel(101)
		_, _ = fmt.Fprintf(
			GinkgoWriter,
			"MEASURED_MWM_WINDOW_OPEN_DISPATCH=PASS old_uid=%s new_uid=%s sentinel=101\n",
			afterOverrideUID, afterWindowUID,
		)

		By("Phase 4 (MWM-7): TerzoBackupSchedule defers scheduled backups while maintenance window is open")
		coordYAML := fmt.Sprintf(`apiVersion: database.terzo.io/v1alpha1
kind: TerzoBackupSchedule
metadata:
  name: %s
  namespace: default
spec:
  instanceName: %s
  schedule: "*/1 * * * *"
  timeZone: "UTC"
  backupTemplate:
    storageClaimName: %s
    databaseName: %s
`, mwmSchedName, mwmInstanceName, mwmBackupPVC, mwmDBName)
		applyYAMLWithKubeconfig(kubeCfg, tempDir, "mwm-coord-sched.yaml", coordYAML)

		Eventually(func(g Gomega) {
			reason := kctlJSONPath(kubeCfg, "default", "terzobackupschedule", mwmSchedName,
				"{.status.conditions[?(@.type=='Degraded')].reason}")
			g.Expect(reason).To(Equal("MaintenanceWindowActive"))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		backupsOut, err := utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeCfg, "get", "terzobackups",
			"-l", "database.terzo.io/backup-schedule="+mwmSchedName, "-o", "name",
		))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(backupsOut)).To(BeEmpty(), "no TerzoBackup may launch while window is open")
		_, _ = fmt.Fprintf(
			GinkgoWriter,
			"MEASURED_MWM_BACKUP_COORDINATION=PASS reason=MaintenanceWindowActive launched_backups=0\n",
		)
	})
})

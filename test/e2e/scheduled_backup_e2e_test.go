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
	schedClusterName  = "terzo-sched-e2e"
	schedInstanceName = "sched-db"
	schedDBName       = "SCHEDDB"
	schedBackupPVC    = "sched-backups"
	schedName         = "sched-every-min"
)

var _ = Describe("UC-SBK Live Scheduled Backup", Ordered, func() {
	var env singleNodeKindEnv

	BeforeAll(func() {
		env = bootstrapSingleNodeKindWithOperator(schedClusterName, "kube-sched.yaml")
	})

	AfterAll(func() {
		_, _ = utils.Run(exec.Command("kind", "delete", "cluster", "--name", schedClusterName))
	})

	It("proves recurring wall-clock backups, freshness, retention pruning, pause & live restore (SBK-1..SBK-9)", func() {
		kubeCfg := env.kubeCfg
		tempDir := env.tempDir
		caCertPEM := env.caCertPEM
		certPath := env.certPath
		keyPath := env.keyPath
		usersPath := env.usersPath
		terzoRef := env.terzoRef

		By("provisioning TLS-secured Terzo instance sched-db and backup PVC")
		_, err := utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeCfg, "create", "secret", "tls", "sched-tls",
			"--cert="+certPath, "--key="+keyPath,
		))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeCfg, "create", "secret", "generic", "sched-users",
			"--from-file=users.txt="+usersPath,
		))
		Expect(err).NotTo(HaveOccurred())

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
  usersSecretName: sched-users
  tlsSecretName: sched-tls
  storage:
    size: 1Gi
`, schedBackupPVC, schedInstanceName, terzoRef)
		applyYAMLWithKubeconfig(kubeCfg, tempDir, "sched-setup.yaml", setupYAML)
		Eventually(func(g Gomega) {
			g.Expect(kctlJSONPath(kubeCfg, "default", "terzo", schedInstanceName, "{.status.phase}")).To(Equal("Ready"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		By("seeding SCHEDDB with CronMarker1=111 over live Flight SQL TLS")
		pf, err := startServicePortForwardWithKubeconfig(kubeCfg, schedInstanceName)
		Expect(err).NotTo(HaveOccurred())
		adminClient, err := dialFlightSQL(pf.addr, caCertPEM, schedInstanceName+".default.svc")
		Expect(err).NotTo(HaveOccurred())
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		tok, _, err := adminClient.Handshake(ctx, haFlightUser, haFlightPass)
		Expect(err).NotTo(HaveOccurred())
		_, err = adminClient.Execute(ctx, tok, "", 0, "create database "+strings.ToLower(schedDBName))
		Expect(err).NotTo(HaveOccurred())
		_, err = adminClient.Execute(ctx, tok, schedDBName, 0, "let CronMarker1 = 111")
		Expect(err).NotTo(HaveOccurred())
		cancel()

		By("creating TerzoBackupSchedule (*/1 * * * *, retention=2, deletionPolicy=Delete)")
		schedYAML := fmt.Sprintf(`apiVersion: database.terzo.io/v1alpha1
kind: TerzoBackupSchedule
metadata:
  name: %s
  namespace: default
spec:
  instanceName: %s
  schedule: "*/1 * * * *"
  timeZone: "UTC"
  concurrencyPolicy: Forbid
  backupTemplate:
    storageClaimName: %s
    databaseName: %s
    deletionPolicy: Delete
  retention:
    successfulBackupsHistoryLimit: 2
    failedBackupsHistoryLimit: 2
`, schedName, schedInstanceName, schedBackupPVC, schedDBName)
		applyYAMLWithKubeconfig(kubeCfg, tempDir, "sched-cr.yaml", schedYAML)

		schedField := func(jp string) string {
			return kctlJSONPath(kubeCfg, "default", "terzobackupschedule", schedName, jp)
		}

		By("waiting for scheduled Run #1 on the live minute boundary and verifying Fresh=True")
		var run1Name string
		Eventually(func(g Gomega) {
			name := schedField("{.status.lastSuccessfulBackupName}")
			g.Expect(name).NotTo(BeEmpty())
			g.Expect(schedField("{.status.phase}")).To(Equal("Active"))
			g.Expect(schedField("{.status.conditions[?(@.type=='Fresh')].status}")).To(Equal("True"))
			g.Expect(schedField("{.status.nextScheduleTime}")).NotTo(BeEmpty())
			run1Name = name
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		By("writing CronMarker2=222 and waiting for scheduled Run #2")
		ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Second)
		_, err = adminClient.Execute(ctx2, tok, schedDBName, 0, "let CronMarker2 = 222")
		Expect(err).NotTo(HaveOccurred())
		cancel2()

		var run2Name string
		Eventually(func(g Gomega) {
			name := schedField("{.status.lastSuccessfulBackupName}")
			g.Expect(name).NotTo(BeEmpty())
			g.Expect(name).NotTo(Equal(run1Name))
			g.Expect(schedField("{.status.retainedSuccessful}")).To(Equal("2"))
			run2Name = name
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		By("writing CronMarker3=333 and waiting for Run #3 to prune Run #1 (SBK-6)")
		ctx3, cancel3 := context.WithTimeout(context.Background(), 20*time.Second)
		_, err = adminClient.Execute(ctx3, tok, schedDBName, 0, "let CronMarker3 = 333")
		Expect(err).NotTo(HaveOccurred())
		cancel3()

		var run3Name string
		Eventually(func(g Gomega) {
			name := schedField("{.status.lastSuccessfulBackupName}")
			g.Expect(name).NotTo(BeEmpty())
			g.Expect(name).NotTo(Equal(run2Name))
			pruned, parseErr := strconv.Atoi(schedField("{.status.prunedCount}"))
			g.Expect(parseErr).NotTo(HaveOccurred())
			g.Expect(pruned).To(BeNumerically(">=", 1))
			g.Expect(schedField("{.status.lastPrunedBackup}")).To(Equal(run1Name))
			g.Expect(schedField("{.status.retainedSuccessful}")).To(Equal("2"))
			run3Name = name
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		Eventually(func(g Gomega) {
			_, getErr := utils.Run(exec.Command("kubectl", "--kubeconfig", kubeCfg, "get", "terzobackup", run1Name))
			g.Expect(getErr).To(HaveOccurred(), "pruned TerzoBackup %s must be removed after cleanup Job", run1Name)
		}, 2*time.Minute, 2*time.Second).Should(Succeed())
		_, _ = fmt.Fprintf(
			GinkgoWriter,
			"MEASURED_SCHEDULED_BACKUP_CADENCE=PASS run1=%s run2=%s run3=%s pruned=%s retained=2\n",
			run1Name, run2Name, run3Name, run1Name,
		)

		By("pausing TerzoBackupSchedule (SBK-3) and verifying Paused phase + cleared NextScheduleTime")
		_, err = utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeCfg, "patch", "terzobackupschedule", schedName,
			"--type=merge", "-p", `{"spec":{"suspended":true}}`,
		))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(schedField("{.status.phase}")).To(Equal("Paused"))
			g.Expect(schedField("{.status.nextScheduleTime}")).To(BeEmpty())
			g.Expect(schedField("{.status.conditions[?(@.type=='ScheduleActive')].reason}")).To(Equal("SchedulePaused"))
		}, 1*time.Minute, 2*time.Second).Should(Succeed())
		_, _ = fmt.Fprintf(GinkgoWriter, "MEASURED_SCHEDULED_BACKUP_PAUSE=PASS phase=Paused\n")

		By("deliberately dropping CronMarker3, restoring from latest scheduled backup, and proving data recovery")
		ctxDel, cancelDel := context.WithTimeout(context.Background(), 20*time.Second)
		_, err = adminClient.Execute(ctxDel, tok, schedDBName, 0, "delete CronMarker3")
		Expect(err).NotTo(HaveOccurred())
		_, queryGoneErr := adminClient.Execute(ctxDel, tok, schedDBName, 0, "query CronMarker3")
		Expect(queryGoneErr).To(HaveOccurred(), "CronMarker3 must be deleted before restore proof")
		cancelDel()
		_ = adminClient.Close()
		pf.Stop()

		_, err = utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeCfg, "patch", "terzo", schedInstanceName,
			"--type=merge", "-p", `{"spec":{"suspended":true}}`,
		))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(kctlJSONPath(kubeCfg, "default", "terzo", schedInstanceName, "{.status.phase}")).To(Equal("Suspended"))
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		restoreYAML := fmt.Sprintf(`apiVersion: database.terzo.io/v1alpha1
kind: TerzoRestore
metadata:
  name: sched-restore-run3
  namespace: default
spec:
  instanceName: %s
  backupName: %s
`, schedInstanceName, run3Name)
		applyYAMLWithKubeconfig(kubeCfg, tempDir, "sched-restore.yaml", restoreYAML)
		Eventually(func(g Gomega) {
			phase := kctlJSONPath(kubeCfg, "default", "terzorestore", "sched-restore-run3", "{.status.phase}")
			g.Expect(phase).To(Equal("Succeeded"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		_, err = utils.Run(exec.Command(
			"kubectl", "--kubeconfig", kubeCfg, "patch", "terzo", schedInstanceName,
			"--type=merge", "-p", `{"spec":{"suspended":false}}`,
		))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(kctlJSONPath(kubeCfg, "default", "terzo", schedInstanceName, "{.status.phase}")).To(Equal("Ready"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		pf2, err := startServicePortForwardWithKubeconfig(kubeCfg, schedInstanceName)
		Expect(err).NotTo(HaveOccurred())
		defer pf2.Stop()
		verifyClient, err := dialFlightSQL(pf2.addr, caCertPEM, schedInstanceName+".default.svc")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = verifyClient.Close() }()
		vCtx, vCancel := context.WithTimeout(context.Background(), 30*time.Second)
		vTok, _, err := verifyClient.Handshake(vCtx, haFlightUser, haFlightPass)
		Expect(err).NotTo(HaveOccurred())
		res, err := verifyClient.Execute(vCtx, vTok, schedDBName, 0, "query CronMarker3")
		Expect(err).NotTo(HaveOccurred())
		val, err := decodeScalarInt64(res)
		Expect(err).NotTo(HaveOccurred())
		Expect(val).To(Equal(int64(333)))
		vCancel()

		_, _ = fmt.Fprintf(
			GinkgoWriter,
			"MEASURED_SCHEDULED_BACKUP_RESTORE=PASS restored_from=%s cron_marker_3=%d\n",
			run3Name, val,
		)
	})
})

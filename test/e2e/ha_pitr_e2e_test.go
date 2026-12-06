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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/fischerjulian/terzo-operator/test/utils"
)

const (
	kubectlGetVerb          = "get"
	kubectlDeleteVerb       = "delete"
	kubectlEventsResource   = "events"
	kubectlSecretResource   = "secret"
	kubectlOutputWide       = "wide"
	kubectlSortByLastTS     = "--sort-by=.lastTimestamp"
	kubectlTail120          = "--tail=120"
	controllerManagerDeploy = "deployment/terzo-operator-controller-manager"
	terzoResource           = "terzo"
	haClusterName           = "ha-e2e"
	haFlightUser            = "alice"
	haFlightPass            = "e2e-pass-75"
	haDBName                = "HAE2E"
	haTLSSecret             = "ha-e2e-tls"
	haMTLSSecret            = "ha-e2e-mtls"
	haUsersSecret           = "ha-e2e-users"
	haS3CredsSecret         = "ha-e2e-s3-creds"
	haArchiveURL            = "s3://terzo-pitr/e2e"
	pitrTargetName          = "pitr-rec"
	witnessCluster          = "wit-e2e"
)

var _ = Describe("HA, Fault-Injection & PITR E2E (UC-CHA / UC-PITR)", Ordered, func() {
	var (
		tempDir           string
		caCertPEM         []byte
		statelessToken    string
		preDropTimestamp  string
		partitionedNode   string
		stoppedWorkerNode string
	)

	BeforeAll(func() {
		tempDir = GinkgoT().TempDir()

		By("deploying the controller manager from config/default onto the control-plane node")
		_, err := utils.Run(exec.Command("make", "deploy", fmt.Sprintf("IMG=%s", projectImage)))
		Expect(err).NotTo(HaveOccurred())
		pinDeploymentToControlPlane(namespace, "terzo-operator-controller-manager")

		By("building and deploying the hermetic in-cluster S3 archive endpoint")
		Expect(buildAndDeployHermeticS3(tempDir)).To(Succeed())
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command(
				"kubectl", "get", "deployment", e2eS3ServiceName,
				"-o", "jsonpath={.status.readyReplicas}",
			))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal("1"))
		}, 2*time.Minute, time.Second).Should(Succeed())

		By("generating real ECDSA CA + mTLS certificates and Argon2id users.txt")
		var caPath, certPath, keyPath string
		caPath, certPath, keyPath, caCertPEM = writeClusterMTLSBundle(tempDir)
		usersPath := generateUsersFileWithOperand(tempDir, operandImage, haFlightUser, haFlightPass)

		// #nosec G204 -- paths are generated inside Ginkgo TempDir.
		_, err = utils.Run(exec.Command(
			"kubectl", "create", "secret", "tls", haTLSSecret,
			"--cert="+certPath, "--key="+keyPath,
		))
		Expect(err).NotTo(HaveOccurred())
		// #nosec G204 -- paths are generated inside Ginkgo TempDir.
		_, err = utils.Run(exec.Command(
			"kubectl", "create", "secret", "generic", haMTLSSecret,
			"--from-file=ca.crt="+caPath,
			"--from-file=tls.crt="+certPath,
			"--from-file=tls.key="+keyPath,
		))
		Expect(err).NotTo(HaveOccurred())
		// #nosec G204 -- usersPath is generated inside Ginkgo TempDir.
		_, err = utils.Run(exec.Command(
			"kubectl", "create", "secret", "generic", haUsersSecret,
			"--from-file=users.txt="+usersPath,
		))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command(
			"kubectl", "create", "secret", "generic", haS3CredsSecret,
			"--from-literal=AWS_ACCESS_KEY_ID=e2e-ak",
			"--from-literal=AWS_SECRET_ACCESS_KEY=e2e-sk",
		))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		if partitionedNode != "" {
			healWorkerPartition(partitionedNode)
		}
		if stoppedWorkerNode != "" {
			// #nosec G204 -- disposable Kind worker node cleanup.
			_, _ = utils.Run(exec.Command("docker", "start", stoppedWorkerNode))
		}
		for _, res := range [][]string{
			{"terzorestore", "pitr-rec-rst"},
			{terzoResource, pitrTargetName},
			{terzoResource, witnessCluster},
			{terzoResource, haClusterName},
			{kubectlSecretResource, haTLSSecret, haMTLSSecret, haUsersSecret, haS3CredsSecret},
		} {
			args := append([]string{kubectlDeleteVerb}, res...)
			args = append(args, "--ignore-not-found=true")
			_, _ = utils.Run(exec.Command("kubectl", args...)) // #nosec G204 -- fixed resource cleanup constants
		}
		deleteHermeticS3()
		_, _ = utils.Run(exec.Command("make", "undeploy", "ignore-not-found=true"))
	})

	AfterEach(func() {
		if !CurrentSpecReport().Failed() {
			return
		}
		for _, args := range [][]string{
			{kubectlGetVerb, "nodes", "--show-labels"},
			{kubectlGetVerb, "terzo,terzobackup,terzorestore,pods,svc,jobs", "-A", "-o", kubectlOutputWide},
			{kubectlGetVerb, kubectlEventsResource, "-A", kubectlSortByLastTS},
			{kubectlLogsVerb, haClusterName + "-0", "--tail=80"},
			{kubectlLogsVerb, haClusterName + "-1", "--tail=80"},
			{kubectlLogsVerb, "-n", namespace, controllerManagerDeploy, kubectlTail120},
		} {
			out, _ := utils.Run(exec.Command("kubectl", args...)) // #nosec G204 -- fixed diagnostic commands
			_, _ = fmt.Fprintf(GinkgoWriter, "kubectl %v:\n%s\n", args, out)
		}
	})

	It("runs 3-Node Multi-AZ mTLS HA, Flight SQL RYOW, Pod-Kill, Partition, Node-Loss & Switchover upgrade", func() {
		By("creating a 3-Pod full-mTLS HA cluster (antiAffinity: hard) with 2 elastic workers and Standby S3 archiving")
		haManifest := fmt.Sprintf(`apiVersion: database.terzo.io/v1alpha1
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
  highAvailability:
    enabled: true
    replicas: 3
    syncMode: sync
    minSyncStandbys: 1
    synchronousCommit: flush
    syncPolicy: strict
    groupCommitMs: 5
    tlsSecretName: %s
    antiAffinity: hard
  workers:
    replicas: 2
  backup:
    archiveStore:
      url: %s
      endpoint: %s
      region: us-east-1
      credentialsSecretName: %s
      allowHTTP: true
    archiveIntervalMs: 500
    baseBackupIntervalSecs: 0
    standbyOnly: true
`, haClusterName, operandImage, haUsersSecret, haTLSSecret, haMTLSSecret, haArchiveURL, e2eS3Endpoint, haS3CredsSecret)
		applyYAML(tempDir, "ha-e2e.yaml", haManifest)

		var primaryPod string
		var initialEpoch int64
		Eventually(func(g Gomega) {
			phase := kubectlJSONPath("terzo", haClusterName, "{.status.phase}")
			readyReps := kubectlJSONPath("terzo", haClusterName, "{.status.readyReplicas}")
			readyWorkers := kubectlJSONPath("terzo", haClusterName, "{.status.readyWorkers}")
			primaryPod = kubectlJSONPath("terzo", haClusterName, "{.status.primaryPod}")
			standbys := kubectlJSONPath("terzo", haClusterName, "{.status.standbyPods}")
			epStr := kubectlJSONPath("terzo", haClusterName, "{.status.epoch}")
			ep, _ := strconv.ParseInt(epStr, 10, 64)
			initialEpoch = ep
			g.Expect(phase).To(Equal("Ready"))
			g.Expect(readyReps).To(Equal("3"))
			g.Expect(readyWorkers).To(Equal("2"))
			g.Expect(primaryPod).NotTo(BeEmpty())
			g.Expect(strings.Count(standbys, haClusterName+"-")).To(Equal(2))
			g.Expect(ep).To(BeNumerically(">=", 1))
		}, 4*time.Minute, 2*time.Second).Should(Succeed())

		By("verifying CHA-12 failure-domain spread across 3 distinct worker nodes and 3 zones")
		allDataPods := []string{haClusterName + "-0", haClusterName + "-1", haClusterName + "-2"}
		assertMultiNodeZoneSpread(haClusterName, allDataPods)

		By("running real Arrow Flight SQL writes on Primary and stateless cross-pod RYOW reads on Standbys")
		pfPrimary, err := startServicePortForward(haClusterName)
		Expect(err).NotTo(HaveOccurred())
		defer pfPrimary.Stop()

		primaryClient, err := dialFlightSQL(pfPrimary.addr, caCertPEM, haClusterName+".default.svc")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = primaryClient.Close() }()

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		token, _, err := primaryClient.Handshake(ctx, haFlightUser, haFlightPass)
		Expect(err).NotTo(HaveOccurred())
		Expect(token).To(HavePrefix("tzt1."))
		statelessToken = token

		_, err = primaryClient.Execute(ctx, statelessToken, "", 0, "create database "+strings.ToLower(haDBName))
		Expect(err).NotTo(HaveOccurred())
		tracksCmd := "let Tracks = intstream(1, 50) namedtransformstream[Id] consume"
		_, err = primaryClient.Execute(ctx, statelessToken, haDBName, 0, tracksCmd)
		Expect(err).NotTo(HaveOccurred())
		resMarker, err := primaryClient.Execute(ctx, statelessToken, haDBName, 0, "let FailoverMarker = 777")
		Expect(err).NotTo(HaveOccurred())
		lsn1 := resMarker.LSN
		Expect(lsn1).To(BeNumerically(">=", 2))

		// Verify Standby RYOW read with exact same stateless tzt1. token (no second Handshake!) + TZTK1: ticket.
		pfStandby, err := startServicePortForward(haClusterName + "-ro")
		Expect(err).NotTo(HaveOccurred())
		defer pfStandby.Stop()

		standbyClient, err := dialFlightSQL(pfStandby.addr, caCertPEM, haClusterName+"-ro.default.svc")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = standbyClient.Close() }()

		roRes, err := standbyClient.Execute(ctx, statelessToken, haDBName, lsn1, "query Tracks count")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(roRes.Ticket)).To(ContainSubstring("TZTK1:"))
		cnt, err := decodeScalarInt64(roRes)
		Expect(err).NotTo(HaveOccurred())
		Expect(cnt).To(Equal(int64(50)))

		By("verifying Standby-only off-cluster S3 DR archiving (zero Primary archive I/O)")
		Eventually(func(g Gomega) {
			enabled := kubectlJSONPath("terzo", haClusterName, "{.status.archive.enabled}")
			archLSN, _ := strconv.ParseUint(kubectlJSONPath("terzo", haClusterName, "{.status.archive.archivedLsn}"), 10, 64)
			bkpID := kubectlJSONPath("terzo", haClusterName, "{.status.archive.lastBaseBackupId}")
			earliest := kubectlJSONPath("terzo", haClusterName, "{.status.archive.earliestRecoverableTime}")
			g.Expect(enabled).To(Equal("true"))
			g.Expect(archLSN).To(BeNumerically(">=", lsn1))
			g.Expect(bkpID).NotTo(BeEmpty())
			g.Expect(earliest).NotTo(BeEmpty())
		}, 90*time.Second, 2*time.Second).Should(Succeed())

		primaryMetrics := fetchPodHTTPPath(primaryPod, "/metrics")
		Expect(primaryMetrics).To(MatchRegexp(`terzo_ha_archive_base_backups_total\{[^}]*\} 0\b`))
		Expect(primaryMetrics).To(MatchRegexp(`terzo_ha_archive_wal_chunks_total\{[^}]*\} 0\b`))

		By("starting a continuous background Flight SQL reader workload across failover & rolling upgrade")
		workloadStop := make(chan struct{})
		var workloadOK atomic.Int64
		var workloadBad atomic.Int64
		workloadDone := make(chan struct{})
		go func() {
			defer close(workloadDone)
			for {
				select {
				case <-workloadStop:
					return
				default:
				}
				pf, err := startServicePortForward(haClusterName + "-ro")
				if err != nil {
					time.Sleep(400 * time.Millisecond)
					continue
				}
				cli, err := dialFlightSQL(pf.addr, caCertPEM, haClusterName+"-ro.default.svc")
				if err != nil {
					pf.Stop()
					time.Sleep(400 * time.Millisecond)
					continue
				}
				for i := 0; i < 8; i++ {
					select {
					case <-workloadStop:
						_ = cli.Close()
						pf.Stop()
						return
					default:
					}
					qCtx, qCancel := context.WithTimeout(context.Background(), 4*time.Second)
					res, err := cli.Execute(qCtx, statelessToken, haDBName, 0, "query Tracks count")
					qCancel()
					if err != nil {
						break
					}
					got, decErr := decodeScalarInt64(res)
					if decErr != nil || got != 50 {
						workloadBad.Add(1)
					} else {
						workloadOK.Add(1)
					}
					time.Sleep(250 * time.Millisecond)
				}
				_ = cli.Close()
				pf.Stop()
			}
		}()

		By("FAULT CLASS 1: hard-killing Primary Pod and measuring failover RTO & RPO=0")
		pfPrimary.Stop()
		failoverStart := time.Now()
		// #nosec G204 -- primaryPod comes from reconciled Terzo status in disposable Kind cluster.
		_, err = utils.Run(exec.Command("kubectl", "delete", "pod", primaryPod, "--grace-period=0", "--force"))
		Expect(err).NotTo(HaveOccurred())

		var newPrimaryPod string
		var epochAfterFailover int64
		Eventually(func(g Gomega) {
			newPrimaryPod = kubectlJSONPath("terzo", haClusterName, "{.status.primaryPod}")
			ep, _ := strconv.ParseInt(kubectlJSONPath("terzo", haClusterName, "{.status.epoch}"), 10, 64)
			epochAfterFailover = ep
			phase := kubectlJSONPath("terzo", haClusterName, "{.status.phase}")
			readyReps := kubectlJSONPath("terzo", haClusterName, "{.status.readyReplicas}")
			g.Expect(newPrimaryPod).NotTo(BeEmpty())
			g.Expect(newPrimaryPod).NotTo(Equal(primaryPod))
			g.Expect(ep).To(BeNumerically(">", initialEpoch))
			g.Expect(phase).To(Equal("Ready"))
			g.Expect(readyReps).To(Equal("3"))
		}, 2*time.Minute, time.Second).Should(Succeed())
		failoverRTO := time.Since(failoverStart)
		_, _ = fmt.Fprintf(GinkgoWriter, "MEASURED_HA_PRIMARY_KILL_RTO=%s old=%s new=%s epoch=%d\n",
			failoverRTO.Round(time.Millisecond), primaryPod, newPrimaryPod, epochAfterFailover)

		eventsOut, err := utils.Run(exec.Command(
			"kubectl", kubectlGetVerb, "events", "--field-selector", "involvedObject.name="+haClusterName,
		))
		Expect(err).NotTo(HaveOccurred())
		Expect(eventsOut).To(ContainSubstring("HAPrimaryElected"))

		// Verify RPO=0 & post-failover writes against new Primary via Flight SQL.
		pfNewPrimary, err := startServicePortForward(haClusterName)
		Expect(err).NotTo(HaveOccurred())
		newPrimaryClient, err := dialFlightSQL(pfNewPrimary.addr, caCertPEM, haClusterName+".default.svc")
		Expect(err).NotTo(HaveOccurred())

		rpoCtx, rpoCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer rpoCancel()
		rpoRes, err := newPrimaryClient.Execute(rpoCtx, statelessToken, haDBName, 0, "query FailoverMarker")
		Expect(err).NotTo(HaveOccurred())
		markerVal, err := decodeScalarInt64(rpoRes)
		Expect(err).NotTo(HaveOccurred())
		Expect(markerVal).To(Equal(int64(777)))

		_, err = newPrimaryClient.Execute(rpoCtx, statelessToken, haDBName, 0, "let PostFailover = 888")
		Expect(err).NotTo(HaveOccurred())
		_ = newPrimaryClient.Close()
		pfNewPrimary.Stop()

		By("FAULT CLASS 2: real worker-node network partition isolating Primary (split-brain fencing + heal)")
		partPod := newPrimaryPod
		partNode, _ := podNodeAndIP(partPod)
		peerIPs := make([]string, 0, 2)
		for _, p := range allDataPods {
			if p != partPod {
				_, ip := podNodeAndIP(p)
				peerIPs = append(peerIPs, ip)
			}
		}
		Expect(peerIPs).To(HaveLen(2))

		partStart := time.Now()
		partitionedNode = partNode
		partitionWorkerFromPeerIPs(partNode, peerIPs)

		var primaryAfterPart string
		var epochAfterPart int64
		Eventually(func(g Gomega) {
			primaryAfterPart = kubectlJSONPath("terzo", haClusterName, "{.status.primaryPod}")
			ep, _ := strconv.ParseInt(kubectlJSONPath("terzo", haClusterName, "{.status.epoch}"), 10, 64)
			epochAfterPart = ep
			g.Expect(primaryAfterPart).NotTo(BeEmpty())
			g.Expect(primaryAfterPart).NotTo(Equal(partPod))
			g.Expect(ep).To(BeNumerically(">", epochAfterFailover))
		}, 2*time.Minute, time.Second).Should(Succeed())
		partRTO := time.Since(partStart)
		_, _ = fmt.Fprintf(GinkgoWriter, "MEASURED_NETWORK_PARTITION_FAILOVER_RTO=%s isolated=%s(%s) new=%s epoch=%d\n",
			partRTO.Round(time.Millisecond), partPod, partNode, primaryAfterPart, epochAfterPart)

		// Prove the live isolated ex-Primary self-fences and rejects Flight SQL writes (zero split-brain).
		Eventually(func(g Gomega) {
			roleJSON := fetchPodHTTPPath(partPod, "/role")
			g.Expect(roleJSON).To(ContainSubstring(`"role":"fenced"`))
		}, 30*time.Second, time.Second).Should(Succeed())

		pfIso, err := startPodPortForward(partPod, 50051)
		Expect(err).NotTo(HaveOccurred())
		isoClient, err := dialFlightSQL(pfIso.addr, caCertPEM, haClusterName+".default.svc")
		Expect(err).NotTo(HaveOccurred())
		isoCtx, isoCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, fencedErr := isoClient.Execute(isoCtx, statelessToken, haDBName, 0, "let SplitBrainPhantom = 666")
		isoCancel()
		_ = isoClient.Close()
		pfIso.Stop()
		Expect(fencedErr).To(HaveOccurred(), "isolated ex-Primary must reject writes while fenced")
		Expect(fencedErr.Error()).To(ContainSubstring("fenced:"))

		// Prove majority commits cleanly while isolated worker node stays partitioned.
		pfMaj, err := startServicePortForward(haClusterName)
		Expect(err).NotTo(HaveOccurred())
		majClient, err := dialFlightSQL(pfMaj.addr, caCertPEM, haClusterName+".default.svc")
		Expect(err).NotTo(HaveOccurred())
		majCtx, majCancel := context.WithTimeout(context.Background(), 20*time.Second)
		_, err = majClient.Execute(majCtx, statelessToken, haDBName, 0, "let PartitionMarker = 999")
		majCancel()
		_ = majClient.Close()
		pfMaj.Stop()
		Expect(err).NotTo(HaveOccurred())

		// Heal network partition and assert full 3/3 self-healing convergence.
		healWorkerPartition(partNode)
		partitionedNode = ""
		Eventually(func(g Gomega) {
			phase := kubectlJSONPath("terzo", haClusterName, "{.status.phase}")
			readyReps := kubectlJSONPath("terzo", haClusterName, "{.status.readyReplicas}")
			standbys := kubectlJSONPath("terzo", haClusterName, "{.status.standbyPods}")
			g.Expect(phase).To(Equal("Ready"))
			g.Expect(readyReps).To(Equal("3"))
			g.Expect(standbys).To(ContainSubstring(partPod))
		}, 2*time.Minute, time.Second).Should(Succeed())

		By("FAULT CLASS 3: hard worker-node / AZ power-off (docker stop) & full recovery (docker start)")
		deadPrimaryPod := primaryAfterPart
		deadWorkerNode, _ := podNodeAndIP(deadPrimaryPod)
		nodeLossStart := time.Now()
		stoppedWorkerNode = deadWorkerNode
		powerOffWorkerNode(deadWorkerNode)

		var primaryAfterNodeLoss string
		var epochAfterNodeLoss int64
		Eventually(func(g Gomega) {
			primaryAfterNodeLoss = kubectlJSONPath("terzo", haClusterName, "{.status.primaryPod}")
			ep, _ := strconv.ParseInt(kubectlJSONPath("terzo", haClusterName, "{.status.epoch}"), 10, 64)
			epochAfterNodeLoss = ep
			g.Expect(primaryAfterNodeLoss).NotTo(BeEmpty())
			g.Expect(primaryAfterNodeLoss).NotTo(Equal(deadPrimaryPod))
			g.Expect(ep).To(BeNumerically(">", epochAfterPart))
		}, 2*time.Minute, time.Second).Should(Succeed())

		// Commit a live Flight SQL write on the surviving 2 zones while deadWorkerNode is completely powered off.
		var nodeLossLSN uint64
		Eventually(func(g Gomega) {
			pfSurv, pfErr := startServicePortForward(haClusterName)
			g.Expect(pfErr).NotTo(HaveOccurred())
			defer pfSurv.Stop()
			survClient, dialErr := dialFlightSQL(pfSurv.addr, caCertPEM, haClusterName+".default.svc")
			g.Expect(dialErr).NotTo(HaveOccurred())
			defer func() { _ = survClient.Close() }()
			sCtx, sCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer sCancel()
			pRes, qErr := survClient.Execute(sCtx, statelessToken, haDBName, 0, "query PartitionMarker")
			g.Expect(qErr).NotTo(HaveOccurred())
			pVal, decErr := decodeScalarInt64(pRes)
			g.Expect(decErr).NotTo(HaveOccurred())
			g.Expect(pVal).To(Equal(int64(999)))
			wRes, wErr := survClient.Execute(sCtx, statelessToken, haDBName, 0, "let NodeLossMarker = 1337")
			g.Expect(wErr).NotTo(HaveOccurred())
			nodeLossLSN = wRes.LSN
		}, 45*time.Second, 2*time.Second).Should(Succeed())
		nodeLossRTO := time.Since(nodeLossStart)
		_, _ = fmt.Fprintf(
			GinkgoWriter,
			"MEASURED_WORKER_NODE_LOSS_FAILOVER_RTO=%s deadNode=%s(%s) new=%s epoch=%d\n",
			nodeLossRTO.Round(time.Millisecond), deadWorkerNode, deadPrimaryPod, primaryAfterNodeLoss, epochAfterNodeLoss,
		)

		// Power dead worker node back on and assert automatic WAL catch-up + 3/3 Ready convergence.
		nodeRecStart := time.Now()
		powerOnWorkerNode(deadWorkerNode)
		stoppedWorkerNode = ""
		Eventually(func(g Gomega) {
			phase := kubectlJSONPath("terzo", haClusterName, "{.status.phase}")
			readyReps := kubectlJSONPath("terzo", haClusterName, "{.status.readyReplicas}")
			standbys := kubectlJSONPath("terzo", haClusterName, "{.status.standbyPods}")
			g.Expect(phase).To(Equal("Ready"))
			g.Expect(readyReps).To(Equal("3"))
			g.Expect(standbys).To(ContainSubstring(deadPrimaryPod))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())
		_, _ = fmt.Fprintf(GinkgoWriter, "MEASURED_WORKER_NODE_RECOVERY_TIME=%s node=%s\n",
			time.Since(nodeRecStart).Round(time.Millisecond), deadWorkerNode)

		// Prove the recovered Pod itself caught up NodeLossMarker=1337 via StreamWal (with RYOW minLSN).
		pfRecPod, err := startPodPortForward(deadPrimaryPod, 50051)
		Expect(err).NotTo(HaveOccurred())
		recPodClient, err := dialFlightSQL(pfRecPod.addr, caCertPEM, haClusterName+".default.svc")
		Expect(err).NotTo(HaveOccurred())
		recPodCtx, recPodCancel := context.WithTimeout(context.Background(), 20*time.Second)
		nlRes, err := recPodClient.Execute(recPodCtx, statelessToken, haDBName, nodeLossLSN, "query NodeLossMarker")
		recPodCancel()
		_ = recPodClient.Close()
		pfRecPod.Stop()
		Expect(err).NotTo(HaveOccurred())
		nlVal, err := decodeScalarInt64(nlRes)
		Expect(err).NotTo(HaveOccurred())
		Expect(nlVal).To(Equal(int64(1337)))

		By("FAULT CLASS 4: zero-downtime OnDelete Switchover rolling upgrade under live Flight SQL load")
		upgradeStart := time.Now()
		// #nosec G204 -- fixed cluster name and upgrade image tag.
		_, err = utils.Run(exec.Command(
			"kubectl", "patch", "terzo", haClusterName, "--type=merge",
			"-p", fmt.Sprintf(`{"spec":{"image":%q}}`, operandUpgradeImage),
		))
		Expect(err).NotTo(HaveOccurred())

		var epochAfterUpgrade int64
		Eventually(func(g Gomega) {
			effImg := kubectlJSONPath("terzo", haClusterName, "{.status.effectiveImage}")
			phase := kubectlJSONPath("terzo", haClusterName, "{.status.phase}")
			readyReps := kubectlJSONPath("terzo", haClusterName, "{.status.readyReplicas}")
			ep, _ := strconv.ParseInt(kubectlJSONPath("terzo", haClusterName, "{.status.epoch}"), 10, 64)
			epochAfterUpgrade = ep
			g.Expect(effImg).To(Equal(operandUpgradeImage))
			g.Expect(phase).To(Equal("Ready"))
			g.Expect(readyReps).To(Equal("3"))
			g.Expect(ep).To(BeNumerically(">", epochAfterNodeLoss))
		}, 4*time.Minute, 2*time.Second).Should(Succeed())
		upgradeDur := time.Since(upgradeStart)
		_, _ = fmt.Fprintf(GinkgoWriter, "MEASURED_HA_SWITCHOVER_UPGRADE=%s epoch=%d\n",
			upgradeDur.Round(time.Millisecond), epochAfterUpgrade)

		close(workloadStop)
		<-workloadDone
		_, _ = fmt.Fprintf(GinkgoWriter, "MEASURED_CONTINUOUS_FLIGHT_SQL_READS ok=%d corrupted=%d\n",
			workloadOK.Load(), workloadBad.Load())
		Expect(workloadOK.Load()).To(BeNumerically(">=", 5))
		Expect(workloadBad.Load()).To(Equal(int64(0)))

		eventsAfterUpg, err := utils.Run(exec.Command(
			"kubectl", kubectlGetVerb, "events", "--field-selector", "involvedObject.name="+haClusterName,
		))
		Expect(err).NotTo(HaveOccurred())
		Expect(eventsAfterUpg).To(ContainSubstring("HARollingUpgrade"))
		Expect(eventsAfterUpg).To(ContainSubstring("HASwitchover"))

		By("capturing pre-incident checkpoint and archiving accidental destructive DROP for live S3 PITR")
		pfPost, err := startServicePortForward(haClusterName)
		Expect(err).NotTo(HaveOccurred())
		postClient, err := dialFlightSQL(pfPost.addr, caCertPEM, haClusterName+".default.svc")
		Expect(err).NotTo(HaveOccurred())

		goodCtx, goodCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer goodCancel()
		goodRes, err := postClient.Execute(goodCtx, statelessToken, haDBName, 0, "let GoodSentinel = 2026")
		Expect(err).NotTo(HaveOccurred())
		goodLSN := goodRes.LSN

		Eventually(func(g Gomega) {
			archLSN, _ := strconv.ParseUint(kubectlJSONPath("terzo", haClusterName, "{.status.archive.archivedLsn}"), 10, 64)
			g.Expect(archLSN).To(BeNumerically(">=", goodLSN))
		}, 60*time.Second, time.Second).Should(Succeed())

		// Record RFC 3339 cutoff strictly AFTER GoodSentinel commit and strictly BEFORE accidental DROP.
		time.Sleep(1100 * time.Millisecond)
		preDropTimestamp = time.Now().UTC().Format(time.RFC3339)
		time.Sleep(1100 * time.Millisecond)

		dropRes, err := postClient.Execute(goodCtx, statelessToken, haDBName, 0, "delete Tracks")
		Expect(err).NotTo(HaveOccurred())
		dropRes2, err := postClient.Execute(goodCtx, statelessToken, haDBName, 0, "delete GoodSentinel")
		Expect(err).NotTo(HaveOccurred())
		dropLSN := dropRes2.LSN
		if dropRes.LSN > dropLSN {
			dropLSN = dropRes.LSN
		}
		_ = postClient.Close()
		pfPost.Stop()

		Eventually(func(g Gomega) {
			archLSN, _ := strconv.ParseUint(kubectlJSONPath("terzo", haClusterName, "{.status.archive.archivedLsn}"), 10, 64)
			g.Expect(archLSN).To(BeNumerically(">=", dropLSN))
		}, 60*time.Second, time.Second).Should(Succeed())
	})

	It("executes live S3 PITR (UC-PITR) with InstanceNotSuspended guard & Flight SQL check", func() {
		Expect(preDropTimestamp).NotTo(BeEmpty())

		By("provisioning side-by-side PITR target instance so its durable PVC exists")
		pitrInstYAML := fmt.Sprintf(`apiVersion: database.terzo.io/v1alpha1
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
`, pitrTargetName, operandImage, haUsersSecret, haTLSSecret)
		applyYAML(tempDir, "pitr-target.yaml", pitrInstYAML)

		Eventually(func(g Gomega) {
			g.Expect(kubectlJSONPath("terzo", pitrTargetName, "{.status.phase}")).To(Equal("Ready"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		By("verifying PITR-5 safety guard rejects in-place PITR while target instance is not suspended")
		pitrRstYAML := fmt.Sprintf(`apiVersion: database.terzo.io/v1alpha1
kind: TerzoRestore
metadata:
  name: pitr-rec-rst
  namespace: default
spec:
  instanceName: %s
  pointInTime:
    databaseName: %s
    targetTime: %q
    archiveStore:
      url: %s
      endpoint: %s
      region: us-east-1
      credentialsSecretName: %s
      allowHTTP: true
`, pitrTargetName, haDBName, preDropTimestamp, haArchiveURL, e2eS3Endpoint, haS3CredsSecret)
		applyYAML(tempDir, "pitr-restore.yaml", pitrRstYAML)

		Eventually(func(g Gomega) {
			phase := kubectlJSONPath("terzorestore", "pitr-rec-rst", "{.status.phase}")
			reason := kubectlJSONPath("terzorestore", "pitr-rec-rst", `{.status.conditions[?(@.type=="Degraded")].reason}`)
			g.Expect(phase).To(Equal("Failed"))
			g.Expect(reason).To(Equal("InstanceNotSuspended"))
		}, 60*time.Second, time.Second).Should(Succeed())

		By("suspending target instance and running live S3 PITR Job (terzo restore-pitr --target-time)")
		pitrStart := time.Now()
		_, err := utils.Run(exec.Command(
			"kubectl", "patch", terzoResource, pitrTargetName,
			"--type=merge", "-p", `{"spec":{"suspended":true}}`,
		))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			g.Expect(kubectlJSONPath(terzoResource, pitrTargetName, "{.status.phase}")).To(Equal("Suspended"))
		}, 2*time.Minute, time.Second).Should(Succeed())

		Eventually(func(g Gomega) {
			phase := kubectlJSONPath("terzorestore", "pitr-rec-rst", "{.status.phase}")
			rp := kubectlJSONPath("terzorestore", "pitr-rec-rst", "{.status.recoveryPoint}")
			tdb := kubectlJSONPath("terzorestore", "pitr-rec-rst", "{.status.targetDatabase}")
			g.Expect(phase).To(Equal("Succeeded"))
			g.Expect(rp).To(Equal("time=" + preDropTimestamp))
			g.Expect(tdb).To(Equal(haDBName))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())
		_, _ = fmt.Fprintf(GinkgoWriter, "MEASURED_LIVE_S3_PITR_RECOVERY=%s targetTime=%s\n",
			time.Since(pitrStart).Round(time.Millisecond), preDropTimestamp)

		By("unsuspending recovered instance and proving via Flight SQL that accidentally dropped data is 100% restored")
		_, err = utils.Run(exec.Command(
			"kubectl", "patch", terzoResource, pitrTargetName,
			"--type=merge", "-p", `{"spec":{"suspended":false}}`,
		))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(kubectlJSONPath(terzoResource, pitrTargetName, "{.status.phase}")).To(Equal("Ready"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		pfRec, err := startServicePortForward(pitrTargetName)
		Expect(err).NotTo(HaveOccurred())
		defer pfRec.Stop()
		recClient, err := dialFlightSQL(pfRec.addr, caCertPEM, pitrTargetName+".default.svc")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = recClient.Close() }()

		recCtx, recCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer recCancel()
		recToken, _, err := recClient.Handshake(recCtx, haFlightUser, haFlightPass)
		Expect(err).NotTo(HaveOccurred())

		tracksRes, err := recClient.Execute(recCtx, recToken, haDBName, 0, "query Tracks count")
		Expect(err).NotTo(HaveOccurred())
		tracksCnt, err := decodeScalarInt64(tracksRes)
		Expect(err).NotTo(HaveOccurred())
		Expect(tracksCnt).To(Equal(int64(50)))

		sentRes, err := recClient.Execute(recCtx, recToken, haDBName, 0, "query GoodSentinel")
		Expect(err).NotTo(HaveOccurred())
		sentVal, err := decodeScalarInt64(sentRes)
		Expect(err).NotTo(HaveOccurred())
		Expect(sentVal).To(Equal(int64(2026)))
	})

	It("runs 2-Data + 1-Witness (BestEffort) across 3 zones, syncDegraded visibility & Primary-Kill failover", func() {
		witYAML := fmt.Sprintf(`apiVersion: database.terzo.io/v1alpha1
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
  highAvailability:
    enabled: true
    replicas: 2
    witness:
      enabled: true
    syncMode: sync
    minSyncStandbys: 1
    synchronousCommit: flush
    syncPolicy: best-effort
    degradeToAsyncAfterMs: 1500
    tlsSecretName: %s
    antiAffinity: hard
`, witnessCluster, operandImage, haUsersSecret, haTLSSecret, haMTLSSecret)
		applyYAML(tempDir, "wit-e2e.yaml", witYAML)

		var witPrimary string
		var witEpoch int64
		Eventually(func(g Gomega) {
			phase := kubectlJSONPath("terzo", witnessCluster, "{.status.phase}")
			readyReps := kubectlJSONPath("terzo", witnessCluster, "{.status.readyReplicas}")
			witPrimary = kubectlJSONPath("terzo", witnessCluster, "{.status.primaryPod}")
			witEpoch, _ = strconv.ParseInt(kubectlJSONPath("terzo", witnessCluster, "{.status.epoch}"), 10, 64)
			witReady := kubectlJSONPath("statefulset", witnessCluster+"-witness", "{.status.readyReplicas}")
			g.Expect(phase).To(Equal("Ready"))
			g.Expect(readyReps).To(Equal("2"))
			g.Expect(witReady).To(Equal("1"))
			g.Expect(witPrimary).To(HavePrefix(witnessCluster + "-"))
			g.Expect(witPrimary).NotTo(ContainSubstring("witness"))
		}, 3*time.Minute, 2*time.Second).Should(Succeed())

		By("verifying CHA-12 3-zone spread across 2 Data Pods + 1 Witness Pod")
		witPods := []string{witnessCluster + "-0", witnessCluster + "-1", witnessCluster + "-witness-0"}
		assertMultiNodeZoneSpread(witnessCluster, witPods)

		By("isolating Standby zone in 2-Data + 1-Witness and verifying BestEffort syncDegraded=true visibility")
		witStandby := witnessCluster + "-1"
		if witPrimary == witStandby {
			witStandby = witnessCluster + "-0"
		}
		pfWit, err := startServicePortForward(witnessCluster)
		Expect(err).NotTo(HaveOccurred())
		witClient, err := dialFlightSQL(pfWit.addr, caCertPEM, witnessCluster+".default.svc")
		Expect(err).NotTo(HaveOccurred())
		wCtx, wCancel := context.WithTimeout(context.Background(), 20*time.Second)
		witToken, _, err := witClient.Handshake(wCtx, haFlightUser, haFlightPass)
		Expect(err).NotTo(HaveOccurred())
		_, err = witClient.Execute(wCtx, witToken, "", 0, "create database witdb")
		Expect(err).NotTo(HaveOccurred())
		wCancel()

		standbyNode, _ := podNodeAndIP(witStandby)
		_, primaryIP := podNodeAndIP(witPrimary)
		_, witnessIP := podNodeAndIP(witnessCluster + "-witness-0")
		partitionedNode = standbyNode
		partitionWorkerFromPeerIPs(standbyNode, []string{primaryIP, witnessIP})

		time.Sleep(2 * time.Second)
		degCtx, degCancel := context.WithTimeout(context.Background(), 20*time.Second)
		_, err = witClient.Execute(degCtx, witToken, "WITDB", 0, "let DegradedWrite = 42")
		degCancel()
		Expect(err).NotTo(HaveOccurred())
		_ = witClient.Close()
		pfWit.Stop()

		Eventually(func(g Gomega) {
			g.Expect(kubectlJSONPath("terzo", witnessCluster, "{.status.syncDegraded}")).To(Equal("true"))
		}, 45*time.Second, time.Second).Should(Succeed())
		_, _ = fmt.Fprintf(GinkgoWriter, "MEASURED_WITNESS_BEST_EFFORT_DEGRADED=true isolatedStandby=%s(%s)\n",
			witStandby, standbyNode)

		// Heal Standby zone and verify automatic return to sync (syncDegraded != true).
		healWorkerPartition(standbyNode)
		partitionedNode = ""
		Eventually(func(g Gomega) {
			phase := kubectlJSONPath("terzo", witnessCluster, "{.status.phase}")
			degraded := kubectlJSONPath("terzo", witnessCluster, "{.status.syncDegraded}")
			standbys := kubectlJSONPath("terzo", witnessCluster, "{.status.standbyPods}")
			g.Expect(phase).To(Equal("Ready"))
			g.Expect(degraded).NotTo(Equal("true"))
			g.Expect(standbys).To(ContainSubstring(witStandby))
		}, 2*time.Minute, time.Second).Should(Succeed())

		By("hard-killing Primary in 2-Data + 1-Witness and asserting failover to surviving Data Pod")
		witStart := time.Now()
		// #nosec G204 -- witPrimary comes from reconciled Terzo status.
		_, err = utils.Run(exec.Command("kubectl", "delete", "pod", witPrimary, "--grace-period=0", "--force"))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			curPrimary := kubectlJSONPath("terzo", witnessCluster, "{.status.primaryPod}")
			curEpoch, _ := strconv.ParseInt(kubectlJSONPath("terzo", witnessCluster, "{.status.epoch}"), 10, 64)
			phase := kubectlJSONPath("terzo", witnessCluster, "{.status.phase}")
			g.Expect(curPrimary).NotTo(BeEmpty())
			g.Expect(curPrimary).NotTo(Equal(witPrimary))
			g.Expect(curPrimary).NotTo(ContainSubstring("witness"))
			g.Expect(curEpoch).To(BeNumerically(">", witEpoch))
			g.Expect(phase).To(Equal("Ready"))
		}, 2*time.Minute, time.Second).Should(Succeed())
		_, _ = fmt.Fprintf(GinkgoWriter, "MEASURED_WITNESS_2PLUS1_FAILOVER_RTO=%s\n",
			time.Since(witStart).Round(time.Millisecond))

		pfWitPost, err := startServicePortForward(witnessCluster)
		Expect(err).NotTo(HaveOccurred())
		defer pfWitPost.Stop()
		witPostClient, err := dialFlightSQL(pfWitPost.addr, caCertPEM, witnessCluster+".default.svc")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = witPostClient.Close() }()
		wpCtx, wpCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer wpCancel()
		dwRes, err := witPostClient.Execute(wpCtx, witToken, "WITDB", 0, "query DegradedWrite")
		Expect(err).NotTo(HaveOccurred())
		dwVal, err := decodeScalarInt64(dwRes)
		Expect(err).NotTo(HaveOccurred())
		Expect(dwVal).To(Equal(int64(42)))
	})
})

func applyYAML(dir, filename, content string) {
	path := filepath.Join(dir, filename)
	Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
	// #nosec G204 -- path is generated in Ginkgo TempDir.
	_, err := utils.Run(exec.Command("kubectl", "apply", "-f", path))
	Expect(err).NotTo(HaveOccurred())
}

func generateUsersFileWithOperand(tempDir, image, user, password string) string {
	script := fmt.Sprintf(
		"printf '%%s\\n' %q | terzo --passwd /tmp/users.txt %s >/dev/null "+
			"&& terzo --rights /tmp/users.txt %s all >/dev/null && cat /tmp/users.txt",
		password, user, user,
	)
	// #nosec G204 -- fixed E2E image and credentials.
	cmd := exec.Command("docker", "run", "--rm", "--entrypoint", "/bin/sh", image, "-ec", script)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	Expect(cmd.Run()).To(Succeed(), "generate users.txt via operand image: %s", stderr.String())
	Expect(stdout.String()).To(ContainSubstring(user + ":"))
	usersPath := filepath.Join(tempDir, "users.txt")
	Expect(os.WriteFile(usersPath, stdout.Bytes(), 0o600)).To(Succeed())
	return usersPath
}

func writeClusterMTLSBundle(dir string) (string, string, string, []byte) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	caTpl := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "terzo-e2e-root-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, &caTpl, &caTpl, &caKey.PublicKey, caKey)
	Expect(err).NotTo(HaveOccurred())
	caCert, err := x509.ParseCertificate(caDER)
	Expect(err).NotTo(HaveOccurred())
	caPEM := pem.EncodeToMemory(&pem.Block{Type: pemTypeCertificate, Bytes: caDER})

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	leafTpl := x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: haClusterName + ".default.svc"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		DNSNames: []string{
			"localhost",
			haClusterName,
			haClusterName + ".default.svc",
			haClusterName + "-ro",
			haClusterName + "-ro.default.svc",
			"*." + haClusterName + "-headless.default.svc.cluster.local",
			"*." + haClusterName + "-workers-headless.default.svc.cluster.local",
			haClusterName + "-workers-headless.default.svc.cluster.local",
			pitrTargetName,
			pitrTargetName + ".default.svc",
			witnessCluster,
			witnessCluster + ".default.svc",
			"*." + witnessCluster + "-headless.default.svc.cluster.local",
			drillInstanceName,
			drillInstanceName + ".default.svc",
			bindInstanceName,
			bindInstanceName + ".default.svc",
			schedInstanceName,
			schedInstanceName + ".default.svc",
			mwmInstanceName,
			mwmInstanceName + ".default.svc",
			"*.default.svc",
			drPrimaryName,
			drStandbyName,
			ds24GuardName,
		},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, &leafTpl, caCert, &leafKey.PublicKey, caKey)
	Expect(err).NotTo(HaveOccurred())
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: pemTypeCertificate, Bytes: leafDER})
	fullChainPEM := append(append([]byte{}, leafPEM...), caPEM...)

	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	Expect(err).NotTo(HaveOccurred())
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})

	caPath := filepath.Join(dir, "ca.crt")
	certPath := filepath.Join(dir, "tls.crt")
	keyPath := filepath.Join(dir, "tls.key")
	Expect(os.WriteFile(caPath, caPEM, 0o600)).To(Succeed())
	Expect(os.WriteFile(certPath, fullChainPEM, 0o600)).To(Succeed())
	Expect(os.WriteFile(keyPath, keyPEM, 0o600)).To(Succeed())
	return caPath, certPath, keyPath, caPEM
}

func deployOperatorS3AndSecrets(
	tempDir, tlsSecret, usersSecret, s3Secret, flightUser, flightPass string,
) []byte {
	By("deploying the current working-tree controller manager from config/default")
	_, err := utils.Run(exec.Command("make", "deploy", fmt.Sprintf("IMG=%s", projectImage)))
	Expect(err).NotTo(HaveOccurred())
	_, err = utils.Run(exec.Command(
		"kubectl", "-n", namespace,
		"rollout", "status", controllerManagerDeploy, "--timeout=180s",
	))
	Expect(err).NotTo(HaveOccurred())

	By("building and deploying the hermetic in-cluster S3 archive endpoint")
	Expect(buildAndDeployHermeticS3(tempDir)).To(Succeed())
	Eventually(func(g Gomega) {
		out, runErr := utils.Run(exec.Command(
			"kubectl", kubectlGetVerb, "deployment", e2eS3ServiceName,
			"-o", "jsonpath={.status.readyReplicas}",
		))
		g.Expect(runErr).NotTo(HaveOccurred())
		g.Expect(strings.TrimSpace(out)).To(Equal("1"))
	}, 2*time.Minute, time.Second).Should(Succeed())

	By("creating real TLS certificates, Argon2id users.txt, and S3 credentials")
	_, certPath, keyPath, caPEM := writeClusterMTLSBundle(tempDir)
	usersPath := generateUsersFileWithOperand(tempDir, operandImage, flightUser, flightPass)

	// #nosec G204 -- generated paths inside Ginkgo TempDir.
	_, err = utils.Run(exec.Command(
		"kubectl", "create", kubectlSecretResource, "tls", tlsSecret,
		"--cert="+certPath, "--key="+keyPath,
	))
	Expect(err).NotTo(HaveOccurred())
	// #nosec G204 -- generated path inside Ginkgo TempDir.
	_, err = utils.Run(exec.Command(
		"kubectl", "create", kubectlSecretResource, "generic", usersSecret,
		"--from-file=users.txt="+usersPath,
	))
	Expect(err).NotTo(HaveOccurred())
	_, err = utils.Run(exec.Command(
		"kubectl", "create", kubectlSecretResource, "generic", s3Secret,
		"--from-literal=AWS_ACCESS_KEY_ID=e2e-ak",
		"--from-literal=AWS_SECRET_ACCESS_KEY=e2e-sk",
	))
	Expect(err).NotTo(HaveOccurred())
	return caPEM
}

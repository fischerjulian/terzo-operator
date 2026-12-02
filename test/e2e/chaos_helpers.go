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
	"io"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/fischerjulian/terzo-operator/test/utils"
)

const haProbeHTTPPort = 9090

// pinDeploymentToControlPlane schedules a control-plane or test-fixture
// Deployment onto the Kind control-plane node so worker-node power-loss tests
// mirror production clusters where control-plane/system nodes are separate from
// database worker zones.
func pinDeploymentToControlPlane(ns, deployName string) {
	patch := `{"spec":{"template":{"spec":{` +
		`"nodeSelector":{"node-role.kubernetes.io/control-plane":""},` +
		`"tolerations":[{"key":"node-role.kubernetes.io/control-plane","operator":"Exists","effect":"NoSchedule"}]` +
		`}}}}`
	// #nosec G204 -- fixed test namespace and deployment name.
	_, err := utils.Run(exec.Command("kubectl", "patch", "deployment", deployName, "-n", ns, "--type=merge", "-p", patch))
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	// #nosec G204 -- fixed test namespace and deployment name.
	_, err = utils.Run(exec.Command(
		"kubectl", "rollout", "status", "deployment/"+deployName, "-n", ns, "--timeout=120s",
	))
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
}

// assertMultiNodeZoneSpread enforces CHA-12 failure-domain distribution by
// asserting that every named Pod runs on a distinct Kubernetes worker node AND
// a distinct topology.kubernetes.io/zone label.
func assertMultiNodeZoneSpread(label string, podNames []string) {
	podToNode := make(map[string]string, len(podNames))
	uniqueNodes := make(map[string]struct{}, len(podNames))
	uniqueZones := make(map[string]struct{}, len(podNames))

	for _, pod := range podNames {
		nodeName := kubectlJSONPath("pod", pod, "{.spec.nodeName}")
		gomega.Expect(nodeName).NotTo(gomega.BeEmpty(), "pod %s must be scheduled", pod)
		gomega.Expect(nodeName).NotTo(gomega.ContainSubstring("control-plane"),
			"database voter pod %s must run on a worker node, not %s", pod, nodeName)
		zone := kubectlJSONPath("node", nodeName, `{.metadata.labels.topology\.kubernetes\.io/zone}`)
		gomega.Expect(zone).NotTo(gomega.BeEmpty(), "worker node %s must carry topology.kubernetes.io/zone", nodeName)

		podToNode[pod] = nodeName
		uniqueNodes[nodeName] = struct{}{}
		uniqueZones[zone] = struct{}{}
	}
	gomega.Expect(uniqueNodes).To(gomega.HaveLen(len(podNames)),
		"%s pods %v must occupy %d distinct worker nodes (got %v)", label, podNames, len(podNames), podToNode)
	gomega.Expect(uniqueZones).To(gomega.HaveLen(len(podNames)),
		"%s pods %v must occupy %d distinct availability zones (got %v)", label, podNames, len(podNames), uniqueZones)

	_, _ = fmt.Fprintf(ginkgo.GinkgoWriter, "MEASURED_FAILURE_DOMAIN_SPREAD group=%s nodes=%d zones=%d map=%v\n",
		label, len(uniqueNodes), len(uniqueZones), podToNode)
}

func kubectlJSONPath(kind, name, jsonpath string) string {
	// #nosec G204 -- bounded test query parameters against disposable Kind cluster.
	out, err := utils.Run(exec.Command("kubectl", "get", kind, name, "-o", "jsonpath="+jsonpath))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func podNodeAndIP(podName string) (string, string) {
	node := kubectlJSONPath("pod", podName, "{.spec.nodeName}")
	ip := kubectlJSONPath("pod", podName, "{.status.podIP}")
	gomega.Expect(node).NotTo(gomega.BeEmpty(), "pod %s has empty nodeName", podName)
	gomega.Expect(ip).NotTo(gomega.BeEmpty(), "pod %s has empty podIP", podName)
	return node, ip
}

// partitionWorkerFromPeerIPs injects a surgical symmetric iptables DROP chain
// at position 1 of FORWARD/INPUT/OUTPUT inside workerNode for the specified
// peer Terzo Pod IPs so active Raft/WAL gRPC streams are immediately severed
// while control-plane API access remains intact for live fencing probes.
func partitionWorkerFromPeerIPs(workerNode string, peerIPs []string) {
	var b strings.Builder
	b.WriteString("iptables -N TERZO_PART 2>/dev/null || iptables -F TERZO_PART\n")
	for _, ip := range peerIPs {
		fmt.Fprintf(&b, "iptables -A TERZO_PART -s %s -j DROP\n", ip)
		fmt.Fprintf(&b, "iptables -A TERZO_PART -d %s -j DROP\n", ip)
	}
	for _, chain := range []string{"FORWARD", "INPUT", "OUTPUT"} {
		fmt.Fprintf(&b, "iptables -C %s -j TERZO_PART 2>/dev/null || iptables -I %s 1 -j TERZO_PART\n", chain, chain)
	}
	// #nosec G204 -- workerNode and peerIPs come from reconciled cluster status in disposable Kind.
	_, err := utils.Run(exec.Command("docker", "exec", workerNode, "sh", "-ec", b.String()))
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
}

// healWorkerPartition cleanly removes the TERZO_PART iptables isolation chain.
func healWorkerPartition(workerNode string) {
	if workerNode == "" {
		return
	}
	script := `for c in FORWARD INPUT OUTPUT; do iptables -D "$c" -j TERZO_PART 2>/dev/null || true; done
iptables -F TERZO_PART 2>/dev/null || true
iptables -X TERZO_PART 2>/dev/null || true`
	// #nosec G204 -- workerNode is a disposable Kind worker container name.
	_, _ = utils.Run(exec.Command("docker", "exec", workerNode, "sh", "-c", script))
}

func powerOffWorkerNode(workerNode string) {
	// #nosec G204 -- workerNode is a disposable Kind worker container name.
	_, err := utils.Run(exec.Command("docker", "stop", "-t", "1", workerNode))
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
}

func powerOnWorkerNode(workerNode string) {
	if workerNode == "" {
		return
	}
	// #nosec G204 -- workerNode is a disposable Kind worker container name.
	_, err := utils.Run(exec.Command("docker", "start", workerNode))
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Eventually(func(g gomega.Gomega) {
		status := kubectlJSONPath("node", workerNode, `{.status.conditions[?(@.type=="Ready")].status}`)
		g.Expect(status).To(gomega.Equal("True"))
	}, 2*time.Minute, 2*time.Second).Should(gomega.Succeed())
}

func startPodPortForward(podName string, remotePort int) (*portForwardHandle, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	localPort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	// #nosec G204 -- podName comes from reconciled cluster status in disposable Kind.
	cmd := exec.Command(
		"kubectl", "port-forward", "-n", "default",
		"pod/"+podName, fmt.Sprintf("%d:%d", localPort, remotePort),
	)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start pod port-forward %s: %w", podName, err)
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
	return nil, fmt.Errorf("timed out waiting for pod port-forward to %s:%d", podName, remotePort)
}

func fetchPodHTTPPath(podName, path string) string {
	pf, err := startPodPortForward(podName, haProbeHTTPPort)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	defer pf.Stop()

	url := fmt.Sprintf("http://%s%s", pf.addr, path)
	client := &http.Client{Timeout: 3 * time.Second}
	var body string
	gomega.Eventually(func(g gomega.Gomega) {
		resp, err := client.Get(url)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		g.Expect(resp.StatusCode).To(gomega.Equal(http.StatusOK))
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
		g.Expect(err).NotTo(gomega.HaveOccurred())
		body = string(raw)
	}, 20*time.Second, 250*time.Millisecond).Should(gomega.Succeed())
	return body
}

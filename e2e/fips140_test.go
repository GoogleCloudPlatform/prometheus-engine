// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package e2e

import (
	"context"
	"crypto/fips140"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/prometheus-engine/e2e/kube"
	"github.com/GoogleCloudPlatform/prometheus-engine/pkg/operator"
	monitoringv1 "github.com/GoogleCloudPlatform/prometheus-engine/pkg/operator/apis/monitoring/v1"
	"github.com/GoogleCloudPlatform/prometheus-engine/pkg/secutil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// fips140ModuleVersion is the version of the Go Cryptographic Module that the
	// images are built against, as the binaries report it: GOFIPS140 in the
	// Dockerfiles without the suffix that names the sealed copy.
	fips140ModuleVersion = "v1.26.0"

	operatorContainerName = "operator"
	// operatorWebhookPort is the port on which an operator that serves admission
	// webhooks listens with TLS. An operator without a webhook server does not
	// expose it.
	operatorWebhookPort = 10250
)

// TestFIPS140 validates on a running cluster that the binaries of this
// repository operate in FIPS 140-3 mode:
//
//   - Every binary logged at startup that the mode is enabled, with the pinned
//     version of the Go Cryptographic Module.
//   - No container was killed for exceeding its memory limit.
//   - If the operator serves admission webhooks, its TLS server negotiates the
//     post-quantum hybrid key exchange X25519MLKEM768, keeps serving classical
//     clients, and rejects a key exchange that FIPS 140-3 mode does not allow.
//     An operator without a webhook server has no TLS server, and the check is
//     skipped.
//
// With -skip-deploy the test runs against the cluster of the current kubeconfig
// context as it is: it lists pods and reads their logs, and forwards a port
// only for the TLS check.
func TestFIPS140(t *testing.T) {
	ctx := contextWithDeadline(t)

	var (
		kubeClient client.Client
		restConfig *rest.Config
		err        error
	)
	if skipDeploy {
		if restConfig, err = newRestConfig(); err == nil {
			kubeClient, err = newKubeClient(restConfig)
		}
	} else {
		kubeClient, restConfig, err = setupCluster(ctx, t)
	}
	if err != nil {
		t.Fatalf("error instantiating clients. err: %s", err)
	}

	if !skipDeploy {
		// The operator runs the rule-evaluator only while rules exist.
		t.Run("rules-create", testFIPS140CreateRules(ctx, kubeClient))
	}
	t.Run("operator-tls", testFIPS140OperatorTLS(ctx, restConfig, kubeClient))
	t.Run("startup-logs", testFIPS140StartupLogs(ctx, restConfig, kubeClient))
	t.Run("no-oom-kills", testFIPS140NoOOMKills(ctx, kubeClient))
}

func testFIPS140CreateRules(ctx context.Context, kubeClient client.Client) func(*testing.T) {
	return func(t *testing.T) {
		// The rules only have to exist, so rules that are already there will do.
		if err := kubeClient.Create(ctx, &monitoringv1.GlobalRules{
			Name: "fips140",
			Spec: monitoringv1.RulesSpec{
				Groups: []monitoringv1.RuleGroup{{
					Name:  "fips140",
					Rules: []monitoringv1.Rule{{Record: "fips140:up:avg", Expr: "avg(up)"}},
				}},
			},
		}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatalf("create rules: %s", err)
		}
	}
}

func testFIPS140OperatorTLS(ctx context.Context, restConfig *rest.Config, kubeClient client.Client) func(*testing.T) {
	return func(t *testing.T) {
		// A handshake that fails shows what the server rejects only if the client
		// would have accepted it, so the client must not be restricted itself.
		if fips140.Enabled() {
			t.Fatal("the test binary runs in FIPS 140-3 mode; run the e2e tests without GOFIPS140 and without GODEBUG=fips140=on")
		}

		pods, err := waitForReadyPods(ctx, func(ctx context.Context) ([]corev1.Pod, error) {
			return kube.DeploymentPods(ctx, kubeClient, operator.DefaultOperatorNamespace, operator.NameOperator)
		})
		if err != nil {
			t.Fatalf("waiting for operator pods: %s", err)
		}
		pod := pods[0]
		// Only an operator that serves admission webhooks has a TLS server.
		if !containerHasPort(&pod, operatorContainerName, operatorWebhookPort) {
			t.Skipf("container %s of pod %s exposes no port %d, so there is no TLS server to probe", operatorContainerName, pod.Name, operatorWebhookPort)
		}

		httpClient, err := createPortForwardClient(t, restConfig, kubeClient)
		if err != nil {
			t.Fatalf("create port forward client: %s", err)
		}
		transport, ok := httpClient.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("unexpected transport type %T", httpClient.Transport)
		}
		// The dial function of this client is the port forward. A plain dialer
		// cannot stand in for it: the pod is not reachable without the forward.
		if transport.DialContext == nil {
			t.Fatal("the port forward client has no dial function to connect through")
		}
		address := net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(operatorWebhookPort))

		for _, tc := range []struct {
			doc         string
			config      *tls.Config
			wantVersion uint16
			wantCurve   tls.CurveID
			wantErr     bool
		}{
			{
				doc:         "a default client negotiates X25519MLKEM768",
				config:      &tls.Config{MinVersion: tls.VersionTLS13},
				wantVersion: tls.VersionTLS13,
				wantCurve:   tls.X25519MLKEM768,
			},
			{
				doc:     "a client that offers only X25519 is rejected",
				config:  &tls.Config{MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.X25519}},
				wantErr: true,
			},
			{
				doc:         "a TLS 1.3 client that offers only P-256 connects",
				config:      &tls.Config{MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.CurveP256}},
				wantVersion: tls.VersionTLS13,
				wantCurve:   tls.CurveP256,
			},
			{
				doc:         "a TLS 1.2 client that offers only P-256 connects",
				config:      &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12, CurvePreferences: []tls.CurveID{tls.CurveP256}},
				wantVersion: tls.VersionTLS12,
				wantCurve:   tls.CurveP256,
			},
		} {
			t.Run(tc.doc, func(t *testing.T) {
				conn, err := transport.DialContext(ctx, "tcp", address)
				if err != nil {
					t.Fatalf("connect to %s of pod %s: %s", address, pod.Name, err)
				}
				defer conn.Close()

				// The probe only inspects the parameters that the server negotiates and
				// sends no data, so it does not authenticate the server.
				tc.config.InsecureSkipVerify = true
				tlsConn := tls.Client(conn, tc.config)
				err = tlsConn.HandshakeContext(ctx)
				state := tlsConn.ConnectionState()

				if tc.wantErr {
					if err == nil {
						t.Fatalf("handshake succeeded with %s and %s, want the server to reject it", tls.VersionName(state.Version), state.CurveID)
					}
					// Only an alert sent by the server counts as a rejection. Any other
					// error, such as a broken port forward, proves nothing.
					var opErr *net.OpError
					if !errors.As(err, &opErr) || opErr.Op != "remote error" {
						t.Fatalf("handshake failed without an alert from the server: %s", err)
					}
					t.Logf("server rejected the handshake: %s", err)
					return
				}
				if err != nil {
					t.Fatalf("handshake failed: %s", err)
				}
				if state.Version != tc.wantVersion || state.CurveID != tc.wantCurve {
					t.Fatalf("negotiated %s with %s, want %s with %s", tls.VersionName(state.Version), state.CurveID, tls.VersionName(tc.wantVersion), tc.wantCurve)
				}
				t.Logf("negotiated %s with %s and %s", tls.VersionName(state.Version), state.CurveID, tls.CipherSuiteName(state.CipherSuite))
			})
		}
	}
}

func testFIPS140StartupLogs(ctx context.Context, restConfig *rest.Config, kubeClient client.Client) func(*testing.T) {
	return func(t *testing.T) {
		namespace := operator.DefaultOperatorNamespace
		for _, workload := range []struct {
			name       string
			containers []string
			pods       func(context.Context) ([]corev1.Pod, error)
			// optional workloads may have no pods on a cluster that is used as it is.
			optional bool
		}{
			{
				name:       operator.NameOperator,
				containers: []string{operatorContainerName},
				pods: func(ctx context.Context) ([]corev1.Pod, error) {
					return kube.DeploymentPods(ctx, kubeClient, namespace, operator.NameOperator)
				},
			},
			{
				name:       operator.NameCollector,
				containers: []string{configReloaderContainerName},
				pods: func(ctx context.Context) ([]corev1.Pod, error) {
					return kube.DaemonSetPods(ctx, kubeClient, namespace, operator.NameCollector)
				},
			},
			{
				name:       operator.NameRuleEvaluator,
				containers: []string{operator.RuleEvaluatorContainerName, configReloaderContainerName},
				pods: func(ctx context.Context) ([]corev1.Pod, error) {
					return kube.DeploymentPods(ctx, kubeClient, namespace, operator.NameRuleEvaluator)
				},
				// Without rules in the cluster, the operator keeps it scaled to zero.
				optional: skipDeploy,
			},
		} {
			t.Run(workload.name, func(t *testing.T) {
				var pods []corev1.Pod
				var err error
				if workload.optional {
					if pods, err = workload.pods(ctx); err == nil {
						pods = kube.PodsReady(pods)
					}
				} else {
					pods, err = waitForReadyPods(ctx, workload.pods)
				}
				if err != nil {
					t.Fatalf("getting pods of %s: %s", workload.name, err)
				}
				if len(pods) == 0 {
					t.Skipf("%s has no ready pods on this cluster", workload.name)
				}

				for _, pod := range pods {
					for _, container := range workload.containers {
						logs, err := kube.PodLogs(ctx, restConfig, pod.Namespace, pod.Name, container)
						if err != nil {
							t.Errorf("reading logs of container %s of pod %s: %s", container, pod.Name, err)
							continue
						}
						line, ok := fips140StartupLine(logs)
						switch {
						case !ok:
							t.Errorf("container %s of pod %s on node %s did not log %q; the line is logged once at startup, so recreate the pod if its logs were rotated",
								container, pod.Name, pod.Spec.NodeName, secutil.FIPS140EnabledMsg)
						case !strings.Contains(line, fips140ModuleVersion):
							t.Errorf("container %s of pod %s on node %s runs another module version than %s: %s",
								container, pod.Name, pod.Spec.NodeName, fips140ModuleVersion, line)
						default:
							t.Logf("container %s of pod %s on node %s: %s", container, pod.Name, pod.Spec.NodeName, line)
						}
					}
				}
			})
		}
	}
}

func testFIPS140NoOOMKills(ctx context.Context, kubeClient client.Client) func(*testing.T) {
	return func(t *testing.T) {
		var pods corev1.PodList
		if err := kubeClient.List(ctx, &pods, client.InNamespace(operator.DefaultOperatorNamespace)); err != nil {
			t.Fatalf("listing pods: %s", err)
		}
		if len(pods.Items) == 0 {
			t.Fatalf("no pods in namespace %s", operator.DefaultOperatorNamespace)
		}
		for _, pod := range pods.Items {
			for _, status := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
				for _, state := range []corev1.ContainerState{status.State, status.LastTerminationState} {
					if state.Terminated != nil && state.Terminated.Reason == "OOMKilled" {
						t.Errorf("container %s of pod %s was killed for exceeding its memory limit at %s (%d restarts)",
							status.Name, pod.Name, state.Terminated.FinishedAt, status.RestartCount)
					}
				}
			}
		}
		t.Logf("checked %d pods in namespace %s", len(pods.Items), operator.DefaultOperatorNamespace)
	}
}

// fips140StartupLine returns the first log line that reports FIPS 140-3 mode as
// enabled.
func fips140StartupLine(logs string) (string, bool) {
	for line := range strings.SplitSeq(logs, "\n") {
		if strings.Contains(line, secutil.FIPS140EnabledMsg) {
			return line, true
		}
	}
	return "", false
}

// waitForReadyPods polls until the given function returns at least one ready
// pod, and returns the ready pods.
func waitForReadyPods(ctx context.Context, pods func(context.Context) ([]corev1.Pod, error)) ([]corev1.Pod, error) {
	var ready []corev1.Pod
	if err := wait.PollUntilContextCancel(ctx, pollDuration, true, func(ctx context.Context) (bool, error) {
		all, err := pods(ctx)
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		ready = kube.PodsReady(all)
		return len(ready) > 0, nil
	}); err != nil {
		return nil, err
	}
	return ready, nil
}

func containerHasPort(pod *corev1.Pod, container string, port int32) bool {
	for _, c := range pod.Spec.Containers {
		if c.Name != container {
			continue
		}
		for _, p := range c.Ports {
			if p.ContainerPort == port {
				return true
			}
		}
	}
	return false
}

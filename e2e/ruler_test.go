// Copyright 2022 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package e2e

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	gcmpb "cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"github.com/GoogleCloudPlatform/prometheus-engine/e2e/kube"
	"github.com/GoogleCloudPlatform/prometheus-engine/pkg/operator"
	monitoringv1 "github.com/GoogleCloudPlatform/prometheus-engine/pkg/operator/apis/monitoring/v1"
	"github.com/google/go-cmp/cmp"
	"github.com/prometheus/client_golang/api"
	prometheus "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/types/known/timestamppb"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/cert"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const configReloaderContainerName = "config-reloader"

func TestRuleEvaluatorNoCompression(t *testing.T) {
	testRuleEvaluator(t, monitoringv1.OperatorFeatures{
		Config: monitoringv1.ConfigSpec{
			Compression: monitoringv1.CompressionNone,
		},
	})
}

func TestRuleEvaluatorGzipCompression(t *testing.T) {
	testRuleEvaluator(t, monitoringv1.OperatorFeatures{
		Config: monitoringv1.ConfigSpec{
			Compression: monitoringv1.CompressionGzip,
		},
	})
}

func testRuleEvaluator(t *testing.T, features monitoringv1.OperatorFeatures) {
	ctx := contextWithDeadline(t)
	kubeClient, restConfig, err := setupCluster(ctx, t)
	if err != nil {
		t.Fatalf("error instantiating clients. err: %s", err)
	}

	t.Run("rule-evaluator-deployed", testRuleEvaluatorDeployed(ctx, kubeClient))
	t.Run("rule-evaluator-operatorconfig", testRuleEvaluatorOperatorConfig(ctx, kubeClient, features))
	// TODO(pintohutch): testing the generated secrets and config can be
	// brittle as the checks need to be precise and could break if mechanics or
	// formatting changes in the future.
	// Ideally this is replaced by a true e2e test that deploys a custom
	// secured alertmanager and successfully sends alerts to it.
	t.Run("rule-evaluator-secrets", testRuleEvaluatorSecrets(ctx, kubeClient))
	t.Run("rule-evaluator-configuration", testRuleEvaluatorConfiguration(ctx, kubeClient))

	t.Run("rules-create", testCreateRules(ctx, restConfig, kubeClient, operator.DefaultOperatorNamespace, metav1.NamespaceDefault, features))
	t.Run("rules-invalid-status-events", testInvalidRulesStatusAndEvents(ctx, kubeClient, operator.DefaultOperatorNamespace, metav1.NamespaceDefault))
	if !skipGCM {
		t.Run("rules-gcm", testValidateRuleEvaluationMetrics(ctx, restConfig, kubeClient))
	}
	t.Run("rules-service", testRuleEvaluatorService(ctx, restConfig, kubeClient, operator.DefaultOperatorNamespace))
}

func testRuleEvaluatorDeployed(ctx context.Context, kubeClient client.Client) func(*testing.T) {
	return func(t *testing.T) {
		t.Log("checking rule-evaluator is running")

		err := wait.PollUntilContextCancel(ctx, pollDuration, false, func(ctx context.Context) (bool, error) {
			deploy := appsv1.Deployment{
				Name:      operator.NameRuleEvaluator,
				Namespace: operator.DefaultOperatorNamespace,
			}
			if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(&deploy), &deploy); err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				return false, fmt.Errorf("getting rule-evaluator Deployment failed: %w", err)
			}
			if *deploy.Spec.Replicas != deploy.Status.ReadyReplicas {
				return false, nil
			}

			// Assert we have the expected annotations.
			if got := deploy.Spec.Template.Annotations["components.gke.io/component-name"]; got != "managed_prometheus" {
				return false, fmt.Errorf("unexpected component-name annotation: got %q, want %q", got, "managed_prometheus")
			}
			if got := deploy.Spec.Template.Annotations["cluster-autoscaler.kubernetes.io/safe-to-evict"]; got != "true" {
				return false, fmt.Errorf("unexpected safe-to-evict annotation: got %q, want %q", got, "true")
			}
			return true, nil
		})
		if err != nil {
			t.Fatalf("failed waiting for generated rule-evaluator deployment: %s", err)
		}
	}
}

func testRuleEvaluatorOperatorConfig(ctx context.Context, kubeClient client.Client, features monitoringv1.OperatorFeatures) func(*testing.T) {
	return func(t *testing.T) {
		t.Log("checking rule-evaluator is configured")

		if err := updateOperatorConfig(ctx, kubeClient, func(config *monitoringv1.OperatorConfig) {
			// Configure.
			config.Rules.ExternalLabels = map[string]string{
				"external_key": "external_val",
			}
			config.Rules.GeneratorURL = "http://example.com/"
			config.Features = features
		}); err != nil {
			t.Fatalf("update operatorconfig: %s", err)
		}
	}
}

func testRuleEvaluatorSecrets(ctx context.Context, kubeClient client.Client) func(*testing.T) {
	return func(t *testing.T) {
		cert, key, err := cert.GenerateSelfSignedCertKey("test", nil, nil)
		if err != nil {
			t.Errorf("generating tls cert and key pair: %s", err)
		}

		tlsPair := corev1.Secret{
			Name:      "alertmanager-authorization",
			Namespace: operator.DefaultPublicNamespace,
			Data: map[string][]byte{
				"token": []byte("auth-bearer-password"),
			},
		}
		authToken := corev1.Secret{
			Name:      "alertmanager-tls",
			Namespace: operator.DefaultPublicNamespace,
			Data: map[string][]byte{
				"cert": cert,
				"key":  key,
			},
		}

		if err := kubeClient.Create(ctx, &tlsPair); err != nil {
			t.Errorf("creating tls secret: %s", err)
		}
		if err := kubeClient.Create(ctx, &authToken); err != nil {
			t.Errorf("creating tls secret: %s", err)
		}

		if err := createRuleEvaluatorOperatorConfig(ctx, kubeClient, "alertmanager-tls", "alertmanager-authorization"); err != nil {
			t.Errorf("creating operatorconfig: %s", err)
		}

		// Verify contents but without the GCP SA credentials file to not leak secrets in tests logs.
		// Whether the contents were copied correctly is implicitly verified by the credentials working.
		want := map[string][]byte{
			fmt.Sprintf("secret_%s_alertmanager-tls_cert", operator.DefaultPublicNamespace):            cert,
			fmt.Sprintf("secret_%s_alertmanager-tls_key", operator.DefaultPublicNamespace):             key,
			fmt.Sprintf("secret_%s_alertmanager-authorization_token", operator.DefaultPublicNamespace): []byte("auth-bearer-password"),
		}
		err = wait.PollUntilContextCancel(ctx, pollDuration, false, func(ctx context.Context) (bool, error) {
			secret := corev1.Secret{
				Name:      operator.RulesSecretName,
				Namespace: operator.DefaultOperatorNamespace,
			}
			if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(&secret), &secret); err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				return false, fmt.Errorf("get secret: %w", err)
			}

			// Ensure secret contains the expected keys.
			for k, want := range want {
				if got, ok := secret.Data[k]; !ok {
					err = fmt.Errorf("expected key not found: %s", err)
					t.Logf("diff for rules secret: %s", err)
				} else if diff := cmp.Diff(want, got); diff != "" {
					err = fmt.Errorf("unexpected secret value (-want, +got): %s", diff)
					t.Logf("diff for rules secret: %s", err)
				}
			}
			return err == nil, nil
		})
		if err != nil {
			t.Fatalf("waiting for generated rule-evaluator config: %s", err)
		}
	}
}

func testRuleEvaluatorConfiguration(ctx context.Context, kubeClient client.Client) func(*testing.T) {
	return func(t *testing.T) {
		queryHTTPConfig := ""
		rwGoogleIAM := ""
		if !skipGCM {
			if explicitCredentialsConfigured() {
				queryHTTPConfig = fmt.Sprintf(`  http_config:
    google_iam:
        credentials_file: %s
`, collectorExplicitCredentials())
				rwGoogleIAM = fmt.Sprintf(`      google_iam:
        credentials_file: %s
`, collectorExplicitCredentials())
			} else {
				queryHTTPConfig = `  http_config:
    google_iam: {}
`
				rwGoogleIAM = `      google_iam: {}
`
			}
		}

		replace := func(s string) string {
			return strings.NewReplacer(
				"{namespace}", operator.DefaultOperatorNamespace,
				"{pubNamespace}", operator.DefaultPublicNamespace,
				"{projectID}", projectID,
				"{queryHTTPConfig}", queryHTTPConfig,
				"{rwGoogleIAM}", rwGoogleIAM,
			).Replace(s)
		}

		want := map[string]string{
			operator.RuleEvaluatorQueryConfigFilename: replace(`- scheme: https
  path_prefix: /v1/projects/{projectID}/location/global/prometheus
  static_configs:
    - monitoring.googleapis.com:443
{queryHTTPConfig}`),
			operator.RuleEvaluatorRemoteWriteConfigFilename: replace(`remote_write:
    - name: google_cloud
      url: https://monitoring.googleapis.com/v1/prometheus/api/v2/write
      protobuf_message: io.prometheus.write.v2.Request
      mode: stateless-st
      send_native_histograms: true
      headers:
        X-Goog-User-Project: {projectID}
      queue_config:
        max_samples_per_send: 200
        retry_on_http_429: true
{rwGoogleIAM}`),
			operator.RuleEvaluatorAlertmanagersConfigFilename: replace(`alertmanagers:
    - static_configs:
        - dns+alertmanager.{namespace}.svc:9093
      scheme: http
      timeout: 10s
      api_version: v2
    - http_config:
        bearer_token_file: /etc/secrets/secret_{pubNamespace}_alertmanager-authorization_token
        tls_config:
            cert_file: /etc/secrets/secret_{pubNamespace}_alertmanager-tls_cert
            key_file: /etc/secrets/secret_{pubNamespace}_alertmanager-tls_key
      static_configs:
        - dns+test-am.monitoring.svc:19093
      scheme: https
      path_prefix: /test
      timeout: 30s
      api_version: v2
`),
		}

		wantArgs := []string{
			fmt.Sprintf("--label=cluster=%q", cluster),
			`--label=external_key="external_val"`,
			fmt.Sprintf("--label=location=%q", location),
			fmt.Sprintf("--label=project_id=%q", projectID),
			"--alert.query-url=http://example.com",
			"--alert.query-template=/graph?g0.expr={{.Expr}}&g0.tab=1",
		}

		err := wait.PollUntilContextCancel(ctx, pollDuration, false, func(ctx context.Context) (bool, error) {
			cm := corev1.ConfigMap{
				Name:      operator.NameRuleEvaluator,
				Namespace: operator.DefaultOperatorNamespace,
			}
			if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(&cm), &cm); err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				return false, fmt.Errorf("get configmap: %w", err)
			}
			if diff := cmp.Diff(want, cm.Data); diff != "" {
				t.Logf("diff for rules configmap (-want, +got): %s", diff)
				return false, nil
			}

			var deploy appsv1.Deployment
			if err := kubeClient.Get(ctx, client.ObjectKey{Namespace: operator.DefaultOperatorNamespace, Name: operator.NameRuleEvaluator}, &deploy); err != nil {
				return false, fmt.Errorf("get rule-evaluator deployment: %w", err)
			}
			container, err := kube.DeploymentContainer(&deploy, operator.RuleEvaluatorContainerName)
			if err != nil {
				return false, err
			}
			if deploy.Spec.Template.Annotations[operator.RuleEvaluatorConfigHashAnnotation] == "" {
				t.Log("rule-evaluator deployment missing config hash annotation")
				return false, nil
			}
			var gotManaged []string
			for _, arg := range container.Args {
				if strings.HasPrefix(arg, "--label=") ||
					strings.HasPrefix(arg, "--alert.query-url=") ||
					strings.HasPrefix(arg, "--alert.query-template=") {
					gotManaged = append(gotManaged, arg)
				}
			}
			if diff := cmp.Diff(wantArgs, gotManaged); diff != "" {
				t.Logf("diff for rule-evaluator managed args (-want, +got): %s", diff)
				return false, nil
			}
			return true, nil
		})
		if err != nil {
			t.Fatalf("failed waiting for generated rule-evaluator config: %s", err)
		}
	}
}

func createPortForwardClient(t *testing.T, restConfig *rest.Config, kubeClient client.Client) (*http.Client, error) {
	return kube.PortForwardClient(
		restConfig,
		kubeClient,
		writerFn(func(p []byte) (n int, err error) {
			t.Logf("portforward: info: %s", string(p))
			return len(p), nil
		}),
		writerFn(func(p []byte) (n int, err error) {
			t.Logf("portforward: error: %s", string(p))
			return len(p), nil
		}),
	)
}

func testRuleEvaluatorService(
	ctx context.Context,
	restConfig *rest.Config,
	kubeClient client.Client,
	systemNamespace string,
) func(*testing.T) {
	return func(t *testing.T) {
		var svc corev1.Service

		err := wait.PollUntilContextTimeout(ctx, 3*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
			if err := kubeClient.Get(ctx, client.ObjectKey{Namespace: systemNamespace, Name: "rule-evaluator"}, &svc); err != nil {
				return false, err
			}
			return true, nil
		})
		require.NoError(t, err)

		require.Len(t, svc.Spec.Ports, 1)
		require.Equal(t, int32(19092), svc.Spec.Ports[0].Port)
		require.Equal(t, int32(19092), svc.Spec.Ports[0].TargetPort.IntVal)

		// TODO: Alertmanager discovery still watches Endpoints which is deprecated.
		// Move to EndpointSlice eventually.
		var endpoints corev1.Endpoints //nolint:staticcheck

		err = wait.PollUntilContextTimeout(ctx, 3*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
			if err := kubeClient.Get(ctx, client.ObjectKey{Namespace: systemNamespace, Name: "rule-evaluator"}, &endpoints); err != nil {
				return false, err
			}
			return len(endpoints.Subsets) > 0 && len(endpoints.Subsets[0].Addresses) > 0, nil
		})
		if err != nil {
			podList, pErr := kube.DeploymentPods(ctx, kubeClient, systemNamespace, operator.NameRuleEvaluator)
			if pErr == nil && len(podList) > 0 {
				evalLogs, lErr := kube.PodLogs(ctx, restConfig, podList[0].Namespace, podList[0].Name, operator.RuleEvaluatorContainerName)
				if lErr == nil {
					t.Logf("rule-evaluator pod logs on service failure:\n%s", evalLogs)
				}
			}
		}
		require.NoError(t, err)

		require.Len(t, endpoints.Subsets, 1)
		require.Len(t, endpoints.Subsets[0].Addresses, 1)
		address := endpoints.Subsets[0].Addresses[0].IP

		require.Len(t, endpoints.Subsets[0].Ports, 1)
		port := endpoints.Subsets[0].Ports[0].Port

		httpClient, err := createPortForwardClient(t, restConfig, kubeClient)
		require.NoError(t, err, "failed to create port forward client")

		err = wait.PollUntilContextTimeout(ctx, 3*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
			_, err = getRules(ctx, httpClient, address, port)
			if err != nil {
				return false, fmt.Errorf("unable to get rules: %s", err)
			}

			return true, nil
		})

		require.NoError(t, err, "fetching rules failed, expected success, got error: %s", err)
	}
}

func testCreateRules(
	ctx context.Context,
	restConfig *rest.Config,
	kubeClient client.Client,
	systemNamespace,
	userNamespace string,
	features monitoringv1.OperatorFeatures,
) func(*testing.T) {
	return func(t *testing.T) {
		t.Log("creating rules")

		replace := strings.NewReplacer(
			"{project_id}", projectID,
			"{cluster}", cluster,
			"{location}", location,
			"{namespace}", userNamespace,
		).Replace

		// Create multiple rules in the cluster and expect their scoped equivalents
		// to be present in the generated rule file.
		if err := kubeClient.Create(ctx, &monitoringv1.GlobalRules{
			Name: userNamespace + "-global-rules",
			Spec: monitoringv1.RulesSpec{
				Groups: []monitoringv1.RuleGroup{
					{
						Name: "group-1",
						Rules: []monitoringv1.Rule{
							{
								Record: "bar",
								Expr:   "avg(up)",
								Labels: map[string]string{
									"flavor": "test",
								},
							},
						},
					},
				},
			},
		}); err != nil {
			t.Fatal(err)
		}

		if err := kubeClient.Create(ctx, &monitoringv1.ClusterRules{
			Name: userNamespace + "-cluster-rules",
			Spec: monitoringv1.RulesSpec{
				Groups: []monitoringv1.RuleGroup{
					{
						Name: "group-1",
						Rules: []monitoringv1.Rule{
							{
								Record: "foo",
								Expr:   "sum(up)",
								Labels: map[string]string{
									"flavor": "test",
								},
							},
						},
					},
				},
			},
		}); err != nil {
			t.Fatal(err)
		}

		if err := kubeClient.Create(ctx, &monitoringv1.Rules{
			Name:      "rules",
			Namespace: userNamespace,
			Spec: monitoringv1.RulesSpec{
				Groups: []monitoringv1.RuleGroup{
					{
						Name:     "group-1",
						Interval: "5s",
						Rules: []monitoringv1.Rule{
							{
								Alert: "Bar",
								Expr:  "avg(down) > 1",
								Annotations: map[string]string{
									"description": "bar avg down",
								},
								Labels: map[string]string{
									"flavor": "test",
								},
							},
							{
								Record: "always_one",
								Expr:   "vector(1)",
							},
						},
					},
				},
			},
		}); err != nil {
			t.Fatal(err)
		}

		want := map[string]string{
			"empty.yaml": "",
			replace("globalrules__{namespace}-global-rules.yaml"): replace(`groups:
  - name: group-1
    interval: 1m
    rules:
      - record: bar
        expr: avg(up)
        labels:
          flavor: test
`),
			replace("clusterrules__{namespace}-cluster-rules.yaml"): replace(`groups:
  - name: group-1
    interval: 1m
    rules:
      - record: foo
        expr: sum(up{cluster="{cluster}",location="{location}",project_id="{project_id}"})
        labels:
          cluster: {cluster}
          flavor: test
          location: {location}
          project_id: {project_id}
`),
			replace("rules__{namespace}__rules.yaml"): replace(`groups:
  - name: group-1
    interval: 5s
    rules:
      - alert: Bar
        expr: avg(down{cluster="{cluster}",location="{location}",namespace="{namespace}",project_id="{project_id}"}) > 1
        labels:
          cluster: {cluster}
          flavor: test
          location: {location}
          namespace: {namespace}
          project_id: {project_id}
        annotations:
          description: bar avg down
      - record: always_one
        expr: vector(1)
        labels:
          cluster: {cluster}
          location: {location}
          namespace: {namespace}
          project_id: {project_id}
`),
		}

		var diff string

		err := wait.PollUntilContextTimeout(ctx, 3*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
			var cm corev1.ConfigMap
			if err := kubeClient.Get(ctx, client.ObjectKey{Namespace: systemNamespace, Name: "rules-generated"}, &cm); err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				return false, fmt.Errorf("get ConfigMap: %w", err)
			}
			data := cm.Data
			if features.Config.Compression == monitoringv1.CompressionGzip {
				// When compression is enabled, we expect the config map with recording
				// rules to be compressed with gzip. Decompress all files for validation.
				for key, compressedData := range cm.BinaryData {
					r, err := gzip.NewReader(bytes.NewReader(compressedData))
					if err != nil {
						t.Fatal(err)
					}
					decompressed, err := io.ReadAll(r)
					if err != nil {
						t.Fatal(err)
					}
					if _, ok := data[key]; ok {
						t.Errorf("duplicate ConfigMap key %q", key)
					}
					data[key] = string(decompressed)
				}
			}

			diff = cmp.Diff(want, data)
			return diff == "", nil
		})
		if err != nil {
			t.Errorf("diff (-want, +got): %s", diff)
			t.Fatalf("failed waiting for generated rules: %s", err)
		}

		httpClient, err := kube.PortForwardClient(
			restConfig,
			kubeClient,
			writerFn(func(p []byte) (n int, err error) {
				t.Logf("portforward: info: %s", string(p))
				return len(p), nil
			}),
			writerFn(func(p []byte) (n int, err error) {
				t.Logf("portforward: error: %s", string(p))
				return len(p), nil
			}),
		)
		if err != nil {
			t.Fatalf("failed to create port forward client: %s", err)
		}

		if err := kube.WaitForDeploymentReady(ctx, kubeClient, systemNamespace, operator.NameRuleEvaluator); err != nil {
			t.Errorf("rule-evaluator is not ready: %s", err)
			out := strings.Builder{}
			if err := kube.Debug(t.Context(), restConfig, kubeClient, &appsv1.Deployment{
				Namespace: systemNamespace,
				Name:      operator.NameRuleEvaluator,
			}, &out,
			); err != nil {
				t.Fatalf("unable to debug: %s", err)
			}
			t.Fatalf("debug:\n%s", out.String())
		}
		var pod *corev1.Pod
		wantRules := []string{"alert:Bar", "record:always_one", "record:bar", "record:foo"}
		err = wait.PollUntilContextTimeout(ctx, 3*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
			var podErr error
			pod, podErr = ruleEvaluatorPod(ctx, kubeClient, systemNamespace)
			if podErr != nil {
				t.Logf("unable to get ready rule-evaluator pod: %s", podErr)
				return false, nil
			}
			rulesRes, err := getRules(ctx, httpClient, pod.Status.PodIP, 19092)
			if err != nil {
				t.Logf("unable to check rule-evaluator rules: %s", err)
				return false, nil
			}
			var gotRules []string
			for _, g := range rulesRes.Groups {
				for _, r := range g.Rules {
					switch rule := r.(type) {
					case prometheus.RecordingRule:
						gotRules = append(gotRules, "record:"+rule.Name)
					case prometheus.AlertingRule:
						gotRules = append(gotRules, "alert:"+rule.Name)
					}
				}
			}
			slices.Sort(gotRules)
			if diff := cmp.Diff(wantRules, gotRules); diff != "" {
				t.Logf("unexpected loaded rules (-want, +got): %s", diff)
				return false, nil
			}
			return true, nil
		})
		if err != nil {
			t.Fatalf("failed waiting for rule-evaluator to load rules: %s", err)
		}

		logs, err := kube.PodLogs(ctx, restConfig, pod.Namespace, pod.Name, configReloaderContainerName)
		if err != nil {
			t.Fatalf("unable to fetch rule-evaluator config-reloader logs: %s", err)
		}
		line, err := logsError(logs)
		if err != nil {
			t.Fatalf("unable to read logs: %s", err)
		}
		if line != "" {
			t.Fatalf("found error in rule-evaluator config-reloader logs: %s", line)
		}
	}
}

func testInvalidRulesStatusAndEvents(
	ctx context.Context,
	kubeClient client.Client,
	systemNamespace,
	userNamespace string,
) func(*testing.T) {
	return func(t *testing.T) {
		t.Log("creating invalid rules resources and verifying status conditions and warning events")

		invalidRules := &monitoringv1.Rules{
			Name:      "invalid-rules",
			Namespace: userNamespace,
			Spec: monitoringv1.RulesSpec{
				Groups: []monitoringv1.RuleGroup{
					{
						Name: "invalid-group",
						Rules: []monitoringv1.Rule{
							{
								Record: "bad_expr",
								Expr:   "sum(rate(up[5m])",
							},
							{
								Record: "bad_scope",
								Expr:   `up{namespace="other-ns"}`,
							},
						},
					},
				},
			},
		}
		if err := kubeClient.Create(ctx, invalidRules); err != nil {
			t.Fatalf("expected invalid Rules to pass admission and be validated by operator, got: %v", err)
		}
		t.Cleanup(func() {
			if err := kubeClient.Delete(ctx, invalidRules); err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("delete invalid Rules: %v", err)
			}
		})

		invalidClusterRules := &monitoringv1.ClusterRules{
			Name: userNamespace + "-invalid-cluster-rules",
			Spec: monitoringv1.RulesSpec{
				Groups: []monitoringv1.RuleGroup{
					{
						Name: "invalid-cluster-group",
						Rules: []monitoringv1.Rule{
							{
								Record: "bad_cluster_expr",
								Expr:   "rate(up[5m]",
							},
						},
					},
				},
			},
		}
		if err := kubeClient.Create(ctx, invalidClusterRules); err != nil {
			t.Fatalf("expected invalid ClusterRules to pass admission and be validated by operator, got: %v", err)
		}
		t.Cleanup(func() {
			if err := kubeClient.Delete(ctx, invalidClusterRules); err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("delete invalid ClusterRules: %v", err)
			}
		})

		invalidGlobalRules := &monitoringv1.GlobalRules{
			Name: userNamespace + "-invalid-global-rules",
			Spec: monitoringv1.RulesSpec{
				Groups: []monitoringv1.RuleGroup{
					{
						Name: "invalid-global-group",
						Rules: []monitoringv1.Rule{
							{
								Record: "bad_global_expr",
								Expr:   "avg by (",
							},
						},
					},
				},
			},
		}
		if err := kubeClient.Create(ctx, invalidGlobalRules); err != nil {
			t.Fatalf("expected invalid GlobalRules to pass admission and be validated by operator, got: %v", err)
		}
		t.Cleanup(func() {
			if err := kubeClient.Delete(ctx, invalidGlobalRules); err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("delete invalid GlobalRules: %v", err)
			}
		})

		checkInvalidStatus := func(conds []monitoringv1.MonitoringCondition, wantSubstrs ...string) bool {
			if len(conds) != 1 {
				return false
			}
			c := conds[0]
			if c.Type != monitoringv1.ConfigurationCreateSuccess || c.Status != corev1.ConditionFalse || c.Reason != "RuleConfigError" {
				return false
			}
			for _, sub := range wantSubstrs {
				if !strings.Contains(c.Message, sub) {
					return false
				}
			}
			return true
		}

		err := wait.PollUntilContextTimeout(ctx, pollDuration, 1*time.Minute, true, func(ctx context.Context) (bool, error) {
			var gotRules monitoringv1.Rules
			if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(invalidRules), &gotRules); err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				return false, fmt.Errorf("get invalid Rules: %w", err)
			}
			if !checkInvalidStatus(gotRules.Status.Conditions, "could not parse expression", "conflicting label matcher") {
				return false, nil
			}

			var gotClusterRules monitoringv1.ClusterRules
			if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(invalidClusterRules), &gotClusterRules); err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				return false, fmt.Errorf("get invalid ClusterRules: %w", err)
			}
			if !checkInvalidStatus(gotClusterRules.Status.Conditions, "could not parse expression") {
				return false, nil
			}

			var gotGlobalRules monitoringv1.GlobalRules
			if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(invalidGlobalRules), &gotGlobalRules); err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				return false, fmt.Errorf("get invalid GlobalRules: %w", err)
			}
			if !checkInvalidStatus(gotGlobalRules.Status.Conditions, "could not parse expression") {
				return false, nil
			}

			var sysEvents eventsv1.EventList
			if err := kubeClient.List(ctx, &sysEvents, client.InNamespace(systemNamespace)); err != nil {
				return false, fmt.Errorf("list system events: %w", err)
			}
			hasWorkloadEvent := func(kind, ns, name string) bool {
				for _, ev := range sysEvents.Items {
					if ev.Type == corev1.EventTypeWarning &&
						ev.Reason == "RuleConfigError" &&
						ev.Action == "Ignored" &&
						ev.Regarding.Kind == "Deployment" &&
						ev.Regarding.Name == operator.NameOperator &&
						ev.Related != nil &&
						ev.Related.Kind == kind &&
						ev.Related.Namespace == ns &&
						ev.Related.Name == name {
						return true
					}
				}
				return false
			}
			if !hasWorkloadEvent("Rules", userNamespace, invalidRules.Name) ||
				!hasWorkloadEvent("ClusterRules", "", invalidClusterRules.Name) ||
				!hasWorkloadEvent("GlobalRules", "", invalidGlobalRules.Name) {
				return false, nil
			}

			var userEvents eventsv1.EventList
			if err := kubeClient.List(ctx, &userEvents, client.InNamespace(userNamespace)); err != nil {
				return false, fmt.Errorf("list user namespace events: %w", err)
			}
			hasUserEvent := false
			for _, ev := range userEvents.Items {
				if ev.Type == corev1.EventTypeWarning &&
					ev.Reason == "RuleConfigError" &&
					ev.Action == "Ignored" &&
					ev.Regarding.Kind == "Rules" &&
					ev.Regarding.Namespace == userNamespace &&
					ev.Regarding.Name == invalidRules.Name {
					hasUserEvent = true
					break
				}
			}
			if !hasUserEvent {
				return false, nil
			}

			var cm corev1.ConfigMap
			if err := kubeClient.Get(ctx, client.ObjectKey{Namespace: systemNamespace, Name: "rules-generated"}, &cm); err != nil {
				return false, fmt.Errorf("get rules-generated ConfigMap: %w", err)
			}
			for _, badKey := range []string{
				fmt.Sprintf("rules__%s__%s.yaml", userNamespace, invalidRules.Name),
				fmt.Sprintf("clusterrules__%s.yaml", invalidClusterRules.Name),
				fmt.Sprintf("globalrules__%s.yaml", invalidGlobalRules.Name),
			} {
				if _, ok := cm.Data[badKey]; ok {
					return false, fmt.Errorf("unexpected invalid rule file %q in ConfigMap Data", badKey)
				}
				if _, ok := cm.BinaryData[badKey]; ok {
					return false, fmt.Errorf("unexpected invalid rule file %q in ConfigMap BinaryData", badKey)
				}
			}
			for _, validKey := range []string{
				fmt.Sprintf("rules__%s__rules.yaml", userNamespace),
				fmt.Sprintf("clusterrules__%s-cluster-rules.yaml", userNamespace),
				fmt.Sprintf("globalrules__%s-global-rules.yaml", userNamespace),
			} {
				if cm.Data[validKey] == "" && len(cm.BinaryData[validKey]) == 0 {
					return false, fmt.Errorf("expected valid rule file %q to remain non-empty in ConfigMap", validKey)
				}
			}

			return true, nil
		})
		if err != nil {
			t.Fatalf("failed waiting for invalid rules status conditions and events: %v", err)
		}
	}
}

func testValidateRuleEvaluationMetrics(
	ctx context.Context,
	restConfig *rest.Config,
	kubeClient client.Client,
) func(*testing.T) {
	return func(t *testing.T) {
		t.Log("checking for metrics in Cloud Monitoring")

		// Wait for metric data to show up in Cloud Monitoring.
		metricClient, err := newMetricClient(ctx)
		if err != nil {
			t.Fatalf("create metric client: %s", err)
		}
		defer metricClient.Close()

		err = wait.PollUntilContextTimeout(ctx, 3*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
			now := time.Now()

			// Validate the majority of labels being set correctly by filtering along them.
			iter := metricClient.ListTimeSeries(ctx, &gcmpb.ListTimeSeriesRequest{
				Name: fmt.Sprintf("projects/%s", projectID),
				Filter: fmt.Sprintf(`
				resource.type = "prometheus_target" AND
				resource.labels.project_id = "%s" AND
				resource.labels.location = "%s" AND
				resource.labels.cluster = "%s" AND
				resource.labels.namespace = "%s" AND
				metric.type = "prometheus.googleapis.com/always_one/gauge" AND
				metric.labels.external_key = "external_val"
				`,
					projectID, location, cluster, "default",
				),
				Interval: &gcmpb.TimeInterval{
					EndTime:   timestamppb.New(now),
					StartTime: timestamppb.New(now.Add(-2 * time.Minute)),
				},
			})
			series, err := iter.Next()
			if errors.Is(err, iterator.Done) {
				t.Log("no data in GCM, retrying...")
				return false, nil
			} else if err != nil {
				return false, fmt.Errorf("querying metrics failed: %w", err)
			}
			if len(series.Points) == 0 {
				return false, errors.New("unexpected zero points in result series")
			}
			// We expect exactly one result.
			nextSeries, err := iter.Next()
			if !errors.Is(err, iterator.Done) {
				return false, fmt.Errorf("expected iterator to be done but got series %v and extra series %v: %w", series, nextSeries, err)
			}
			return true, nil
		})
		if err != nil {
			podList, pErr := kube.DeploymentPods(ctx, kubeClient, operator.DefaultOperatorNamespace, operator.NameRuleEvaluator)
			if pErr == nil && len(podList) > 0 {
				evalLogs, lErr := kube.PodLogs(ctx, restConfig, podList[0].Namespace, podList[0].Name, operator.RuleEvaluatorContainerName)
				if lErr == nil {
					t.Logf("rule-evaluator pod logs on GCM failure:\n%s", evalLogs)
				}
			}
			t.Fatalf("waiting for rule metrics to appear in GCM failed: %s", err)
		}
	}
}

// createRuleEvaluatorOperatorConfig ensures an OperatorConfig can be deployed
// that contains rule-evaluator configuration.
func createRuleEvaluatorOperatorConfig(ctx context.Context, kubeClient client.Client, certSecretName, tokenSecretName string) error {
	// Setup TLS secret selectors.
	certSecret := &corev1.SecretKeySelector{
		Name: certSecretName,
		Key:  "cert",
	}

	keySecret := certSecret.DeepCopy()
	keySecret.Key = "key"

	return updateOperatorConfig(ctx, kubeClient, func(config *monitoringv1.OperatorConfig) {
		config.Rules.Alerting = monitoringv1.AlertingSpec{
			Alertmanagers: []monitoringv1.AlertmanagerEndpoints{
				{
					Name:       "test-am",
					Namespace:  "monitoring",
					Port:       intstr.IntOrString{IntVal: 19093},
					Timeout:    "30s",
					APIVersion: "v2",
					PathPrefix: "/test",
					Scheme:     "https",
					Authorization: &monitoringv1.Authorization{
						Type: "Bearer",
						Credentials: &corev1.SecretKeySelector{
							Name: tokenSecretName,
							Key:  "token",
						},
					},
					TLS: &monitoringv1.TLSConfig{
						Cert: &monitoringv1.SecretOrConfigMap{
							Secret: certSecret,
						},
						KeySecret: keySecret,
					},
				},
			},
		}
	})
}

func ruleEvaluatorPod(ctx context.Context, kubeClient client.Client, namespace string) (*corev1.Pod, error) {
	podList, err := kube.DeploymentPods(ctx, kubeClient, namespace, operator.NameRuleEvaluator)
	if err != nil {
		return nil, err
	}
	podList = kube.PodsReady(podList)
	if len(podList) != 1 {
		return nil, fmt.Errorf("expected 1 pod, found %d", len(podList))
	}
	return &podList[0], nil
}

type writerFn func(p []byte) (n int, err error)

func (w writerFn) Write(p []byte) (n int, err error) {
	return w(p)
}

func getRules(ctx context.Context, httpClient *http.Client, address string, port int32) (*prometheus.RulesResult, error) {
	client, err := api.NewClient(api.Config{
		Address: fmt.Sprintf("http://%s:%d", address, port),
		Client:  httpClient,
	})
	if err != nil {
		return nil, fmt.Errorf("unable to create prometheus API client: %s", err)
	}

	v1api := prometheus.NewAPI(client)
	rules, err := v1api.Rules(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("unable to get rules: %s", err)
	}

	return &rules, nil
}

func logsError(logs string) (string, error) {
	for line := range strings.SplitSeq(logs, "\n") {
		if line == "" {
			continue
		}
		data := map[string]string{}
		if err := json.Unmarshal([]byte(line), &data); err != nil {
			return "", fmt.Errorf("unable to unmarshal log line: %s", err)
		}
		if data["level"] == "error" {
			return line, nil
		}
	}
	return "", nil
}

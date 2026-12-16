// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package operator

import (
	"bytes"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	texttemplate "text/template"
	"time"

	monitoringv1 "github.com/GoogleCloudPlatform/prometheus-engine/pkg/operator/apis/monitoring/v1"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestMakeRuleEvaluatorConfig(t *testing.T) {
	baseOpts := Options{
		ProjectID:         "cluster-project",
		Location:          "us-central1-c",
		Cluster:           "test-cluster",
		PublicNamespace:   DefaultPublicNamespace,
		OperatorNamespace: DefaultOperatorNamespace,
	}

	t.Run("default ADC with managed alertmanager", func(t *testing.T) {
		amSvc := &corev1.Service{
			Namespace: DefaultOperatorNamespace,
			Name:      NameAlertmanager,
			Spec: corev1.ServiceSpec{
				Ports: []corev1.ServicePort{{Port: 9093}},
			},
		}
		kubeClient := newFakeClientBuilder().WithObjects(amSvc).Build()
		r := newOperatorConfigReconciler(kubeClient, baseOpts, false)

		cm, secrets, err := r.makeRuleEvaluatorConfig(t.Context(), &monitoringv1.RuleEvaluatorSpec{
			ExternalLabels: map[string]string{
				"project_id": "cluster-project",
				"location":   "us-central1-c",
				"cluster":    "test-cluster",
			},
		})
		require.NoError(t, err)
		require.Empty(t, secrets)

		wantQuery := `- scheme: https
  path_prefix: /v1/projects/cluster-project/location/global/prometheus
  static_configs:
    - monitoring.googleapis.com:443
  http_config:
    google_iam: {}
`
		wantRW := `remote_write:
    - name: google_cloud
      url: https://monitoring.googleapis.com/v1/prometheus/api/v2/write
      protobuf_message: io.prometheus.write.v2.Request
      mode: stateless-st
      send_native_histograms: true
      headers:
        X-Goog-User-Project: cluster-project
      queue_config:
        max_samples_per_send: 200
        retry_on_http_429: true
      google_iam: {}
`
		wantAM := `alertmanagers:
    - static_configs:
        - dns+alertmanager.gmp-system.svc:9093
      scheme: http
      timeout: 10s
      api_version: v2
`
		require.Empty(t, cmp.Diff(wantQuery, cm.Data[RuleEvaluatorQueryConfigFilename]))
		require.Empty(t, cmp.Diff(wantRW, cm.Data[RuleEvaluatorRemoteWriteConfigFilename]))
		require.Empty(t, cmp.Diff(wantAM, cm.Data[RuleEvaluatorAlertmanagersConfigFilename]))
	})

	t.Run("explicit credentials, queryProjectID, and custom alertmanagers", func(t *testing.T) {
		credsSecret := &corev1.Secret{
			Namespace: DefaultPublicNamespace,
			Name:      "gcp-sa",
			Data:      map[string][]byte{"key.json": []byte(`{"type":"service_account"}`)},
		}
		authSecret := &corev1.Secret{
			Namespace: DefaultPublicNamespace,
			Name:      "am-auth",
			Data:      map[string][]byte{"token": []byte("secret-token")},
		}
		tlsSecret := &corev1.Secret{
			Namespace: DefaultPublicNamespace,
			Name:      "am-tls",
			Data: map[string][]byte{
				"ca":   []byte("ca-pem"),
				"cert": []byte("cert-pem"),
				"key":  []byte("key-pem"),
			},
		}
		kubeClient := newFakeClientBuilder().WithObjects(credsSecret, authSecret, tlsSecret).Build()
		r := newOperatorConfigReconciler(kubeClient, baseOpts, false)

		cm, secrets, err := r.makeRuleEvaluatorConfig(t.Context(), &monitoringv1.RuleEvaluatorSpec{
			QueryProjectID: "query-project",
			Credentials: &corev1.SecretKeySelector{
				Name: "gcp-sa",
				Key:  "key.json",
			},
			Alerting: monitoringv1.AlertingSpec{
				Alertmanagers: []monitoringv1.AlertmanagerEndpoints{
					{
						Namespace:  "monitoring",
						Name:       "am-numeric",
						Port:       intstr.FromInt32(9093),
						Scheme:     "https",
						PathPrefix: "/am",
						Timeout:    "30s",
						APIVersion: "v2",
						Authorization: &monitoringv1.Authorization{
							Type: "Bearer",
							Credentials: &corev1.SecretKeySelector{
								Name: "am-auth",
								Key:  "token",
							},
						},
						TLS: &monitoringv1.TLSConfig{
							CA:                 &monitoringv1.SecretOrConfigMap{Secret: &corev1.SecretKeySelector{Name: "am-tls", Key: "ca"}},
							Cert:               &monitoringv1.SecretOrConfigMap{Secret: &corev1.SecretKeySelector{Name: "am-tls", Key: "cert"}},
							KeySecret:          &corev1.SecretKeySelector{Name: "am-tls", Key: "key"},
							ServerName:         "am.example.com",
							InsecureSkipVerify: true,
						},
					},
					{
						Namespace: "monitoring",
						Name:      "am-named",
						Port:      intstr.FromString("web"),
					},
				},
			},
		})
		require.NoError(t, err)
		require.Contains(t, secrets, "secret_gmp-public_gcp-sa_key.json")
		require.Contains(t, secrets, "secret_gmp-public_am-auth_token")
		require.Contains(t, secrets, "secret_gmp-public_am-tls_ca")
		require.Contains(t, secrets, "secret_gmp-public_am-tls_cert")
		require.Contains(t, secrets, "secret_gmp-public_am-tls_key")

		require.Contains(t, cm.Data[RuleEvaluatorQueryConfigFilename], "path_prefix: /v1/projects/query-project/location/global/prometheus")
		require.Contains(t, cm.Data[RuleEvaluatorQueryConfigFilename], "credentials_file: /etc/secrets/secret_gmp-public_gcp-sa_key.json")
		require.Contains(t, cm.Data[RuleEvaluatorRemoteWriteConfigFilename], "credentials_file: /etc/secrets/secret_gmp-public_gcp-sa_key.json")
		require.Contains(t, cm.Data[RuleEvaluatorRemoteWriteConfigFilename], "X-Goog-User-Project: cluster-project")
		require.Contains(t, cm.Data[RuleEvaluatorAlertmanagersConfigFilename], "dns+am-numeric.monitoring.svc:9093")
		require.Contains(t, cm.Data[RuleEvaluatorAlertmanagersConfigFilename], "dnssrv+_web._tcp.am-named.monitoring.svc")
		require.Contains(t, cm.Data[RuleEvaluatorAlertmanagersConfigFilename], "bearer_token_file: /etc/secrets/secret_gmp-public_am-auth_token")
		require.Contains(t, cm.Data[RuleEvaluatorAlertmanagersConfigFilename], "ca_file: /etc/secrets/secret_gmp-public_am-tls_ca")
	})

	t.Run("disable GCM auth omits google_iam", func(t *testing.T) {
		opts := baseOpts
		opts.DisableRuleEvaluatorGCMAuth = true
		kubeClient := newFakeClientBuilder().Build()
		r := newOperatorConfigReconciler(kubeClient, opts, false)

		cm, _, err := r.makeRuleEvaluatorConfig(t.Context(), &monitoringv1.RuleEvaluatorSpec{})
		require.NoError(t, err)
		require.NotContains(t, cm.Data[RuleEvaluatorQueryConfigFilename], "google_iam")
		require.NotContains(t, cm.Data[RuleEvaluatorRemoteWriteConfigFilename], "google_iam")
		require.Equal(t, "alertmanagers: []\n", cm.Data[RuleEvaluatorAlertmanagersConfigFilename])
	})

	t.Run("unsupported alertmanager authorization type errors", func(t *testing.T) {
		kubeClient := newFakeClientBuilder().Build()
		r := newOperatorConfigReconciler(kubeClient, baseOpts, false)

		_, _, err := r.makeRuleEvaluatorConfig(t.Context(), &monitoringv1.RuleEvaluatorSpec{
			Alerting: monitoringv1.AlertingSpec{
				Alertmanagers: []monitoringv1.AlertmanagerEndpoints{
					{
						Namespace: "monitoring",
						Name:      "am",
						Port:      intstr.FromInt32(9093),
						Authorization: &monitoringv1.Authorization{
							Type: "Basic",
						},
					},
				},
			},
		})
		require.Error(t, err)
	})
}

func TestEnsureRuleEvaluatorDeployment(t *testing.T) {
	opts := Options{
		ProjectID:         "cluster-project",
		Location:          "us-central1-c",
		Cluster:           "test-cluster",
		PublicNamespace:   DefaultPublicNamespace,
		OperatorNamespace: DefaultOperatorNamespace,
	}
	deploy := &appsv1.Deployment{
		Namespace: DefaultOperatorNamespace,
		Name:      NameRuleEvaluator,
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Annotations: map[string]string{
					AnnotationMetricName: componentName,
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: RuleEvaluatorContainerName,
							Args: []string{
								"rule",
								"--http-address=:19092",
								`--label=stale="old"`,
								"--alert.query-url=http://old.example.com",
								"--alert.query-template=/old",
							},
						},
					},
				},
			},
		},
	}

	kubeClient := newFakeClientBuilder().WithObjects(deploy).Build()
	r := newOperatorConfigReconciler(kubeClient, opts, false)

	spec := &monitoringv1.RuleEvaluatorSpec{
		ExternalLabels: map[string]string{
			"project_id":   "cluster-project",
			"location":     "us-central1-c",
			"cluster":      "test-cluster",
			"external_key": "external_val",
		},
		GeneratorURL: "http://example.com/",
	}
	cmData := map[string]string{"query.yaml": "q1"}
	secretData := map[string][]byte{"s1": []byte("v1")}

	require.NoError(t, r.ensureRuleEvaluatorDeployment(t.Context(), spec, cmData, secretData))

	var got appsv1.Deployment
	require.NoError(t, kubeClient.Get(t.Context(), client.ObjectKeyFromObject(deploy), &got))
	wantArgs := []string{
		"rule",
		"--http-address=:19092",
		`--label=cluster="test-cluster"`,
		`--label=external_key="external_val"`,
		`--label=location="us-central1-c"`,
		`--label=project_id="cluster-project"`,
		"--alert.query-url=http://example.com",
		"--alert.query-template=/graph?g0.expr={{.Expr}}&g0.tab=1",
	}
	require.Equal(t, wantArgs, got.Spec.Template.Spec.Containers[0].Args)
	firstHash := got.Spec.Template.Annotations[RuleEvaluatorConfigHashAnnotation]
	require.NotEmpty(t, firstHash)
	require.Equal(t, componentName, got.Spec.Template.Annotations[AnnotationMetricName])

	// Re-reconciling with identical inputs is a no-op.
	rvBefore := got.ResourceVersion
	require.NoError(t, r.ensureRuleEvaluatorDeployment(t.Context(), spec, cmData, secretData))
	require.NoError(t, kubeClient.Get(t.Context(), client.ObjectKeyFromObject(deploy), &got))
	require.Equal(t, rvBefore, got.ResourceVersion)

	// Clearing GeneratorURL switches back to Cloud Console Metrics Explorer URL and changing config updates hash.
	spec.GeneratorURL = ""
	cmData["query.yaml"] = "q2"
	require.NoError(t, r.ensureRuleEvaluatorDeployment(t.Context(), spec, cmData, secretData))
	require.NoError(t, kubeClient.Get(t.Context(), client.ObjectKeyFromObject(deploy), &got))
	require.Contains(t, got.Spec.Template.Spec.Containers[0].Args, "--alert.query-url=https://console.cloud.google.com")
	require.Contains(t, got.Spec.Template.Spec.Containers[0].Args, "--alert.query-template="+cloudConsoleAlertQueryTemplate("cluster-project"))
	require.NotEqual(t, firstHash, got.Spec.Template.Annotations[RuleEvaluatorConfigHashAnnotation])
}

func TestCloudConsoleAlertQueryTemplate(t *testing.T) {
	funcs := texttemplate.FuncMap{
		"toJson": func(v any) (string, error) {
			var buf bytes.Buffer
			enc := json.NewEncoder(&buf)
			enc.SetEscapeHTML(false)
			if err := enc.Encode(v); err != nil {
				return "", err
			}
			return strings.TrimSuffix(buf.String(), "\n"), nil
		},
		"addDuration": func(t time.Time, d string) (time.Time, error) {
			dur, err := time.ParseDuration(d)
			if err != nil {
				return time.Time{}, err
			}
			return t.Add(dur), nil
		},
	}

	tmpl, err := texttemplate.New("url").Funcs(funcs).Parse(cloudConsoleAlertQueryTemplate("my-project"))
	require.NoError(t, err)

	firedAt := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	expr := `avg(down{namespace="default"}) > 1`
	var buf bytes.Buffer
	require.NoError(t, tmpl.Execute(&buf, struct {
		Expr    string
		RawExpr string
		FiredAt time.Time
	}{
		Expr:    url.QueryEscape(expr),
		RawExpr: expr,
		FiredAt: firedAt,
	}))

	parsed, err := url.Parse(cloudConsoleBaseURL + buf.String())
	require.NoError(t, err)
	require.Equal(t, "https", parsed.Scheme)
	require.Equal(t, "console.cloud.google.com", parsed.Host)
	require.Equal(t, "/monitoring/metrics-explorer;endTime=2026-12-16T08:00:00Z;startTime=2026-12-16T07:00:00Z", parsed.Path)
	require.Equal(t, "my-project", parsed.Query().Get("project"))
	require.JSONEq(t, `{"xyChart":{"dataSets":[{"prometheusQuery":"avg(down{namespace=\"default\"}) > 1"}]}}`, parsed.Query().Get("pageState"))
}

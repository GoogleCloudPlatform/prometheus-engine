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
	"context"
	"encoding/json"
	"errors"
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
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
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
		tlsCM := &corev1.ConfigMap{
			Namespace: DefaultPublicNamespace,
			Name:      "am-tls-cm",
			Data:      map[string]string{"ca.crt": "cm-ca-pem"},
			BinaryData: map[string][]byte{
				"client.crt": []byte("cm-cert-bin"),
			},
		}
		kubeClient := newFakeClientBuilder().WithObjects(credsSecret, authSecret, tlsSecret, tlsCM).Build()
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
						APIVersion: "v1",
						Authorization: &monitoringv1.Authorization{
							Type: "bearer",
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
						Authorization: &monitoringv1.Authorization{
							Type: "",
						},
					},
					{
						Namespace: "monitoring",
						Name:      "am-cm-tls",
						Port:      intstr.FromInt32(9094),
						TLS: &monitoringv1.TLSConfig{
							CA:   &monitoringv1.SecretOrConfigMap{ConfigMap: &corev1.ConfigMapKeySelector{Name: "am-tls-cm", Key: "ca.crt"}},
							Cert: &monitoringv1.SecretOrConfigMap{ConfigMap: &corev1.ConfigMapKeySelector{Name: "am-tls-cm", Key: "client.crt"}},
						},
					},
				},
			},
		})
		require.NoError(t, err)

		wantSecrets := map[string][]byte{
			"secret_gmp-public_gcp-sa_key.json":         []byte(`{"type":"service_account"}`),
			"secret_gmp-public_am-auth_token":           []byte("secret-token"),
			"secret_gmp-public_am-tls_ca":               []byte("ca-pem"),
			"secret_gmp-public_am-tls_cert":             []byte("cert-pem"),
			"secret_gmp-public_am-tls_key":              []byte("key-pem"),
			"configmap_gmp-public_am-tls-cm_ca.crt":     []byte("cm-ca-pem"),
			"configmap_gmp-public_am-tls-cm_client.crt": []byte("cm-cert-bin"),
		}
		require.Empty(t, cmp.Diff(wantSecrets, secrets))

		wantQuery := `- scheme: https
  path_prefix: /v1/projects/query-project/location/global/prometheus
  static_configs:
    - monitoring.googleapis.com:443
  http_config:
    google_iam:
        credentials_file: /etc/secrets/secret_gmp-public_gcp-sa_key.json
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
      google_iam:
        credentials_file: /etc/secrets/secret_gmp-public_gcp-sa_key.json
`
		wantAM := `alertmanagers:
    - http_config:
        bearer_token_file: /etc/secrets/secret_gmp-public_am-auth_token
        tls_config:
            ca_file: /etc/secrets/secret_gmp-public_am-tls_ca
            cert_file: /etc/secrets/secret_gmp-public_am-tls_cert
            key_file: /etc/secrets/secret_gmp-public_am-tls_key
            server_name: am.example.com
            insecure_skip_verify: true
      static_configs:
        - dns+am-numeric.monitoring.svc:9093
      scheme: https
      path_prefix: /am
      timeout: 30s
      api_version: v1
    - static_configs:
        - dnssrv+_web._tcp.am-named.monitoring.svc
      scheme: http
      timeout: 10s
      api_version: v2
    - http_config:
        tls_config:
            ca_file: /etc/secrets/configmap_gmp-public_am-tls-cm_ca.crt
            cert_file: /etc/secrets/configmap_gmp-public_am-tls-cm_client.crt
      static_configs:
        - dns+am-cm-tls.monitoring.svc:9094
      scheme: http
      timeout: 10s
      api_version: v2
`
		require.Empty(t, cmp.Diff(wantQuery, cm.Data[RuleEvaluatorQueryConfigFilename]))
		require.Empty(t, cmp.Diff(wantRW, cm.Data[RuleEvaluatorRemoteWriteConfigFilename]))
		require.Empty(t, cmp.Diff(wantAM, cm.Data[RuleEvaluatorAlertmanagersConfigFilename]))
	})

	t.Run("external label project_id override, path escaping, and zero-port managed service", func(t *testing.T) {
		amSvc := &corev1.Service{
			Namespace: DefaultOperatorNamespace,
			Name:      NameAlertmanager,
		}
		kubeClient := newFakeClientBuilder().WithObjects(amSvc).Build()
		r := newOperatorConfigReconciler(kubeClient, baseOpts, false)

		cm, _, err := r.makeRuleEvaluatorConfig(t.Context(), &monitoringv1.RuleEvaluatorSpec{
			ExternalLabels: map[string]string{"project_id": "override-project"},
			QueryProjectID: "query/proj?x",
		})
		require.NoError(t, err)
		require.Contains(t, cm.Data[RuleEvaluatorQueryConfigFilename], "path_prefix: /v1/projects/query%2Fproj%3Fx/location/global/prometheus")
		require.Contains(t, cm.Data[RuleEvaluatorRemoteWriteConfigFilename], "X-Goog-User-Project: override-project")
		require.Equal(t, "alertmanagers: []\n", cm.Data[RuleEvaluatorAlertmanagersConfigFilename])
	})

	t.Run("empty project ID omits X-Goog-User-Project header", func(t *testing.T) {
		opts := baseOpts
		opts.ProjectID = ""
		kubeClient := newFakeClientBuilder().Build()
		r := newOperatorConfigReconciler(kubeClient, opts, false)

		cm, _, err := r.makeRuleEvaluatorConfig(t.Context(), &monitoringv1.RuleEvaluatorSpec{})
		require.NoError(t, err)
		require.NotContains(t, cm.Data[RuleEvaluatorRemoteWriteConfigFilename], "X-Goog-User-Project")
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

	t.Run("non-NotFound error reading managed alertmanager service propagates", func(t *testing.T) {
		kubeClient := newFakeClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Service); ok && key.Name == NameAlertmanager {
					return errors.New("apiserver timeout")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
		r := newOperatorConfigReconciler(kubeClient, baseOpts, false)

		_, _, err := r.makeRuleEvaluatorConfig(t.Context(), &monitoringv1.RuleEvaluatorSpec{})
		require.ErrorContains(t, err, "apiserver timeout")
	})

	errorCases := []struct {
		name    string
		spec    *monitoringv1.RuleEvaluatorSpec
		wantErr string
	}{
		{
			name: "missing credentials secret",
			spec: &monitoringv1.RuleEvaluatorSpec{
				Credentials: &corev1.SecretKeySelector{Name: "missing", Key: "key.json"},
			},
			wantErr: "get service account credentials",
		},
		{
			name: "missing alertmanager port",
			spec: &monitoringv1.RuleEvaluatorSpec{
				Alerting: monitoringv1.AlertingSpec{
					Alertmanagers: []monitoringv1.AlertmanagerEndpoints{{Namespace: "monitoring", Name: "am"}},
				},
			},
			wantErr: "port must be specified",
		},
		{
			name: "invalid alertmanager timeout",
			spec: &monitoringv1.RuleEvaluatorSpec{
				Alerting: monitoringv1.AlertingSpec{
					Alertmanagers: []monitoringv1.AlertmanagerEndpoints{{
						Namespace: "monitoring",
						Name:      "am",
						Port:      intstr.FromInt32(9093),
						Timeout:   "not-a-duration",
					}},
				},
			},
			wantErr: "invalid timeout",
		},
		{
			name: "unsupported alertmanager scheme",
			spec: &monitoringv1.RuleEvaluatorSpec{
				Alerting: monitoringv1.AlertingSpec{
					Alertmanagers: []monitoringv1.AlertmanagerEndpoints{{
						Namespace: "monitoring",
						Name:      "am",
						Port:      intstr.FromInt32(9093),
						Scheme:    "ftp",
					}},
				},
			},
			wantErr: "unsupported scheme",
		},
		{
			name: "unsupported alertmanager API version",
			spec: &monitoringv1.RuleEvaluatorSpec{
				Alerting: monitoringv1.AlertingSpec{
					Alertmanagers: []monitoringv1.AlertmanagerEndpoints{{
						Namespace:  "monitoring",
						Name:       "am",
						Port:       intstr.FromInt32(9093),
						APIVersion: "v3",
					}},
				},
			},
			wantErr: "unsupported API version",
		},
		{
			name: "unsupported alertmanager authorization type",
			spec: &monitoringv1.RuleEvaluatorSpec{
				Alerting: monitoringv1.AlertingSpec{
					Alertmanagers: []monitoringv1.AlertmanagerEndpoints{{
						Namespace:     "monitoring",
						Name:          "am",
						Port:          intstr.FromInt32(9093),
						Authorization: &monitoringv1.Authorization{Type: "Basic"},
					}},
				},
			},
			wantErr: "unsupported alertmanager authorization type",
		},
		{
			name: "missing alertmanager auth secret",
			spec: &monitoringv1.RuleEvaluatorSpec{
				Alerting: monitoringv1.AlertingSpec{
					Alertmanagers: []monitoringv1.AlertmanagerEndpoints{{
						Namespace: "monitoring",
						Name:      "am",
						Port:      intstr.FromInt32(9093),
						Authorization: &monitoringv1.Authorization{
							Credentials: &corev1.SecretKeySelector{Name: "missing", Key: "token"},
						},
					}},
				},
			},
			wantErr: "get secret",
		},
		{
			name: "unsupported TLS minVersion",
			spec: &monitoringv1.RuleEvaluatorSpec{
				Alerting: monitoringv1.AlertingSpec{
					Alertmanagers: []monitoringv1.AlertmanagerEndpoints{{
						Namespace: "monitoring",
						Name:      "am",
						Port:      intstr.FromInt32(9093),
						TLS:       &monitoringv1.TLSConfig{MinVersion: "TLS13"},
					}},
				},
			},
			wantErr: "TLS minVersion/maxVersion are not supported",
		},
		{
			name: "unsupported TLS maxVersion",
			spec: &monitoringv1.RuleEvaluatorSpec{
				Alerting: monitoringv1.AlertingSpec{
					Alertmanagers: []monitoringv1.AlertmanagerEndpoints{{
						Namespace: "monitoring",
						Name:      "am",
						Port:      intstr.FromInt32(9093),
						TLS:       &monitoringv1.TLSConfig{MaxVersion: "TLS12"},
					}},
				},
			},
			wantErr: "TLS minVersion/maxVersion are not supported",
		},
		{
			name: "missing TLS CA configmap",
			spec: &monitoringv1.RuleEvaluatorSpec{
				Alerting: monitoringv1.AlertingSpec{
					Alertmanagers: []monitoringv1.AlertmanagerEndpoints{{
						Namespace: "monitoring",
						Name:      "am",
						Port:      intstr.FromInt32(9093),
						TLS: &monitoringv1.TLSConfig{
							CA: &monitoringv1.SecretOrConfigMap{ConfigMap: &corev1.ConfigMapKeySelector{Name: "missing-cm", Key: "ca"}},
						},
					}},
				},
			},
			wantErr: "get configmap",
		},
		{
			name: "missing TLS cert secret",
			spec: &monitoringv1.RuleEvaluatorSpec{
				Alerting: monitoringv1.AlertingSpec{
					Alertmanagers: []monitoringv1.AlertmanagerEndpoints{{
						Namespace: "monitoring",
						Name:      "am",
						Port:      intstr.FromInt32(9093),
						TLS: &monitoringv1.TLSConfig{
							Cert: &monitoringv1.SecretOrConfigMap{Secret: &corev1.SecretKeySelector{Name: "missing-cert", Key: "cert"}},
						},
					}},
				},
			},
			wantErr: "get secret",
		},
		{
			name: "missing TLS key secret",
			spec: &monitoringv1.RuleEvaluatorSpec{
				Alerting: monitoringv1.AlertingSpec{
					Alertmanagers: []monitoringv1.AlertmanagerEndpoints{{
						Namespace: "monitoring",
						Name:      "am",
						Port:      intstr.FromInt32(9093),
						TLS: &monitoringv1.TLSConfig{
							KeySecret: &corev1.SecretKeySelector{Name: "missing-key", Key: "key"},
						},
					}},
				},
			},
			wantErr: "get secret",
		},
	}
	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			kubeClient := newFakeClientBuilder().Build()
			r := newOperatorConfigReconciler(kubeClient, baseOpts, false)
			_, _, err := r.makeRuleEvaluatorConfig(t.Context(), tc.spec)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestMergeThanosRulerArgs(t *testing.T) {
	managed := []string{
		`--label=cluster="c1"`,
		"--alert.query-url=http://example.com",
		"--alert.query-template=/graph?g0.expr={{.Expr}}&g0.tab=1",
	}

	testCases := []struct {
		name     string
		existing []string
		want     []string
	}{
		{
			name: "replaces equals-syntax flags and preserves non-managed order",
			existing: []string{
				"rule",
				`--label=old="1"`,
				"--http-address=:19092",
				`--label=other="2"`,
				"--alert.query-url=http://old",
				"--log.format=json",
				"--alert.query-template=/old",
			},
			want: append([]string{"rule", "--http-address=:19092", "--log.format=json"}, managed...),
		},
		{
			name: "replaces space-separated flag value pairs",
			existing: []string{
				"rule",
				"--label", `old="1"`,
				"--http-address=:19092",
				"--alert.query-url", "http://old",
				"--alert.query-template", "/old",
				"--log.format=json",
			},
			want: append([]string{"rule", "--http-address=:19092", "--log.format=json"}, managed...),
		},
		{
			name: "handles trailing managed flag without separate value",
			existing: []string{
				"rule",
				"--http-address=:19092",
				"--label",
			},
			want: append([]string{"rule", "--http-address=:19092"}, managed...),
		},
		{
			name: "preserves non-managed flags with similar prefixes",
			existing: []string{
				"rule",
				"--labels=keep",
				"--label-foo=bar",
				"--alert.query-url-extra=keep",
				"--alert.query-template-extra=keep",
			},
			want: append([]string{
				"rule",
				"--labels=keep",
				"--label-foo=bar",
				"--alert.query-url-extra=keep",
				"--alert.query-template-extra=keep",
			}, managed...),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, mergeThanosRulerArgs(tc.existing, managed))
		})
	}
}

func TestThanosRulerManagedArgs(t *testing.T) {
	t.Run("empty labels and explicit Cloud Console metrics explorer URL", func(t *testing.T) {
		args, err := thanosRulerManagedArgs(nil, "my-proj", "https://console.cloud.google.com/monitoring/metrics-explorer/")
		require.NoError(t, err)
		require.Equal(t, []string{
			"--alert.query-url=https://console.cloud.google.com",
			"--alert.query-template=" + cloudConsoleAlertQueryTemplate("my-proj"),
		}, args)
	})

	t.Run("escapes quotes, special chars, and Kubernetes env expansion", func(t *testing.T) {
		args, err := thanosRulerManagedArgs(
			map[string]string{
				"env":   `prod "$(SECRET)" \ a=b`,
				"empty": "",
			},
			"my-proj",
			"https://prom.example.com/$(FOO)/",
		)
		require.NoError(t, err)
		require.Equal(t, []string{
			`--label=empty=""`,
			`--label=env="prod \"$$(SECRET)\" \\ a=b"`,
			"--alert.query-url=https://prom.example.com/$$(FOO)",
			"--alert.query-template=/graph?g0.expr={{.Expr}}&g0.tab=1",
		}, args)
	})

	t.Run("rejects invalid external label names", func(t *testing.T) {
		for _, badKey := range []string{"", "a=b", "\xff"} {
			_, err := thanosRulerManagedArgs(map[string]string{badKey: "v"}, "p", "")
			require.ErrorContains(t, err, "invalid external label name")
		}
	})
}

func TestRuleEvaluatorConfigHash(t *testing.T) {
	baseCM := map[string]string{
		"query.yaml":         "q1",
		"remote-write.yaml":  "rw1",
		"alertmanagers.yaml": "am1",
	}
	h1 := ruleEvaluatorConfigHash(baseCM, "10")
	require.Len(t, h1, 16)
	require.Equal(t, h1, ruleEvaluatorConfigHash(map[string]string{
		"alertmanagers.yaml": "am1",
		"query.yaml":         "q1",
		"remote-write.yaml":  "rw1",
	}, "10"))
	require.NotEqual(t, h1, ruleEvaluatorConfigHash(baseCM, "11"))
	require.NotEqual(t, h1, ruleEvaluatorConfigHash(map[string]string{
		"query.yaml":         "q2",
		"remote-write.yaml":  "rw1",
		"alertmanagers.yaml": "am1",
	}, "10"))
	require.Equal(t, ruleEvaluatorConfigHash(nil, "1"), ruleEvaluatorConfigHash(map[string]string{}, "1"))
}

func TestEnsureRuleEvaluatorDeployment(t *testing.T) {
	opts := Options{
		ProjectID:         "cluster-project",
		Location:          "us-central1-c",
		Cluster:           "test-cluster",
		PublicNamespace:   DefaultPublicNamespace,
		OperatorNamespace: DefaultOperatorNamespace,
	}

	t.Run("reconciles args, preserves sibling containers, and rolls on isolated changes", func(t *testing.T) {
		reloaderContainer := corev1.Container{
			Name: "config-reloader",
			Args: []string{"--listen-address=:19093"},
		}
		deploy := &appsv1.Deployment{
			Namespace: DefaultOperatorNamespace,
			Name:      NameRuleEvaluator,
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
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
							reloaderContainer,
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

		// Initializes nil annotations and updates args.
		require.NoError(t, r.ensureRuleEvaluatorDeployment(t.Context(), spec, cmData, "1"))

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
		require.Equal(t, reloaderContainer, got.Spec.Template.Spec.Containers[1])
		firstHash := got.Spec.Template.Annotations[RuleEvaluatorConfigHashAnnotation]
		require.NotEmpty(t, firstHash)

		// Re-reconciling with identical inputs is a no-op.
		rvBefore := got.ResourceVersion
		require.NoError(t, r.ensureRuleEvaluatorDeployment(t.Context(), spec, cmData, "1"))
		require.NoError(t, kubeClient.Get(t.Context(), client.ObjectKeyFromObject(deploy), &got))
		require.Equal(t, rvBefore, got.ResourceVersion)

		// Secret-RV-only change updates hash without changing args.
		require.NoError(t, r.ensureRuleEvaluatorDeployment(t.Context(), spec, cmData, "2"))
		require.NoError(t, kubeClient.Get(t.Context(), client.ObjectKeyFromObject(deploy), &got))
		secondHash := got.Spec.Template.Annotations[RuleEvaluatorConfigHashAnnotation]
		require.NotEqual(t, firstHash, secondHash)
		require.Equal(t, wantArgs, got.Spec.Template.Spec.Containers[0].Args)

		// ConfigMap-only change updates hash without changing args.
		cmData["query.yaml"] = "q2"
		require.NoError(t, r.ensureRuleEvaluatorDeployment(t.Context(), spec, cmData, "2"))
		require.NoError(t, kubeClient.Get(t.Context(), client.ObjectKeyFromObject(deploy), &got))
		thirdHash := got.Spec.Template.Annotations[RuleEvaluatorConfigHashAnnotation]
		require.NotEqual(t, secondHash, thirdHash)

		// Args-only change (clearing GeneratorURL + setting QueryProjectID) updates args without changing hash.
		spec.GeneratorURL = ""
		spec.QueryProjectID = "query-project"
		require.NoError(t, r.ensureRuleEvaluatorDeployment(t.Context(), spec, cmData, "2"))
		require.NoError(t, kubeClient.Get(t.Context(), client.ObjectKeyFromObject(deploy), &got))
		require.Contains(t, got.Spec.Template.Spec.Containers[0].Args, "--alert.query-url=https://console.cloud.google.com")
		require.Contains(t, got.Spec.Template.Spec.Containers[0].Args, "--alert.query-template="+cloudConsoleAlertQueryTemplate("query-project"))
		require.Equal(t, thirdHash, got.Spec.Template.Annotations[RuleEvaluatorConfigHashAnnotation])
	})

	t.Run("missing deployment is ignored", func(t *testing.T) {
		r := newOperatorConfigReconciler(newFakeClientBuilder().Build(), opts, false)
		require.NoError(t, r.ensureRuleEvaluatorDeployment(t.Context(), &monitoringv1.RuleEvaluatorSpec{}, map[string]string{}, "1"))
	})

	t.Run("legacy non-Thanos rule-evaluator deployment is skipped", func(t *testing.T) {
		deploy := &appsv1.Deployment{
			Namespace: DefaultOperatorNamespace,
			Name:      NameRuleEvaluator,
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{
							Name: RuleEvaluatorContainerName,
							Args: []string{"--config=/prometheus/config/config.yaml"},
						}},
					},
				},
			},
		}
		kubeClient := newFakeClientBuilder().WithObjects(deploy).Build()
		r := newOperatorConfigReconciler(kubeClient, opts, false)

		require.NoError(t, r.ensureRuleEvaluatorDeployment(t.Context(), &monitoringv1.RuleEvaluatorSpec{}, map[string]string{"query.yaml": "q"}, "1"))
		var got appsv1.Deployment
		require.NoError(t, kubeClient.Get(t.Context(), client.ObjectKeyFromObject(deploy), &got))
		require.Equal(t, []string{"--config=/prometheus/config/config.yaml"}, got.Spec.Template.Spec.Containers[0].Args)
		require.Empty(t, got.Spec.Template.Annotations)
	})

	t.Run("missing evaluator container errors", func(t *testing.T) {
		deploy := &appsv1.Deployment{
			Namespace: DefaultOperatorNamespace,
			Name:      NameRuleEvaluator,
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "other"}},
					},
				},
			},
		}
		r := newOperatorConfigReconciler(newFakeClientBuilder().WithObjects(deploy).Build(), opts, false)
		err := r.ensureRuleEvaluatorDeployment(t.Context(), &monitoringv1.RuleEvaluatorSpec{}, map[string]string{}, "1")
		require.ErrorContains(t, err, "missing container")
	})

	t.Run("non-NotFound Get error propagates", func(t *testing.T) {
		kubeClient := newFakeClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*appsv1.Deployment); ok {
					return errors.New("get boom")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
		r := newOperatorConfigReconciler(kubeClient, opts, false)
		require.ErrorContains(t, r.ensureRuleEvaluatorDeployment(t.Context(), &monitoringv1.RuleEvaluatorSpec{}, map[string]string{}, "1"), "get boom")
	})

	t.Run("Patch error propagates", func(t *testing.T) {
		deploy := &appsv1.Deployment{
			Namespace: DefaultOperatorNamespace,
			Name:      NameRuleEvaluator,
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{
							Name: RuleEvaluatorContainerName,
							Args: []string{"rule"},
						}},
					},
				},
			},
		}
		kubeClient := newFakeClientBuilder().WithObjects(deploy).WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, ok := obj.(*appsv1.Deployment); ok {
					return errors.New("patch boom")
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
		r := newOperatorConfigReconciler(kubeClient, opts, false)
		require.ErrorContains(t, r.ensureRuleEvaluatorDeployment(t.Context(), &monitoringv1.RuleEvaluatorSpec{}, map[string]string{"q": "1"}, "1"), "patch boom")
	})
}

func TestOperatorConfigReconcileRuleEvaluator(t *testing.T) {
	opts := Options{
		ProjectID:         "cluster-project",
		Location:          "us-central1-c",
		Cluster:           "test-cluster",
		PublicNamespace:   DefaultPublicNamespace,
		OperatorNamespace: DefaultOperatorNamespace,
	}
	req := reconcile.Request{
		Namespace: DefaultPublicNamespace,
		Name:      NameOperatorConfig,
	}
	oc := &monitoringv1.OperatorConfig{
		Namespace: DefaultPublicNamespace,
		Name:      NameOperatorConfig,
		Rules: monitoringv1.RuleEvaluatorSpec{
			Credentials: &corev1.SecretKeySelector{Name: "gcp-sa", Key: "key.json"},
		},
	}
	credsSecret := &corev1.Secret{
		Namespace: DefaultPublicNamespace,
		Name:      "gcp-sa",
		Data:      map[string][]byte{"key.json": []byte(`{"v":1}`)},
	}
	deploy := &appsv1.Deployment{
		Namespace: DefaultOperatorNamespace,
		Name:      NameRuleEvaluator,
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: RuleEvaluatorContainerName,
						Args: []string{"rule", "--http-address=:19092"},
					}},
				},
			},
		},
	}

	var createOrder []string
	kubeClient := newFakeClientBuilder().
		WithObjects(oc, credsSecret, deploy).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				switch o := obj.(type) {
				case *corev1.Secret:
					if o.Namespace == DefaultOperatorNamespace && o.Name == RulesSecretName {
						createOrder = append(createOrder, "secret/rules")
					}
				case *corev1.ConfigMap:
					if o.Namespace == DefaultOperatorNamespace && o.Name == NameRuleEvaluator {
						createOrder = append(createOrder, "cm/rule-evaluator")
					}
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()

	r := newOperatorConfigReconciler(kubeClient, opts, false)
	_, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, []string{"secret/rules", "cm/rule-evaluator"}, createOrder)

	var secretBefore corev1.Secret
	var cmBefore corev1.ConfigMap
	var deployBefore appsv1.Deployment
	require.NoError(t, kubeClient.Get(t.Context(), client.ObjectKey{Namespace: DefaultOperatorNamespace, Name: RulesSecretName}, &secretBefore))
	require.NoError(t, kubeClient.Get(t.Context(), client.ObjectKey{Namespace: DefaultOperatorNamespace, Name: NameRuleEvaluator}, &cmBefore))
	require.NoError(t, kubeClient.Get(t.Context(), client.ObjectKey{Namespace: DefaultOperatorNamespace, Name: NameRuleEvaluator}, &deployBefore))
	firstHash := deployBefore.Spec.Template.Annotations[RuleEvaluatorConfigHashAnnotation]
	require.NotEmpty(t, firstHash)

	// Second reconcile with unchanged inputs is a no-op across Secret, ConfigMap, and Deployment.
	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)

	var secretAfter corev1.Secret
	var cmAfter corev1.ConfigMap
	var deployAfter appsv1.Deployment
	require.NoError(t, kubeClient.Get(t.Context(), client.ObjectKey{Namespace: DefaultOperatorNamespace, Name: RulesSecretName}, &secretAfter))
	require.NoError(t, kubeClient.Get(t.Context(), client.ObjectKey{Namespace: DefaultOperatorNamespace, Name: NameRuleEvaluator}, &cmAfter))
	require.NoError(t, kubeClient.Get(t.Context(), client.ObjectKey{Namespace: DefaultOperatorNamespace, Name: NameRuleEvaluator}, &deployAfter))
	require.Equal(t, secretBefore.ResourceVersion, secretAfter.ResourceVersion)
	require.Equal(t, cmBefore.ResourceVersion, cmAfter.ResourceVersion)
	require.Equal(t, deployBefore.ResourceVersion, deployAfter.ResourceVersion)

	// Rotating the credentials secret bumps Secret/rules ResourceVersion and rolls the Deployment hash.
	var latestCreds corev1.Secret
	require.NoError(t, kubeClient.Get(t.Context(), client.ObjectKeyFromObject(credsSecret), &latestCreds))
	latestCreds.Data["key.json"] = []byte(`{"v":2}`)
	require.NoError(t, kubeClient.Update(t.Context(), &latestCreds))

	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)

	require.NoError(t, kubeClient.Get(t.Context(), client.ObjectKey{Namespace: DefaultOperatorNamespace, Name: RulesSecretName}, &secretAfter))
	require.NoError(t, kubeClient.Get(t.Context(), client.ObjectKey{Namespace: DefaultOperatorNamespace, Name: NameRuleEvaluator}, &deployAfter))
	require.NotEqual(t, secretBefore.ResourceVersion, secretAfter.ResourceVersion)
	require.Equal(t, []byte(`{"v":2}`), secretAfter.Data["secret_gmp-public_gcp-sa_key.json"])
	require.NotEqual(t, firstHash, deployAfter.Spec.Template.Annotations[RuleEvaluatorConfigHashAnnotation])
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

	nonUTC := time.FixedZone("UTC+2", 2*60*60)
	firedAt := time.Date(2026, 12, 16, 10, 0, 0, 0, nonUTC)
	expr := "avg(down{namespace=\"default\",re=~\"a&b+c%d\\\\e\"})\n> 1"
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
	wantPageState, err := json.Marshal(map[string]any{
		"xyChart": map[string]any{
			"dataSets": []map[string]string{{"prometheusQuery": expr}},
		},
	})
	require.NoError(t, err)
	require.JSONEq(t, string(wantPageState), parsed.Query().Get("pageState"))
}

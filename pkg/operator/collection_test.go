// Copyright 2022 Google LLC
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
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	monitoringv1 "github.com/GoogleCloudPlatform/prometheus-engine/pkg/operator/apis/monitoring/v1"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/testr"
	"github.com/google/go-cmp/cmp"
	"github.com/prometheus/common/model"
	"go.yaml.in/yaml/v4"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	testingclock "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var testScheme *runtime.Scheme

func TestMain(m *testing.M) {
	var err error
	testScheme, err = NewScheme()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Unable to get scheme: %s", err)
		os.Exit(1) //nolint:revive // Handle os.Exit before m.Run()
	}
	m.Run()
}

func newFakeClientBuilder() *fake.ClientBuilder {
	return fake.NewClientBuilder().
		WithScheme(testScheme).
		WithStatusSubresource(&monitoringv1.PodMonitoring{}).
		WithStatusSubresource(&monitoringv1.ClusterPodMonitoring{}).
		WithStatusSubresource(&monitoringv1.ClusterNodeMonitoring{}).
		WithStatusSubresource(&monitoringv1.Rules{}).
		WithStatusSubresource(&monitoringv1.ClusterRules{}).
		WithStatusSubresource(&monitoringv1.GlobalRules{})
}

func TestCollectionReconcile(t *testing.T) {
	exampleObjectMeta := metav1.ObjectMeta{
		Name:            "prom-example",
		Namespace:       "gmp-test",
		ResourceVersion: "1",
	}
	exampleClusterTargetLabels := monitoringv1.ClusterTargetLabels{
		Metadata: &[]string{"node"},
	}
	exampleTargetLabels := monitoringv1.TargetLabels{
		Metadata: &[]string{"node"},
	}
	exampleEndpointStatus := []monitoringv1.ScrapeEndpointStatus{
		{
			Name:             "PodMonitoring/gmp-test/prom-example-1/metrics",
			ActiveTargets:    1,
			UnhealthyTargets: 0,
			LastUpdateTime:   metav1.Date(2022, time.November, 1, 0, 0, 0, 0, time.UTC),
			SampleGroups: []monitoringv1.SampleGroup{
				{
					SampleTargets: []monitoringv1.SampleTarget{
						{
							Health: "up",
							Labels: map[model.LabelName]model.LabelValue{
								"instance": "a",
							},
							LastScrapeDurationSeconds: "1.2",
						},
					},
					Count: ptr.To(int32(1)),
				},
			},
			CollectorsFraction: "1",
		},
	}
	validScrapeEndpoints := []monitoringv1.ScrapeEndpoint{
		{
			Port:     intstr.FromString("metrics"),
			Interval: "10s",
		},
	}
	validScrapeNodeEndpoints := []monitoringv1.ScrapeNodeEndpoint{
		{
			Path:     "kubelet",
			Interval: "10s",
		},
	}
	// The external labels are defaulted in memory from the operator options.
	expectedCollectorConfigMapWithoutScrapeConfig := "global:\n    external_labels:\n        cluster: test-cluster\n        location: test-loc\n        project_id: test-proj\n    metric_name_validation_scheme: legacy\n    metric_name_escaping_scheme: underscores\n"
	testCases := []struct {
		desc                       string
		input                      monitoringv1.MonitoringCRD
		expected                   monitoringv1.MonitoringCRD
		expectedCollectorConfigMap *string
	}{
		{
			desc: "podmonitoring: no update",
			input: &monitoringv1.PodMonitoring{
				ObjectMeta: exampleObjectMeta,
				Spec: monitoringv1.PodMonitoringSpec{
					TargetLabels: exampleTargetLabels,
					Endpoints:    validScrapeEndpoints,
				},
				Status: monitoringv1.PodMonitoringStatus{
					EndpointStatuses: exampleEndpointStatus,
					MonitoringStatus: monitoringv1.MonitoringStatus{
						Conditions: []monitoringv1.MonitoringCondition{
							{
								Type:   "ConfigurationCreateSuccess",
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
			},
			expected: &monitoringv1.PodMonitoring{
				ObjectMeta: exampleObjectMeta,
				Spec: monitoringv1.PodMonitoringSpec{
					TargetLabels: exampleTargetLabels,
					Endpoints:    validScrapeEndpoints,
				},
				Status: monitoringv1.PodMonitoringStatus{
					EndpointStatuses: exampleEndpointStatus,
					MonitoringStatus: monitoringv1.MonitoringStatus{
						Conditions: []monitoringv1.MonitoringCondition{
							{
								Type:   "ConfigurationCreateSuccess",
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
			},
		},
		{
			desc: "podmonitoring: update status: missing monitoring status",
			input: &monitoringv1.PodMonitoring{
				ObjectMeta: exampleObjectMeta,
				Spec: monitoringv1.PodMonitoringSpec{
					TargetLabels: exampleTargetLabels,
					Endpoints:    validScrapeEndpoints,
				},
				Status: monitoringv1.PodMonitoringStatus{
					EndpointStatuses: exampleEndpointStatus,
				},
			},
			expected: &monitoringv1.PodMonitoring{
				Name:            "prom-example",
				Namespace:       "gmp-test",
				ResourceVersion: "2",
				Spec: monitoringv1.PodMonitoringSpec{
					TargetLabels: exampleTargetLabels,
					Endpoints:    validScrapeEndpoints,
				},
				Status: monitoringv1.PodMonitoringStatus{
					EndpointStatuses: exampleEndpointStatus,
					MonitoringStatus: monitoringv1.MonitoringStatus{
						Conditions: []monitoringv1.MonitoringCondition{
							{
								Type:   "ConfigurationCreateSuccess",
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
			},
		},
		{
			desc: "podmonitoring: update status: empty endpoint",
			input: &monitoringv1.PodMonitoring{
				ObjectMeta: exampleObjectMeta,
				Spec: monitoringv1.PodMonitoringSpec{
					TargetLabels: exampleTargetLabels,
					Endpoints:    []monitoringv1.ScrapeEndpoint{{}},
				},
			},
			expected: &monitoringv1.PodMonitoring{
				Name:            "prom-example",
				Namespace:       "gmp-test",
				ResourceVersion: "2", Spec: monitoringv1.PodMonitoringSpec{
					TargetLabels: exampleTargetLabels,
					Endpoints:    []monitoringv1.ScrapeEndpoint{{}},
				},
				Status: monitoringv1.PodMonitoringStatus{
					MonitoringStatus: monitoringv1.MonitoringStatus{
						Conditions: []monitoringv1.MonitoringCondition{
							{
								Type:    "ConfigurationCreateSuccess",
								Status:  corev1.ConditionFalse,
								Reason:  "ScrapeConfigError",
								Message: "generating scrape config failed for PodMonitoring endpoint",
							},
						},
					},
				},
			},
		},
		{
			desc: "clusterpodmonitoring: no update",
			input: &monitoringv1.ClusterPodMonitoring{
				ObjectMeta: exampleObjectMeta,
				Spec: monitoringv1.ClusterPodMonitoringSpec{
					TargetLabels: exampleClusterTargetLabels,
					Endpoints:    validScrapeEndpoints,
				},
				Status: monitoringv1.PodMonitoringStatus{
					EndpointStatuses: exampleEndpointStatus,
					MonitoringStatus: monitoringv1.MonitoringStatus{
						Conditions: []monitoringv1.MonitoringCondition{
							{
								Type:   "ConfigurationCreateSuccess",
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
			},
			expected: &monitoringv1.ClusterPodMonitoring{
				ObjectMeta: exampleObjectMeta,
				Spec: monitoringv1.ClusterPodMonitoringSpec{
					TargetLabels: exampleClusterTargetLabels,
					Endpoints:    validScrapeEndpoints,
				},
				Status: monitoringv1.PodMonitoringStatus{
					EndpointStatuses: exampleEndpointStatus,
					MonitoringStatus: monitoringv1.MonitoringStatus{
						Conditions: []monitoringv1.MonitoringCondition{
							{
								Type:   "ConfigurationCreateSuccess",
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
			},
		},
		{
			desc: "clusterpodmonitoring: update status: missing monitoring status",
			input: &monitoringv1.ClusterPodMonitoring{
				ObjectMeta: exampleObjectMeta,
				Spec: monitoringv1.ClusterPodMonitoringSpec{
					TargetLabels: exampleClusterTargetLabels,
					Endpoints:    validScrapeEndpoints,
				},
				Status: monitoringv1.PodMonitoringStatus{
					EndpointStatuses: exampleEndpointStatus,
				},
			},
			expected: &monitoringv1.ClusterPodMonitoring{
				Name:            "prom-example",
				Namespace:       "gmp-test",
				ResourceVersion: "2",
				Spec: monitoringv1.ClusterPodMonitoringSpec{
					TargetLabels: exampleClusterTargetLabels,
					Endpoints:    validScrapeEndpoints,
				},
				Status: monitoringv1.PodMonitoringStatus{
					EndpointStatuses: exampleEndpointStatus,
					MonitoringStatus: monitoringv1.MonitoringStatus{
						Conditions: []monitoringv1.MonitoringCondition{
							{
								Type:   "ConfigurationCreateSuccess",
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
			},
		},
		{
			desc: "clusterpodmonitoring: update status: empty endpoint",
			input: &monitoringv1.ClusterPodMonitoring{
				ObjectMeta: exampleObjectMeta,
				Spec: monitoringv1.ClusterPodMonitoringSpec{
					TargetLabels: exampleClusterTargetLabels,
					Endpoints:    []monitoringv1.ScrapeEndpoint{{}},
				},
			},
			expected: &monitoringv1.ClusterPodMonitoring{
				Name:            "prom-example",
				Namespace:       "gmp-test",
				ResourceVersion: "2", Spec: monitoringv1.ClusterPodMonitoringSpec{
					TargetLabels: exampleClusterTargetLabels,
					Endpoints:    []monitoringv1.ScrapeEndpoint{{}},
				},
				Status: monitoringv1.PodMonitoringStatus{
					MonitoringStatus: monitoringv1.MonitoringStatus{
						Conditions: []monitoringv1.MonitoringCondition{
							{
								Type:    "ConfigurationCreateSuccess",
								Status:  corev1.ConditionFalse,
								Reason:  "ScrapeConfigError",
								Message: "generating scrape config failed for ClusterPodMonitoring endpoint",
							},
						},
					},
				},
			},
		},
		{
			desc: "clusternodemonitoring: no update",
			input: &monitoringv1.ClusterNodeMonitoring{
				ObjectMeta: exampleObjectMeta,
				Spec: monitoringv1.ClusterNodeMonitoringSpec{
					Endpoints: validScrapeNodeEndpoints,
				},
				Status: monitoringv1.MonitoringStatus{
					Conditions: []monitoringv1.MonitoringCondition{
						{
							Type:   "ConfigurationCreateSuccess",
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			expected: &monitoringv1.ClusterNodeMonitoring{
				ObjectMeta: exampleObjectMeta,
				Spec: monitoringv1.ClusterNodeMonitoringSpec{
					Endpoints: validScrapeNodeEndpoints,
				},
				Status: monitoringv1.MonitoringStatus{
					Conditions: []monitoringv1.MonitoringCondition{
						{
							Type:   "ConfigurationCreateSuccess",
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
		},
		{
			desc: "clusternodemonitoring: update status: missing monitoring status",
			input: &monitoringv1.ClusterNodeMonitoring{
				ObjectMeta: exampleObjectMeta,
				Spec: monitoringv1.ClusterNodeMonitoringSpec{
					Endpoints: validScrapeNodeEndpoints,
				},
			},
			expected: &monitoringv1.ClusterNodeMonitoring{
				Name:            "prom-example",
				Namespace:       "gmp-test",
				ResourceVersion: "2",
				Spec: monitoringv1.ClusterNodeMonitoringSpec{
					Endpoints: validScrapeNodeEndpoints,
				},
				Status: monitoringv1.MonitoringStatus{
					Conditions: []monitoringv1.MonitoringCondition{
						{
							Type:   "ConfigurationCreateSuccess",
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
		},
		{
			desc: "clusternodemonitoring: update status: empty endpoint",
			input: &monitoringv1.ClusterNodeMonitoring{
				ObjectMeta: exampleObjectMeta,
				Spec: monitoringv1.ClusterNodeMonitoringSpec{
					Endpoints: []monitoringv1.ScrapeNodeEndpoint{{}},
				},
			},
			expected: &monitoringv1.ClusterNodeMonitoring{
				Name:            "prom-example",
				Namespace:       "gmp-test",
				ResourceVersion: "2", Spec: monitoringv1.ClusterNodeMonitoringSpec{
					Endpoints: []monitoringv1.ScrapeNodeEndpoint{{}},
				},
				Status: monitoringv1.MonitoringStatus{
					Conditions: []monitoringv1.MonitoringCondition{
						{
							Type:    "ConfigurationCreateSuccess",
							Status:  corev1.ConditionFalse,
							Reason:  "ScrapeConfigError",
							Message: "generating scrape config failed for ClusterNodeMonitoring endpoint",
						},
					},
				},
			},
			expectedCollectorConfigMap: &expectedCollectorConfigMapWithoutScrapeConfig,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			logger := testr.New(t)
			ctx := logr.NewContext(t.Context(), logger)
			opts := Options{
				ProjectID: "test-proj",
				Location:  "test-loc",
				Cluster:   "test-cluster",
			}
			if err := opts.defaultAndValidate(logger); err != nil {
				t.Fatal("Invalid options:", err)
			}

			kubeClient := newFakeClientBuilder().
				WithObjects(tc.input).
				WithObjects(&monitoringv1.OperatorConfig{
					Name:      NameOperatorConfig,
					Namespace: opts.PublicNamespace,
				}).
				WithObjects(&appsv1.DaemonSet{
					Name:      NameCollector,
					Namespace: opts.OperatorNamespace,
					Spec: appsv1.DaemonSetSpec{
						Selector: &metav1.LabelSelector{},
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{},
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{
									Name: "prometheus",
								}},
							},
						},
					},
				}).
				Build()

			collectionReconciler := newCollectionReconciler(kubeClient, opts)
			if _, err := collectionReconciler.Reconcile(ctx, reconcile.Request{
				Namespace: opts.PublicNamespace,
				Name:      NameOperatorConfig,
			}); err != nil {
				t.Fatal(err)
			}

			if tc.expectedCollectorConfigMap != nil {
				collectorConfigMap := &corev1.ConfigMap{
					Namespace: opts.OperatorNamespace,
					Name:      NameCollector,
				}
				if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(collectorConfigMap), collectorConfigMap); err != nil {
					t.Fatal(err)
				}
				if diff := cmp.Diff(*tc.expectedCollectorConfigMap, collectorConfigMap.Data["config.yaml"]); diff != "" {
					t.Fatalf("unexpected collector configmap (-want, +got): %s", diff)
				}
			}

			if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(tc.input), tc.input); err != nil {
				t.Fatal(err)
			}

			for i := range tc.input.GetMonitoringStatus().Conditions {
				// Normalize times because we cannot predict this.
				condition := &tc.input.GetMonitoringStatus().Conditions[i]
				condition.LastUpdateTime = metav1.Time{}
				condition.LastTransitionTime = metav1.Time{}
			}
			if diff := cmp.Diff(tc.expected, tc.input); diff != "" {
				t.Fatalf("unexpected update (-want, +got): %s", diff)
			}
		})
	}
}

func TestCollectionReconcileWithoutOperatorConfig(t *testing.T) {
	logger := testr.New(t)
	ctx := logr.NewContext(t.Context(), logger)
	opts := Options{
		ProjectID: "test-proj",
		Location:  "test-loc",
		Cluster:   "test-cluster",
	}
	if err := opts.defaultAndValidate(logger); err != nil {
		t.Fatal("Invalid options:", err)
	}

	kubeClient := newFakeClientBuilder().
		WithObjects(&appsv1.DaemonSet{
			Name:      NameCollector,
			Namespace: opts.OperatorNamespace,
			Spec: appsv1.DaemonSetSpec{
				Selector: &metav1.LabelSelector{},
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{
							Name: "prometheus",
						}},
					},
				},
			},
		}).
		Build()

	collectionReconciler := newCollectionReconciler(kubeClient, opts)
	if _, err := collectionReconciler.Reconcile(ctx, reconcile.Request{
		Namespace: opts.PublicNamespace,
		Name:      NameOperatorConfig,
	}); err != nil {
		t.Fatal(err)
	}

	collectorConfigMap := &corev1.ConfigMap{
		Namespace: opts.OperatorNamespace,
		Name:      NameCollector,
	}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(collectorConfigMap), collectorConfigMap); err != nil {
		t.Fatal(err)
	}
	want := "global:\n    external_labels:\n        cluster: test-cluster\n        location: test-loc\n        project_id: test-proj\n    metric_name_validation_scheme: legacy\n    metric_name_escaping_scheme: underscores\n"
	if diff := cmp.Diff(want, collectorConfigMap.Data["config.yaml"]); diff != "" {
		t.Fatalf("unexpected collector configmap (-want, +got): %s", diff)
	}
}

func TestSetConfigMapData(t *testing.T) {
	const data = "§psdmopnwepg30t-3ivp msdlc\n\r`1-k`23dvpdmfpdfgfn-p"

	c := &corev1.ConfigMap{}
	{
		// Set & check uncompressed.
		if err := setConfigMapData(c, monitoringv1.CompressionNone, "abc.yaml", data); err != nil {
			t.Fatal(err)
		}
		if len(c.Data) != 1 {
			t.Fatalf("expected one element in configMap Data, got: %s", c.Data)
		}
		if c.BinaryData != nil {
			t.Fatalf("expected nil configMap BinaryData, got: %s", c.BinaryData)
		}
		if diff := cmp.Diff(data, c.Data["abc.yaml"]); diff != "" {
			t.Fatalf("unexpected uncompressed data: %s", diff)
		}
	}
	{
		// Set & check compressed.
		if err := setConfigMapData(c, monitoringv1.CompressionGzip, "abc2.yaml", data); err != nil {
			t.Fatal(err)
		}
		if len(c.Data) != 1 {
			t.Fatalf("expected one element in configMap Data, got: %s", c.Data)
		}
		if len(c.BinaryData) != 1 {
			t.Fatalf("expected nil configMap BinaryData, got: %s", c.BinaryData)
		}
		// Make sure previous data still exists.
		if diff := cmp.Diff(data, c.Data["abc.yaml"]); diff != "" {
			t.Fatalf("unexpected uncompressed data: %s", diff)
		}

		r, err := gzip.NewReader(bytes.NewReader(c.BinaryData["abc2.yaml"]))
		if err != nil {
			t.Fatal(err)
		}
		uncompressed, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(data, string(uncompressed)); diff != "" {
			t.Fatalf("unexpected uncompressed data: %s", diff)
		}
	}
}

func TestMakeCollectorConfig_SecretConfigsDeterministicOrder(t *testing.T) {
	ctx := t.Context()
	pmon := &monitoringv1.PodMonitoring{
		Name:      "pmon-secrets",
		Namespace: "gmp-test",
		Spec: monitoringv1.PodMonitoringSpec{
			Endpoints: []monitoringv1.ScrapeEndpoint{
				{
					Port:     intstr.FromString("metrics"),
					Interval: "10s",
					Authorization: &monitoringv1.Auth{
						Credentials: &monitoringv1.SecretSelector{
							Secret: &monitoringv1.SecretKeySelector{
								Name: "secret-c",
								Key:  "token",
							},
						},
					},
				},
				{
					Port:     intstr.FromString("metrics"),
					Interval: "10s",
					Authorization: &monitoringv1.Auth{
						Credentials: &monitoringv1.SecretSelector{
							Secret: &monitoringv1.SecretKeySelector{
								Name: "secret-a",
								Key:  "token",
							},
						},
					},
				},
				{
					Port:     intstr.FromString("metrics"),
					Interval: "10s",
					Authorization: &monitoringv1.Auth{
						Credentials: &monitoringv1.SecretSelector{
							Secret: &monitoringv1.SecretKeySelector{
								Name: "secret-b",
								Key:  "token",
							},
						},
					},
				},
			},
		},
	}

	kubeClient := newFakeClientBuilder().WithObjects(pmon).Build()
	reconciler := newCollectionReconciler(kubeClient, Options{
		OperatorNamespace: "gmp-system",
		PublicNamespace:   "gmp-public",
	})

	cfg, _, err := reconciler.makeCollectorConfig(ctx, &monitoringv1.OperatorConfig{})
	if err != nil {
		t.Fatalf("unexpected error: %s", err)
	}

	b, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("yaml marshal error: %s", err)
	}
	// Note: scrape_configs are intentionally omitted due to colliding job names.
	// We're primarily ensuring the generated secrets references are ordered in
	// the final config.
	expected := `global:
    metric_name_validation_scheme: legacy
    metric_name_escaping_scheme: underscores
kubernetes_secrets:
    - name: gmp-test/secret-a/token
      config:
        namespace: gmp-test
        name: secret-a
        key: token
    - name: gmp-test/secret-b/token
      config:
        namespace: gmp-test
        name: secret-b
        key: token
    - name: gmp-test/secret-c/token
      config:
        namespace: gmp-test
        name: secret-c
        key: token
`
	if diff := cmp.Diff(expected, string(b)); diff != "" {
		t.Fatalf("unexpected collector config (-want +got):\n%s", diff)
	}
}

func TestMakeCollectorConfig_MigrationRiskDefaults(t *testing.T) {
	ctx := t.Context()
	pmon := &monitoringv1.PodMonitoring{
		Name:      "pmon-example",
		Namespace: "gmp-test",
		Spec: monitoringv1.PodMonitoringSpec{
			Endpoints: []monitoringv1.ScrapeEndpoint{
				{
					Port:     intstr.FromString("metrics"),
					Interval: "10s",
				},
			},
		},
	}
	cpmon := &monitoringv1.ClusterPodMonitoring{
		Name: "cpmon-example",
		Spec: monitoringv1.ClusterPodMonitoringSpec{
			Endpoints: []monitoringv1.ScrapeEndpoint{
				{
					Port:     intstr.FromString("metrics"),
					Interval: "10s",
				},
			},
		},
	}
	cnmon := &monitoringv1.ClusterNodeMonitoring{
		Name: "cnmon-example",
		Spec: monitoringv1.ClusterNodeMonitoringSpec{
			Endpoints: []monitoringv1.ScrapeNodeEndpoint{
				{
					Path:     "/metrics",
					Interval: "10s",
				},
			},
		},
	}

	kubeClient := newFakeClientBuilder().WithObjects(pmon, cpmon, cnmon).Build()
	reconciler := newCollectionReconciler(kubeClient, Options{
		ProjectID:         "test-proj",
		Location:          "test-loc",
		Cluster:           "test-cluster",
		OperatorNamespace: "gmp-system",
		PublicNamespace:   "gmp-public",
	})

	cfg, _, err := reconciler.makeCollectorConfig(ctx, &monitoringv1.OperatorConfig{
		Collection: monitoringv1.CollectionSpec{
			KubeletScraping: &monitoringv1.KubeletScraping{
				Interval: "10s",
			},
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %s", err)
	}

	if got, want := cfg.GlobalConfig.MetricNameValidationScheme, model.LegacyValidation; got != want {
		t.Errorf("unexpected MetricNameValidationScheme: got %q, want %q", got, want)
	}
	if got, want := cfg.GlobalConfig.MetricNameEscapingScheme, model.EscapeUnderscores; got != want {
		t.Errorf("unexpected MetricNameEscapingScheme: got %q, want %q", got, want)
	}

	if len(cfg.ScrapeConfigs) != 5 {
		t.Fatalf("expected 5 scrape configs (2 kubelet + 1 PodMonitoring + 1 ClusterPodMonitoring + 1 ClusterNodeMonitoring), got %d", len(cfg.ScrapeConfigs))
	}
	for _, sc := range cfg.ScrapeConfigs {
		if got, want := string(sc.ScrapeFallbackProtocol), "PrometheusText0.0.4"; got != want {
			t.Errorf("scrape config %q: unexpected ScrapeFallbackProtocol: got %q, want %q", sc.JobName, got, want)
		}
	}

	cfgYAML, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("unexpected marshal error: %s", err)
	}
	if strings.Contains(string(cfgYAML), "regex: null") {
		t.Errorf("marshaled collector config contains 'regex: null':\n%s", string(cfgYAML))
	}
}

func TestCollectionReconcileInvalidKubeletScraping(t *testing.T) {
	logger := testr.New(t)
	ctx := logr.NewContext(t.Context(), logger)
	opts := Options{
		ProjectID:         "test-proj",
		Location:          "test-loc",
		Cluster:           "test-cluster",
		OperatorNamespace: DefaultOperatorNamespace,
		PublicNamespace:   DefaultPublicNamespace,
	}

	oc := &monitoringv1.OperatorConfig{
		Name:       NameOperatorConfig,
		Namespace:  opts.PublicNamespace,
		UID:        types.UID("uid-1"),
		Generation: 1,
		Collection: monitoringv1.CollectionSpec{
			KubeletScraping: &monitoringv1.KubeletScraping{
				Interval: "1.5s",
			},
		},
	}
	pmon := &monitoringv1.PodMonitoring{
		Name:      "prom-example",
		Namespace: "gmp-test",
		Spec: monitoringv1.PodMonitoringSpec{
			Endpoints: []monitoringv1.ScrapeEndpoint{{
				Port:     intstr.FromString("metrics"),
				Interval: "10s",
			}},
		},
	}
	ds := &appsv1.DaemonSet{
		Name:      NameCollector,
		Namespace: opts.OperatorNamespace,
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{},
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "prometheus"}},
				},
			},
		},
	}

	kubeClient := newFakeClientBuilder().WithObjects(oc, pmon, ds).Build()
	fakeClock := testingclock.NewFakeClock(time.Unix(1700000000, 0))
	reconciler := newCollectionReconciler(kubeClient, opts)
	reconciler.clock = fakeClock
	req := reconcile.Request{
		Namespace: opts.PublicNamespace,
		Name:      NameOperatorConfig,
	}

	if _, err := reconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("expected invalid kubeletScraping to be handled gracefully, got error: %v", err)
	}

	// PodMonitoring scrape configs must still be written to the collector ConfigMap.
	collectorCM := &corev1.ConfigMap{
		Namespace: opts.OperatorNamespace,
		Name:      NameCollector,
	}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(collectorCM), collectorCM); err != nil {
		t.Fatalf("get collector configmap: %v", err)
	}
	if !strings.Contains(collectorCM.Data["config.yaml"], "PodMonitoring/gmp-test/prom-example") {
		t.Errorf("expected PodMonitoring job in collector configmap, got:\n%s", collectorCM.Data["config.yaml"])
	}
	if strings.Contains(collectorCM.Data["config.yaml"], "kubelet/metrics") {
		t.Errorf("did not expect kubelet scrape config when interval is invalid, got:\n%s", collectorCM.Data["config.yaml"])
	}

	// Warning Events must be emitted in both operator and public namespaces.
	var sysEvents, pubEvents eventsv1.EventList
	if err := kubeClient.List(ctx, &sysEvents, client.InNamespace(opts.OperatorNamespace)); err != nil {
		t.Fatalf("list system events: %v", err)
	}
	if err := kubeClient.List(ctx, &pubEvents, client.InNamespace(opts.PublicNamespace)); err != nil {
		t.Fatalf("list public events: %v", err)
	}
	if len(sysEvents.Items) != 1 {
		t.Fatalf("expected 1 system warning event, got %d", len(sysEvents.Items))
	}
	if len(pubEvents.Items) != 1 {
		t.Fatalf("expected 1 public warning event, got %d", len(pubEvents.Items))
	}
	if got := pubEvents.Items[0]; got.Reason != reasonScrapeConfigError || got.Type != corev1.EventTypeWarning || !strings.Contains(got.Note, "failed to create kubelet scrape config") {
		t.Errorf("unexpected public warning event: %+v", got)
	}

	// Re-reconciling the same generation must not emit duplicate events.
	fakeClock.Step(time.Second)
	if _, err := reconciler.Reconcile(ctx, req); err != nil {
		t.Fatalf("unexpected error on second reconcile: %v", err)
	}
	sysEvents = eventsv1.EventList{}
	if err := kubeClient.List(ctx, &sysEvents, client.InNamespace(opts.OperatorNamespace)); err != nil {
		t.Fatalf("list system events: %v", err)
	}
	if len(sysEvents.Items) != 1 {
		t.Errorf("expected 1 system warning event after duplicate reconcile, got %d", len(sysEvents.Items))
	}
}

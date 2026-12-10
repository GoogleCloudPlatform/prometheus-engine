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
	"context"
	"errors"
	"testing"
	"time"

	arv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ktesting "k8s.io/client-go/testing"

	"github.com/go-logr/logr/testr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestIsVPAAvailable(t *testing.T) {
	vpaCRDGroupResource := schema.GroupResource{
		Group:    "apiextensions.k8s.io",
		Resource: "customresourcedefinitions",
	}
	vpaCRDName := "verticalpodautoscalers.autoscaling.k8s.io"

	cases := []struct {
		desc             string
		clientset        func() *apiextensionsfake.Clientset
		wantVPAAvailable bool
		wantErr          bool
	}{
		{
			desc: "VPA CRD available",
			clientset: func() *apiextensionsfake.Clientset {
				return apiextensionsfake.NewClientset(&apiextensionsv1.CustomResourceDefinition{
					Name: vpaCRDName,
				})
			},
			wantVPAAvailable: true,
		},
		{
			desc: "VPA CRD not found",
			clientset: func() *apiextensionsfake.Clientset {
				return apiextensionsfake.NewClientset()
			},
			wantVPAAvailable: false,
		},
		{
			desc: "VPA CRD forbidden",
			clientset: func() *apiextensionsfake.Clientset {
				cs := apiextensionsfake.NewClientset()
				cs.PrependReactor("get", "customresourcedefinitions", func(_ ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(vpaCRDGroupResource, vpaCRDName, errors.New("forbidden"))
				})
				return cs
			},
			wantVPAAvailable: false,
		},
		{
			desc: "transient internal server error",
			clientset: func() *apiextensionsfake.Clientset {
				cs := apiextensionsfake.NewClientset()
				cs.PrependReactor("get", "customresourcedefinitions", func(_ ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewInternalError(errors.New("apiserver unavailable"))
				})
				return cs
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.desc, func(t *testing.T) {
			got, err := isVPAAvailable(t.Context(), testr.New(t), tc.clientset())
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.wantVPAAvailable {
				t.Errorf("isVPAAvailable() = %v, want %v", got, tc.wantVPAAvailable)
			}
		})
	}
}

func TestCleanupOldResources(t *testing.T) {
	var cases = []struct {
		desc             string
		cleanupAnnotKey  string
		collectorAnnots  map[string]string
		evaluatorAnnots  map[string]string
		collectorDeleted bool
		evaluatorDeleted bool
	}{
		{
			desc:            "keep both",
			cleanupAnnotKey: "dont-cleanme",
			collectorAnnots: map[string]string{
				"dont-cleanme": "true",
			},
			evaluatorAnnots: map[string]string{
				"dont-cleanme": "true",
			},
			collectorDeleted: false,
			evaluatorDeleted: false,
		},
		{
			desc:            "delete both",
			cleanupAnnotKey: "dont-cleanme",
			collectorAnnots: map[string]string{
				"cleanme": "true",
			},
			evaluatorAnnots: map[string]string{
				"cleanme": "true",
			},
			collectorDeleted: true,
			evaluatorDeleted: true,
		},
		{
			desc:            "delete collector",
			cleanupAnnotKey: "dont-cleanme",
			collectorAnnots: map[string]string{
				"cleanme": "true",
			},
			evaluatorAnnots: map[string]string{
				"dont-cleanme": "true",
			},
			collectorDeleted: true,
			evaluatorDeleted: false,
		},
		{
			desc:            "delete rule-evaluator",
			cleanupAnnotKey: "dont-cleanme",
			collectorAnnots: map[string]string{
				"dont-cleanme": "true",
			},
			evaluatorAnnots: map[string]string{
				"cleanme": "true",
			},
			collectorDeleted: false,
			evaluatorDeleted: true,
		},
		{
			desc:            "keep both",
			cleanupAnnotKey: "",
			collectorAnnots: map[string]string{
				"dont-cleanme": "true",
			},
			evaluatorAnnots: map[string]string{
				"cleanme": "true",
			},
			collectorDeleted: false,
			evaluatorDeleted: false,
		},
	}

	for _, c := range cases {
		t.Run(c.desc, func(t *testing.T) {
			ds := &appsv1.DaemonSet{
				Name:        NameCollector,
				Namespace:   "gmp-system",
				Annotations: c.collectorAnnots,
			}

			deploy := &appsv1.Deployment{
				Name:        NameRuleEvaluator,
				Namespace:   "gmp-system",
				Annotations: c.evaluatorAnnots,
			}
			opts := Options{
				ProjectID:         "test-proj",
				Location:          "test-loc",
				Cluster:           "test-cluster",
				OperatorNamespace: "gmp-system",
				CleanupAnnotKey:   c.cleanupAnnotKey,
			}
			cl := fake.NewClientBuilder().WithObjects(ds, deploy).Build()

			op := &Operator{
				logger: testr.New(t),
				opts:   opts,
				client: cl,
			}
			if _, err := op.cleanupOldResources(t.Context()); err != nil {
				t.Fatal(err)
			}

			// Check if collector DaemonSet was preserved.
			var gotDS appsv1.DaemonSet
			dsErr := cl.Get(t.Context(), client.ObjectKey{
				Name:      NameCollector,
				Namespace: "gmp-system",
			}, &gotDS)
			if c.collectorDeleted {
				if !apierrors.IsNotFound(dsErr) {
					t.Errorf("collector should be deleted but found: %+v", gotDS)
				}
			} else if gotDS.Name != ds.Name || gotDS.Namespace != ds.Namespace {
				t.Error("collector DaemonSet differs")
			}

			// Check if rule-evaluator Deployment was preserved.
			var gotDeploy appsv1.Deployment
			deployErr := cl.Get(t.Context(), client.ObjectKey{
				Name:      NameRuleEvaluator,
				Namespace: "gmp-system",
			}, &gotDeploy)
			if c.evaluatorDeleted {
				if !apierrors.IsNotFound(deployErr) {
					t.Errorf("rule-evaluator should be deleted but found: %+v", gotDeploy)
				}
			} else if gotDeploy.Name != deploy.Name || gotDeploy.Namespace != deploy.Namespace {
				t.Error("rule-evaluator Deployment differs")
			}
		})
	}
}

func TestCleanupOldResourcesWebhookConfigs(t *testing.T) {
	const webhookConfigName = "gmp-operator.gmp-system.monitoring.googleapis.com"
	opts := Options{
		ProjectID:         "test-proj",
		Location:          "test-loc",
		Cluster:           "test-cluster",
		OperatorNamespace: "gmp-system",
	}
	// unrelated must survive cleanup.
	unrelated := &arv1.ValidatingWebhookConfiguration{Name: "unrelated"}
	webhookConfigs := func() []client.Object {
		return []client.Object{
			&arv1.ValidatingWebhookConfiguration{Name: "gmp-operator"},
			&arv1.ValidatingWebhookConfiguration{Name: webhookConfigName},
			&arv1.MutatingWebhookConfiguration{Name: webhookConfigName},
		}
	}

	t.Run("deletes webhook configurations from previous versions", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithObjects(webhookConfigs()...).WithObjects(unrelated.DeepCopy()).Build()
		op := &Operator{logger: testr.New(t), opts: opts, client: cl}
		pending, err := op.cleanupOldResources(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) != 0 {
			t.Errorf("expected no pending webhook configs, got %d", len(pending))
		}
		for _, obj := range webhookConfigs() {
			if err := cl.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
				t.Errorf("%T %q should be deleted, got err: %v", obj, obj.GetName(), err)
			}
		}
		if err := cl.Get(t.Context(), client.ObjectKeyFromObject(unrelated), &arv1.ValidatingWebhookConfiguration{}); err != nil {
			t.Errorf("unrelated webhook configuration should be kept: %v", err)
		}
	})

	t.Run("custom operator namespace also deletes hardcoded gmp-system chart webhook configurations", func(t *testing.T) {
		const customWebhookConfigName = "gmp-operator.custom-ns.monitoring.googleapis.com"
		customOpts := opts
		customOpts.OperatorNamespace = "custom-ns"
		allLegacy := []client.Object{
			&arv1.ValidatingWebhookConfiguration{Name: "gmp-operator"},
			&arv1.ValidatingWebhookConfiguration{Name: customWebhookConfigName},
			&arv1.MutatingWebhookConfiguration{Name: customWebhookConfigName},
			&arv1.ValidatingWebhookConfiguration{Name: webhookConfigName},
			&arv1.MutatingWebhookConfiguration{Name: webhookConfigName},
		}
		cl := fake.NewClientBuilder().WithObjects(allLegacy...).WithObjects(unrelated.DeepCopy()).Build()
		op := &Operator{logger: testr.New(t), opts: customOpts, client: cl}
		pending, err := op.cleanupOldResources(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) != 0 {
			t.Errorf("expected no pending webhook configs, got %d", len(pending))
		}
		for _, obj := range allLegacy {
			got := obj.DeepCopyObject().(client.Object)
			if err := cl.Get(t.Context(), client.ObjectKeyFromObject(obj), got); !apierrors.IsNotFound(err) {
				t.Errorf("%T %q should be deleted, got err: %v", obj, obj.GetName(), err)
			}
		}
		if err := cl.Get(t.Context(), client.ObjectKeyFromObject(unrelated), &arv1.ValidatingWebhookConfiguration{}); err != nil {
			t.Errorf("unrelated webhook configuration should be kept: %v", err)
		}
	})

	t.Run("succeeds when no webhook configurations exist", func(t *testing.T) {
		op := &Operator{logger: testr.New(t), opts: opts, client: fake.NewClientBuilder().Build()}
		pending, err := op.cleanupOldResources(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) != 0 {
			t.Errorf("expected no pending webhook configs, got %d", len(pending))
		}
	})

	t.Run("tolerates forbidden deletes and queues them for background retry", func(t *testing.T) {
		attempts := 0
		cl := fake.NewClientBuilder().WithObjects(webhookConfigs()...).WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
				attempts++
				return apierrors.NewForbidden(schema.GroupResource{Group: arv1.GroupName, Resource: "webhookconfigurations"}, obj.GetName(), errors.New("forbidden"))
			},
		}).Build()
		op := &Operator{logger: testr.New(t), opts: opts, client: cl}
		pending, err := op.cleanupOldResources(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		// Every configuration is attempted even though earlier ones were forbidden.
		if attempts != 3 {
			t.Errorf("expected 3 delete attempts, got %d", attempts)
		}
		if len(pending) != 3 {
			t.Errorf("expected 3 pending webhook configs, got %d", len(pending))
		}
	})

	t.Run("retries forbidden webhook deletes in background until deleted", func(t *testing.T) {
		// Simulate an upgrade where gmp-operator already has delete RBAC (NotFound/deleted),
		// while gmp-operator.gmp-system.monitoring.googleapis.com initially returns Forbidden
		// and a transient error before RBAC catches up.
		callsPerKey := map[string]int{}
		cl := fake.NewClientBuilder().WithObjects(webhookConfigs()...).WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if obj.GetName() == webhookConfigName {
					var key string
					switch obj.(type) {
					case *arv1.ValidatingWebhookConfiguration:
						key = "validating:" + obj.GetName()
					case *arv1.MutatingWebhookConfiguration:
						key = "mutating:" + obj.GetName()
					}
					callsPerKey[key]++
					switch callsPerKey[key] {
					case 1, 2:
						return apierrors.NewForbidden(schema.GroupResource{Group: arv1.GroupName, Resource: "webhookconfigurations"}, obj.GetName(), errors.New("forbidden"))
					case 3:
						return errors.New("transient apiserver error")
					}
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
		op := &Operator{logger: testr.New(t), opts: opts, client: cl}

		pending, err := op.cleanupOldResources(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) != 2 {
			t.Fatalf("expected 2 pending webhook configs after startup, got %d", len(pending))
		}

		op.retryLegacyWebhookCleanup(t.Context(), pending, time.Millisecond, 2*time.Millisecond)

		for _, obj := range webhookConfigs() {
			if err := cl.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
				t.Errorf("%T %q should be deleted after retry, got err: %v", obj, obj.GetName(), err)
			}
		}
	})

	t.Run("background retry stops when context is canceled", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithObjects(webhookConfigs()...).WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
				return apierrors.NewForbidden(schema.GroupResource{Group: arv1.GroupName, Resource: "webhookconfigurations"}, obj.GetName(), errors.New("forbidden"))
			},
		}).Build()
		op := &Operator{logger: testr.New(t), opts: opts, client: cl}

		pending, err := op.cleanupOldResources(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
		defer cancel()
		op.retryLegacyWebhookCleanup(ctx, pending, time.Millisecond, 2*time.Millisecond)
	})

	t.Run("fails on other delete errors", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
				return errors.New("boom")
			},
		}).Build()
		op := &Operator{logger: testr.New(t), opts: opts, client: cl}
		if _, err := op.cleanupOldResources(t.Context()); err == nil {
			t.Fatal("expected error")
		}
	})
}

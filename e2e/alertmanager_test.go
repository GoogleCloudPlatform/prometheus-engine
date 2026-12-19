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
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/GoogleCloudPlatform/prometheus-engine/pkg/operator"
	monitoringv1 "github.com/GoogleCloudPlatform/prometheus-engine/pkg/operator/apis/monitoring/v1"
	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestAlertmanager(t *testing.T) {
	ctx := contextWithDeadline(t)
	kubeClient, restConfig, err := setupCluster(ctx, t)
	if err != nil {
		t.Fatalf("error instantiating clients. err: %s", err)
	}

	t.Run("rules-create", testCreateRules(ctx, restConfig, kubeClient, operator.DefaultOperatorNamespace, metav1.NamespaceDefault, monitoringv1.OperatorFeatures{}))

	t.Run("alertmanager-deployed", testAlertmanagerDeployed(ctx, kubeClient))
	t.Run("alertmanager-operatorconfig", testAlertmanagerOperatorConfig(ctx, kubeClient))
	t.Run("alertmanager-storage", testAlertmanagerStorage(ctx, kubeClient))
}

// testAlertmanagerStorage exercises managedAlertmanager.storage against a real
// cluster. The unit tests run on a fake client, which bypasses RBAC and the
// cache's namespace scoping, so only this covers the operator actually being
// allowed to create the claim and patch the StatefulSet.
func testAlertmanagerStorage(ctx context.Context, kubeClient client.Client) func(*testing.T) {
	return func(t *testing.T) {
		t.Log("checking alertmanager persistent storage")

		config := monitoringv1.OperatorConfig{
			Name:      operator.NameOperatorConfig,
			Namespace: operator.DefaultPublicNamespace,
		}
		if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(&config), &config); err != nil {
			t.Fatalf("get operatorconfig: %s", err)
		}
		if config.ManagedAlertmanager == nil {
			config.ManagedAlertmanager = &monitoringv1.ManagedAlertmanagerSpec{}
		}
		config.ManagedAlertmanager.Storage = &monitoringv1.AlertmanagerStorageSpec{
			VolumeClaim: monitoringv1.EmbeddedPersistentVolumeClaim{
				EmbeddedObjectMetadata: monitoringv1.EmbeddedObjectMetadata{
					Labels: map[string]string{"e2e": "alertmanager-storage"},
				},
				Spec: corev1.PersistentVolumeClaimSpec{
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceStorage: resource.MustParse("1Gi"),
						},
					},
				},
			},
		}
		if err := kubeClient.Update(ctx, &config); err != nil {
			t.Fatalf("update operatorconfig: %s", err)
		}

		err := wait.PollUntilContextCancel(ctx, pollDuration, false, func(ctx context.Context) (bool, error) {
			pvc := corev1.PersistentVolumeClaim{
				Name:      operator.AlertmanagerDataVolumeName,
				Namespace: operator.DefaultOperatorNamespace,
			}
			if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(&pvc), &pvc); err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				return false, fmt.Errorf("getting alertmanager PVC failed: %w", err)
			}
			if got := pvc.Labels["e2e"]; got != "alertmanager-storage" {
				return false, fmt.Errorf("unexpected PVC labels: %v", pvc.Labels)
			}

			ss := appsv1.StatefulSet{
				Name:      operator.NameAlertmanager,
				Namespace: operator.DefaultOperatorNamespace,
			}
			if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(&ss), &ss); err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				return false, fmt.Errorf("getting alertmanager StatefulSet failed: %w", err)
			}

			// The config volume must still be there: a non-strategic patch
			// would have replaced the whole list.
			var sawConfig, sawClaim bool
			for _, v := range ss.Spec.Template.Spec.Volumes {
				switch {
				case v.Name == operator.AlertmanagerDataVolumeName:
					if v.PersistentVolumeClaim == nil ||
						v.PersistentVolumeClaim.ClaimName != operator.AlertmanagerDataVolumeName {
						return false, nil
					}
					sawClaim = true
				case v.Secret != nil:
					sawConfig = true
				}
			}
			if !sawConfig {
				return false, errors.New("sibling config volume was dropped from the pod template")
			}
			return sawClaim, nil
		})
		if err != nil {
			t.Fatalf("waiting for alertmanager persistent storage failed: %s", err)
		}
	}
}

func testAlertmanagerDeployed(ctx context.Context, kubeClient client.Client) func(*testing.T) {
	return func(t *testing.T) {
		t.Log("checking alertmanager is running")

		err := wait.PollUntilContextCancel(ctx, pollDuration, false, func(ctx context.Context) (bool, error) {
			ss := appsv1.StatefulSet{
				Name:      operator.NameAlertmanager,
				Namespace: operator.DefaultOperatorNamespace,
			}
			if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(&ss), &ss); err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				return false, fmt.Errorf("get alertmanager: %w", err)
			}

			// Ensure alertmanager pod is ready.
			if ss.Status.ReadyReplicas != 1 {
				return false, nil
			}

			// Assert we have the expected annotations.
			wantedAnnotations := map[string]string{
				"components.gke.io/component-name":               "managed_prometheus",
				"cluster-autoscaler.kubernetes.io/safe-to-evict": "true",
			}
			if diff := cmp.Diff(wantedAnnotations, ss.Spec.Template.Annotations); diff != "" {
				return false, fmt.Errorf("unexpected annotations (-want, +got): %s", diff)
			}

			// Ensure default no-op alertmanager secret has been created by operator.
			secret := corev1.Secret{
				Name:      operator.AlertmanagerSecretName,
				Namespace: operator.DefaultOperatorNamespace,
			}
			if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(&secret), &secret); err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				return false, fmt.Errorf("getting alertmanager StatefulSet failed: %w", err)
			}

			bytes, ok := secret.Data[operator.AlertmanagerConfigKey]
			if !ok {
				return false, errors.New("getting alertmanager secret data failed")
			}

			if diff := cmp.Diff([]byte(operator.AlertmanagerNoOpConfig), bytes); diff != "" {
				return false, fmt.Errorf("unexpected secret payload (-want, +got): %s", diff)
			}

			return true, nil
		})
		if err != nil {
			t.Fatalf("waiting for alertmanager Statefulset failed: %s", err)
		}
	}
}

func testAlertmanagerOperatorConfig(ctx context.Context, kubeClient client.Client) func(*testing.T) {
	return func(t *testing.T) {
		t.Log("checking alertmanager is configured")

		// Provision custom Alertmanager secret.
		alertmanagerConfig := `
receivers:
  - name: "foobar"
route:
  receiver: "foobar"
google_cloud:
  external_url: "https://alertmanager.mycompany.com/"
`
		secret := corev1.Secret{
			Name:      "my-secret-name",
			Namespace: operator.DefaultPublicNamespace,
			Data: map[string][]byte{
				"my-secret-key": []byte(alertmanagerConfig),
			},
		}

		if err := kubeClient.Create(ctx, &secret); err != nil {
			t.Fatalf("create alertmanager custom secret: %s", err)
		}

		if err := updateOperatorConfig(ctx, kubeClient, func(config *monitoringv1.OperatorConfig) {
			// Update OperatorConfig alertmanager spec with secret info.
			config.ManagedAlertmanager = &monitoringv1.ManagedAlertmanagerSpec{
				ConfigSecret: &corev1.SecretKeySelector{
					Name: "my-secret-name",
					Key:  "my-secret-key",
				},
				ExternalURL: "https://alertmanager.mycompany.com/",
			}
		}); err != nil {
			t.Fatalf("update operatorconfig: %s", err)
		}

		err := wait.PollUntilContextCancel(ctx, pollDuration, false, func(ctx context.Context) (bool, error) {
			secret := corev1.Secret{
				Name:      operator.AlertmanagerSecretName,
				Namespace: operator.DefaultOperatorNamespace,
			}
			if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(&secret), &secret); err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				return false, fmt.Errorf("getting alertmanager secret failed: %w", err)
			}
			bytes, ok := secret.Data[operator.AlertmanagerConfigKey]
			if !ok {
				return false, errors.New("getting alertmanager secret data failed")
			}

			// Grab data from public secret and compare.
			if diff := cmp.Diff([]byte(alertmanagerConfig), bytes); diff != "" {
				return false, fmt.Errorf("unexpected configuration (-want, +got): %s", diff)
			}

			ss := appsv1.StatefulSet{
				Name:      operator.NameAlertmanager,
				Namespace: operator.DefaultOperatorNamespace,
			}
			if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(&ss), &ss); err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				return false, fmt.Errorf("getting alertmanager StatefulSet failed: %w", err)
			}

			// Ensure alertmanager container has expected args.
			for _, c := range ss.Spec.Template.Spec.Containers {
				if c.Name != operator.AlertmanagerContainerName {
					continue
				}
				return true, nil
			}

			return false, errors.New("no alertmanager container found")
		})
		if err != nil {
			t.Fatalf("waiting for alertmanager Statefulset failed: %s", err)
		}
	}
}

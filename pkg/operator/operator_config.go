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
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path"
	"slices"
	"strings"

	monitoringv1 "github.com/GoogleCloudPlatform/prometheus-engine/pkg/operator/apis/monitoring/v1"
	"github.com/go-logr/logr"
	alertmanagerconfig "github.com/prometheus/alertmanager/config"
	prommodel "github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/google/export"
	"go.yaml.in/yaml/v4"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// Base resource names which may be used for multiple different resource kinds
// related to the given component.
const (
	NameOperatorConfig = "config"
	NameRuleEvaluator  = "rule-evaluator"
	NameCollector      = "collector"
	NameAlertmanager   = "alertmanager"
)

// Secret paths.
const (
	RulesSecretName              = "rules"
	CollectionSecretName         = "collection"
	AlertmanagerSecretName       = "alertmanager"
	AlertmanagerPublicSecretName = "alertmanager"
	AlertmanagerPublicSecretKey  = "alertmanager.yaml"
	rulesDir                     = "/etc/rules"
	secretsDir                   = "/etc/secrets"
	AlertmanagerConfigKey        = "config.yaml"
)

// Collector Kubernetes Deployment extraction/detection.
const (
	CollectorPrometheusContainerName         = "prometheus"
	CollectorPrometheusContainerPortName     = "prom-metrics"
	CollectorConfigReloaderContainerPortName = "cfg-rel-metrics"
	RuleEvaluatorContainerName               = "evaluator"
	AlertmanagerContainerName                = "alertmanager"
)

var AlertmanagerNoOpConfig = `
receivers:
  - name: "noop"
route:
  receiver: "noop"
`

func rulesLabels() map[string]string {
	return map[string]string{
		LabelAppName:      NameRuleEvaluator,
		KubernetesAppName: RuleEvaluatorAppName,
	}
}

func alertmanagerLabels() map[string]string {
	return map[string]string{
		LabelAppName:      NameAlertmanager,
		KubernetesAppName: AlertmanagerAppName,
	}
}

func componentAnnotations() map[string]string {
	return map[string]string{
		AnnotationMetricName: componentName,
		// Allow cluster autoscaler to evict evaluator Pods even though the Pods
		// have an emptyDir volume mounted. This is okay since the node where the
		// Pod runs will be scaled down.
		ClusterAutoscalerSafeEvictionLabel: "true",
	}
}

// setupOperatorConfigControllers ensures a rule-evaluator
// deployment as part of managed collection.
func setupOperatorConfigControllers(op *Operator) error {
	// The singleton OperatorConfig is the request object we reconcile against.
	objRequest := reconcile.Request{
		Namespace: op.opts.PublicNamespace,
		Name:      NameOperatorConfig,
	}
	// Default OperatorConfig filter.
	objFilterOperatorConfig := namespacedNamePredicate{
		namespace: op.opts.PublicNamespace,
		name:      NameOperatorConfig,
	}
	// Rule-evaluator deployment filter.
	objFilterRuleEvaluator := namespacedNamePredicate{
		namespace: op.opts.OperatorNamespace,
		name:      NameRuleEvaluator,
	}
	// Rule-evaluator secret filter.
	objFilterRuleEvaluatorSecret := namespacedNamePredicate{
		namespace: op.opts.OperatorNamespace,
		name:      RulesSecretName,
	}
	// Rule-evaluator secret filter.
	objFilterAlertManagerSecret := namespacedNamePredicate{
		namespace: op.opts.OperatorNamespace,
		name:      AlertmanagerSecretName,
	}
	// Managed Alertmanager service filter.
	objFilterAlertManagerService := namespacedNamePredicate{
		namespace: op.opts.OperatorNamespace,
		name:      NameAlertmanager,
	}

	// Reconcile operator-managed resources.
	err := ctrl.NewControllerManagedBy(op.manager).
		Named("operator-config").
		// Filter events without changes for all watches.
		WithEventFilter(predicate.ResourceVersionChangedPredicate{}).
		For(
			&monitoringv1.OperatorConfig{},
			builder.WithPredicates(objFilterOperatorConfig),
		).
		Watches(
			&appsv1.Deployment{},
			enqueueConst(objRequest),
			builder.WithPredicates(
				objFilterRuleEvaluator,
				predicate.GenerationChangedPredicate{},
			)).
		// Detect and undo changes to the rule-evaluator configmap.
		Watches(
			&corev1.ConfigMap{},
			enqueueConst(objRequest),
			builder.WithPredicates(objFilterRuleEvaluator),
		).
		Watches(
			&corev1.Service{},
			enqueueConst(objRequest),
			builder.WithPredicates(objFilterAlertManagerService),
		).
		Watches(
			&corev1.Secret{},
			enqueueConst(objRequest),
			builder.WithPredicates(predicate.NewPredicateFuncs(secretFilter(op.opts.PublicNamespace))),
		).
		// Detect and undo changes to the secret.
		Watches(
			&corev1.Secret{},
			enqueueConst(objRequest),
			builder.WithPredicates(objFilterRuleEvaluatorSecret)).
		Watches(
			&corev1.Secret{},
			enqueueConst(objRequest),
			builder.WithPredicates(objFilterAlertManagerSecret)).
		Complete(newOperatorConfigReconciler(op.manager.GetClient(), op.opts, op.vpaAvailable))
	if err != nil {
		return fmt.Errorf("operator-config controller: %w", err)
	}
	return nil
}

// secretFilter filters by non-default Secrets in specified namespace.
func secretFilter(ns string) func(object client.Object) bool {
	return func(object client.Object) bool {
		if object.GetNamespace() == ns {
			return !strings.HasPrefix(object.GetName(), "default-token")
		}
		return false
	}
}

const reasonVPANotAvailable = "VPANotAvailable"

// operatorConfigReconciler reconciles the OperatorConfig CRD.
type operatorConfigReconciler struct {
	client       client.Client
	opts         Options
	vpaAvailable bool
	clock        clock.Clock

	// vpaWarnedUID and vpaWarnedGen identify the OperatorConfig generation for which
	// the VPANotAvailable warning was last emitted, so it is emitted once per change.
	vpaWarnedUID types.UID
	vpaWarnedGen int64
}

// newOperatorConfigReconciler creates a new operatorConfigReconciler.
func newOperatorConfigReconciler(c client.Client, opts Options, vpaAvailable bool) *operatorConfigReconciler {
	return &operatorConfigReconciler{
		client:       c,
		opts:         opts,
		vpaAvailable: vpaAvailable,
		clock:        clock.RealClock{},
	}
}

// Reconcile ensures the OperatorConfig resource is reconciled.
func (r *operatorConfigReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	logger, _ := logr.FromContext(ctx)
	logger.WithValues("operatorconfig", req.NamespacedName).Info("reconciling operatorconfig")

	config, err := r.ensureOperatorConfig(ctx, logger, req)
	if err != nil {
		return reconcile.Result{}, err
	}

	r.warnVPAUnavailable(ctx, config)

	// Build the rule-evaluator config and collect any referenced secrets first.
	ruleEvalCM, secretData, err := r.makeRuleEvaluatorConfig(ctx, &config.Rules)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("make rule-evaluator configmap: %w", err)
	}

	// Mirror the fetched secret data before updating ConfigMap/rule-evaluator so
	// generated configs never reference missing files under /etc/secrets.
	secretRV, err := r.ensureRuleEvaluatorSecrets(ctx, secretData)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("ensure rule-evaluator secrets: %w", err)
	}

	if err := r.ensureRuleEvaluatorConfig(ctx, ruleEvalCM); err != nil {
		return reconcile.Result{}, fmt.Errorf("ensure rule-evaluator config: %w", err)
	}

	// Ensure the rule-evaluator deployment flags and rollout hash.
	if err := r.ensureRuleEvaluatorDeployment(ctx, &config.Rules, ruleEvalCM.Data, secretRV); err != nil {
		return reconcile.Result{}, fmt.Errorf("ensure rule-evaluator deploy: %w", err)
	}

	// Ensure the alertmanager configuration is pulled from the spec.
	if err := r.ensureAlertmanagerConfigSecret(ctx, config.ManagedAlertmanager); err != nil {
		return reconcile.Result{}, fmt.Errorf("ensure alertmanager config secret: %w", err)
	}

	if err := r.ensureAlertmanagerStatefulSet(ctx, config.ManagedAlertmanager); err != nil {
		return reconcile.Result{}, fmt.Errorf("ensure alertmanager statefulset: %w", err)
	}

	return reconcile.Result{}, nil
}

// warnVPAUnavailable logs an error and emits Warning Events once per OperatorConfig
// generation when scaling.vpa.enabled is set but vertical pod autoscaling is unavailable.
// The remaining OperatorConfig fields are reconciled regardless.
func (r *operatorConfigReconciler) warnVPAUnavailable(ctx context.Context, config *monitoringv1.OperatorConfig) {
	if !config.Scaling.VPA.Enabled || r.vpaAvailable {
		return
	}
	if r.vpaWarnedUID == config.UID && r.vpaWarnedGen == config.Generation {
		return
	}
	r.vpaWarnedUID = config.UID
	r.vpaWarnedGen = config.Generation

	vpaErr := errors.New("vertical pod autoscaling is not available - install vpa support and restart the operator")
	logger, _ := logr.FromContext(ctx)
	logger.Error(vpaErr, "cannot configure vertical pod autoscaling")
	recordWarningEvents(ctx, r.client, r.opts.OperatorNamespace, config, "OperatorConfig", reasonVPANotAvailable, metav1.NewTime(r.clock.Now()), vpaErr)
}

// ensureOperatorConfig returns either the defaulted user-defined OperatorConfig, or if it
// does not exist in the cluster, a default OperatorConfig. If the user-defined
// OperatorConfig is missing default values, it is updated in the cluster.
func (r *operatorConfigReconciler) ensureOperatorConfig(ctx context.Context, logger logr.Logger, req reconcile.Request) (*monitoringv1.OperatorConfig, error) {
	exists := true
	config := &monitoringv1.OperatorConfig{
		Namespace: req.Namespace,
		Name:      req.Name,
	}
	if err := r.client.Get(ctx, req.NamespacedName, config); apierrors.IsNotFound(err) {
		logger.Info("no operatorconfig created yet")
		exists = false
	} else if err != nil {
		return nil, fmt.Errorf("get operatorconfig for incoming: %q: %w", req.String(), err)
	}
	if defaultOperatorConfig(r.opts, config) && exists {
		if err := r.client.Update(ctx, config); err != nil {
			return nil, fmt.Errorf("default operatorconfig: %w", err)
		}
	}
	return config, nil
}

// ensureRuleEvaluatorConfig reconciles the Thanos Ruler ConfigMap for rule-evaluator,
// skipping no-op updates so watching ConfigMap/rule-evaluator does not trigger reconcile loops.
func (r *operatorConfigReconciler) ensureRuleEvaluatorConfig(ctx context.Context, cfg *corev1.ConfigMap) error {
	var existing corev1.ConfigMap
	err := r.client.Get(ctx, client.ObjectKeyFromObject(cfg), &existing)
	if apierrors.IsNotFound(err) {
		if err := r.client.Create(ctx, cfg); err != nil {
			return fmt.Errorf("create rule-evaluator config: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("get rule-evaluator config: %w", err)
	}
	if maps.Equal(existing.Data, cfg.Data) && len(existing.BinaryData) == 0 {
		return nil
	}
	existing.Data = cfg.Data
	existing.BinaryData = nil
	if err := r.client.Update(ctx, &existing); err != nil {
		return fmt.Errorf("update rule-evaluator config: %w", err)
	}
	return nil
}

// makeRuleEvaluatorConfig creates the Thanos Ruler ConfigMap (query.yaml, remote-write.yaml,
// and alertmanagers.yaml) and collects any referenced Secret data to mirror into gmp-system.
func (r *operatorConfigReconciler) makeRuleEvaluatorConfig(ctx context.Context, spec *monitoringv1.RuleEvaluatorSpec) (*corev1.ConfigMap, map[string][]byte, error) {
	amConfigs, secretData, err := r.makeAlertmanagerConfigs(ctx, &spec.Alerting)
	if err != nil {
		return nil, nil, fmt.Errorf("make alertmanager config: %w", err)
	}

	var credentialsFile string
	if spec.Credentials != nil {
		p := pathForSelector(r.opts.PublicNamespace, &monitoringv1.SecretOrConfigMap{Secret: spec.Credentials})
		b, err := getSecretKeyBytes(ctx, r.client, r.opts.PublicNamespace, spec.Credentials)
		if err != nil {
			return nil, nil, fmt.Errorf("get service account credentials: %w", err)
		}
		secretData[p] = b
		credentialsFile = path.Join(secretsDir, p)
	}

	exportProjectID, _, _ := resolveLabels(r.opts.ProjectID, r.opts.Location, r.opts.Cluster, spec.ExternalLabels)
	queryProjectID := exportProjectID
	if spec.QueryProjectID != "" {
		queryProjectID = spec.QueryProjectID
	}

	var googleIAM *thanosGoogleIAMCfg
	if !r.opts.DisableRuleEvaluatorGCMAuth {
		googleIAM = &thanosGoogleIAMCfg{CredentialsFile: credentialsFile}
	}

	queryCfg := []thanosQueryConfig{
		{
			Scheme:          "https",
			PathPrefix:      fmt.Sprintf("/v1/projects/%s/location/global/prometheus", url.PathEscape(queryProjectID)),
			StaticAddresses: []string{gcmHost},
		},
	}
	if googleIAM != nil {
		queryCfg[0].HTTPConfig = &thanosHTTPClientCfg{GoogleIAM: googleIAM}
	}
	queryEncoded, err := yaml.Marshal(queryCfg)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal Thanos Ruler query config: %w", err)
	}

	rwEntry := thanosRemoteWriteConfig{
		Name:                 "google_cloud",
		URL:                  gcmRemoteWriteV2URL,
		ProtobufMessage:      gcmRW2ProtobufMessage,
		Mode:                 gcmRW2ModeStatelessST,
		SendNativeHistograms: true,
		QueueConfig: &thanosRemoteWriteQueueCfg{
			MaxSamplesPerSend: gcmRW2MaxSamplesPerSend,
			RetryOnHTTP429:    true,
		},
		GoogleIAM: googleIAM,
	}
	if exportProjectID != "" {
		rwEntry.Headers = map[string]string{"X-Goog-User-Project": exportProjectID}
	}
	rwEncoded, err := yaml.Marshal(thanosRemoteWriteFile{
		RemoteWrite: []thanosRemoteWriteConfig{rwEntry},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("marshal Thanos Ruler remote_write config: %w", err)
	}

	amEncoded, err := yaml.Marshal(thanosAlertingConfig{
		Alertmanagers: amConfigs,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("marshal Thanos Ruler alertmanagers config: %w", err)
	}

	cm := &corev1.ConfigMap{
		Name:      NameRuleEvaluator,
		Namespace: r.opts.OperatorNamespace,
		Data: map[string]string{
			RuleEvaluatorQueryConfigFilename:         string(queryEncoded),
			RuleEvaluatorRemoteWriteConfigFilename:   string(rwEncoded),
			RuleEvaluatorAlertmanagersConfigFilename: string(amEncoded),
		},
	}
	return cm, secretData, nil
}

// ensureRuleEvaluatorSecrets reconciles the Secrets for rule-evaluator and returns the
// mirrored Secret's ResourceVersion, skipping no-op updates so the ResourceVersion only
// advances when secret data or metadata actually changes.
func (r *operatorConfigReconciler) ensureRuleEvaluatorSecrets(ctx context.Context, data map[string][]byte) (string, error) {
	desiredData := make(map[string][]byte, len(data))
	maps.Copy(desiredData, data)
	desiredAnnotations := componentAnnotations()
	desiredLabels := rulesLabels()

	var existing corev1.Secret
	err := r.client.Get(ctx, client.ObjectKey{Namespace: r.opts.OperatorNamespace, Name: RulesSecretName}, &existing)
	if apierrors.IsNotFound(err) {
		secret := &corev1.Secret{
			Name:        RulesSecretName,
			Namespace:   r.opts.OperatorNamespace,
			Annotations: desiredAnnotations,
			Labels:      desiredLabels,
			Data:        desiredData,
		}
		if err := r.client.Create(ctx, secret); err != nil {
			return "", fmt.Errorf("create rule-evaluator secrets: %w", err)
		}
		return secret.ResourceVersion, nil
	}
	if err != nil {
		return "", fmt.Errorf("get rule-evaluator secrets: %w", err)
	}
	if maps.EqualFunc(existing.Data, desiredData, bytes.Equal) &&
		maps.Equal(existing.Annotations, desiredAnnotations) &&
		maps.Equal(existing.Labels, desiredLabels) {
		return existing.ResourceVersion, nil
	}
	existing.Annotations = desiredAnnotations
	existing.Labels = desiredLabels
	existing.Data = desiredData
	if err := r.client.Update(ctx, &existing); err != nil {
		return "", fmt.Errorf("update rule-evaluator secrets: %w", err)
	}
	return existing.ResourceVersion, nil
}

// ensureAlertmanagerConfigSecret copies the managed Alertmanager config secret from gmp-public.
func (r *operatorConfigReconciler) ensureAlertmanagerConfigSecret(ctx context.Context, spec *monitoringv1.ManagedAlertmanagerSpec) error {
	logger, _ := logr.FromContext(ctx)
	pubNamespace := r.opts.PublicNamespace

	// This is the default, no-op secret config. If we find a user-defined config,
	// we will overwrite the default data with the user's data.
	// If we don't find a user config, we will still proceed with ensuring this
	// default secret exists (so that the alertmanager pod doesn't crash due to no
	// config found). This flow also handles user deletion/disabling of managed AM.
	secret := &corev1.Secret{
		Name:        AlertmanagerSecretName,
		Namespace:   r.opts.OperatorNamespace,
		Annotations: componentAnnotations(),
		Labels:      alertmanagerLabels(),
		Data:        map[string][]byte{AlertmanagerConfigKey: []byte(AlertmanagerNoOpConfig)},
	}

	// Set defaults on public namespace secret.
	sel := &corev1.SecretKeySelector{
		Name: AlertmanagerPublicSecretName,
		Key:  AlertmanagerPublicSecretKey,
	}
	// Overwrite defaults if specified.
	if spec != nil && spec.ConfigSecret != nil {
		sel.Name = spec.ConfigSecret.Name
		sel.Key = spec.ConfigSecret.Key
	}

	// Try and read the secret for use.
	b, err := getSecretKeyBytes(ctx, r.client, pubNamespace, sel)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		// If the config secret is not found, it may have been manually deleted
		// (ie, to disable managed AM), so we will continue with restoring the no-op config
		// so that the managed AM pod doesn't crash loop.
		logger.Info(fmt.Sprintf("alertmanager config secret not found in namespace %s: %s", pubNamespace, err.Error()))
	} else {
		config := alertmanagerConfig{}
		if err := yaml.Unmarshal(b, &config); err != nil {
			return fmt.Errorf("load alertmanager config: %w", err)
		}

		// Only set the value if we need to. This provides a fail-safe in case users change our
		// Alertmanager image with their own. Otherwise, if we always set and they change the image,
		// their Alertmanager will fail unless they have our patch.
		if config.GoogleCloud.ExternalURL != spec.ExternalURL {
			config.GoogleCloud.ExternalURL = spec.ExternalURL

			// NOTE: We can't use direct marshal on alertmanagerConfig because of
			// secret redaction logic, not customizable in old versions.
			b, err = alertmanagerConfigMarshal(b, spec)
			if err != nil {
				return fmt.Errorf("marshal alertmanager config: %w", err)
			}
		}
		secret.Data[AlertmanagerConfigKey] = b
	}

	if err := r.client.Update(ctx, secret); apierrors.IsNotFound(err) {
		if err := r.client.Create(ctx, secret); err != nil {
			return fmt.Errorf("create alertmanager config secret: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("update alertmanager config secret: %w", err)
	}
	return nil
}

func alertmanagerConfigMarshal(userConfig []byte, overrideSpec *monitoringv1.ManagedAlertmanagerSpec) ([]byte, error) {
	inter := map[string]any{}

	if err := yaml.Unmarshal(userConfig, inter); err != nil {
		return nil, err
	}

	delete(inter, "google_cloud")

	inter["google_cloud"] = googleCloudAlertmanagerConfig{ExternalURL: overrideSpec.ExternalURL}

	return yaml.Marshal(inter)
}

type alertmanagerConfig struct {
	alertmanagerconfig.Config `yaml:",inline"`

	// Google Cloud configuration. Matches our fork's configuration.
	GoogleCloud googleCloudAlertmanagerConfig `yaml:"google_cloud,omitempty"`
}

type googleCloudAlertmanagerConfig struct {
	ExternalURL string `yaml:"external_url,omitempty"`
}

func (config *alertmanagerConfig) UnmarshalYAML(value *yaml.Node) error {
	// See: https://github.com/go-yaml/yaml/issues/125
	// Since the Prometheus configuration uses a custom unmarshaler, it is unable to be
	// unmarshal-ed unless we write our own.
	if err := value.Decode(&config.Config); err != nil {
		return err
	}
	// We must replicate the nested fields.
	googleCloudConfig := struct {
		GoogleCloud googleCloudAlertmanagerConfig `yaml:"google_cloud,omitempty"`
	}{}
	if err := value.Decode(&googleCloudConfig); err != nil {
		return err
	}
	config.GoogleCloud = googleCloudConfig.GoogleCloud
	return nil
}

// ensureAlertmanagerStatefulSet configures the managed Alertmanager instance
// to reflect the provided spec.
func (r *operatorConfigReconciler) ensureAlertmanagerStatefulSet(ctx context.Context, spec *monitoringv1.ManagedAlertmanagerSpec) error {
	if spec == nil {
		return nil
	}

	logger, _ := logr.FromContext(ctx)

	var sset appsv1.StatefulSet
	err := r.client.Get(ctx, client.ObjectKey{Namespace: r.opts.OperatorNamespace, Name: NameAlertmanager}, &sset)
	// Some users deliberately not want to run the alertmanager.
	// Only emit a warning but don't cause retries
	// as this logic gets re-triggered anyway if the StatefulSet is created later.
	if apierrors.IsNotFound(err) {
		logger.Error(err, "Alertmanager StatefulSet does not exist")
		return nil
	}
	return err
}

// ensureRuleEvaluatorDeployment reconciles the rule-evaluator Deployment's Thanos Ruler
// CLI flags (external labels and alert query URL/template) and rolls pods when config or
// mirrored secrets change.
func (r *operatorConfigReconciler) ensureRuleEvaluatorDeployment(ctx context.Context, spec *monitoringv1.RuleEvaluatorSpec, configData map[string]string, secretResourceVersion string) error {
	logger, _ := logr.FromContext(ctx)

	var deploy appsv1.Deployment
	err := r.client.Get(ctx, client.ObjectKey{Namespace: r.opts.OperatorNamespace, Name: NameRuleEvaluator}, &deploy)
	// Some users deliberately do not want to run the rule-evaluator. Only emit a warning
	// and do not retry, as this logic re-triggers if the Deployment is created later.
	if apierrors.IsNotFound(err) {
		logger.Error(err, "rule-evaluator Deployment does not exist")
		return nil
	}
	if err != nil {
		return err
	}

	var evalContainer *corev1.Container
	for i := range deploy.Spec.Template.Spec.Containers {
		if deploy.Spec.Template.Spec.Containers[i].Name == RuleEvaluatorContainerName {
			evalContainer = &deploy.Spec.Template.Spec.Containers[i]
			break
		}
	}
	if evalContainer == nil {
		return fmt.Errorf("rule-evaluator Deployment missing container %q", RuleEvaluatorContainerName)
	}
	// Skip mutating legacy rule-evaluator Deployments during rolling upgrades before the
	// Deployment switches to Thanos Ruler ("rule" subcommand).
	if len(evalContainer.Args) == 0 || evalContainer.Args[0] != "rule" {
		logger.Info("rule-evaluator Deployment is not running Thanos Ruler yet; skipping flag reconciliation")
		return nil
	}

	orig := deploy.DeepCopy()

	queryProjectID, _, _ := resolveLabels(r.opts.ProjectID, r.opts.Location, r.opts.Cluster, spec.ExternalLabels)
	if spec.QueryProjectID != "" {
		queryProjectID = spec.QueryProjectID
	}

	managedArgs, err := thanosRulerManagedArgs(spec.ExternalLabels, queryProjectID, spec.GeneratorURL)
	if err != nil {
		return fmt.Errorf("build rule-evaluator args: %w", err)
	}
	mergedArgs := mergeThanosRulerArgs(evalContainer.Args, managedArgs)
	configHash := ruleEvaluatorConfigHash(configData, secretResourceVersion)

	changed := false
	if !slices.Equal(evalContainer.Args, mergedArgs) {
		evalContainer.Args = mergedArgs
		changed = true
	}
	if deploy.Spec.Template.Annotations == nil {
		deploy.Spec.Template.Annotations = make(map[string]string)
	}
	if deploy.Spec.Template.Annotations[RuleEvaluatorConfigHashAnnotation] != configHash {
		deploy.Spec.Template.Annotations[RuleEvaluatorConfigHashAnnotation] = configHash
		changed = true
	}
	if !changed {
		return nil
	}
	if err := r.client.Patch(ctx, &deploy, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("patch rule-evaluator Deployment: %w", err)
	}
	return nil
}

// makeAlertmanagerConfigs creates the Thanos Ruler alertmanagers configuration entries as
// described in https://thanos.io/tip/components/rule.md/#configuration.
func (r *operatorConfigReconciler) makeAlertmanagerConfigs(ctx context.Context, spec *monitoringv1.AlertingSpec) ([]thanosAlertmanagerConfig, map[string][]byte, error) {
	var (
		configs    = []thanosAlertmanagerConfig{}
		secretData = make(map[string][]byte)
	)

	amNamespacedName := types.NamespacedName{
		Namespace: r.opts.OperatorNamespace,
		Name:      NameAlertmanager,
	}
	// If the default Alertmanager exists, append it to the list of Alertmanagers.
	var amSvc corev1.Service
	if resourceErr := r.client.Get(ctx, amNamespacedName, &amSvc); resourceErr != nil {
		if !apierrors.IsNotFound(resourceErr) {
			return nil, nil, fmt.Errorf("get managed alertmanager service: %w", resourceErr)
		}
	} else if ports := amSvc.Spec.Ports; len(ports) > 0 {
		// Alertmanager service should have one port defined, otherwise ignore.
		port := ports[0].Port
		configs = append(configs, thanosAlertmanagerConfig{
			Scheme:          "http",
			Timeout:         "10s",
			APIVersion:      "v2",
			StaticAddresses: []string{fmt.Sprintf("dns+%s.%s.svc:%d", amSvc.Name, amSvc.Namespace, port)},
		})
	}

	for _, am := range spec.Alertmanagers {
		cfg := thanosAlertmanagerConfig{
			Scheme:     "http",
			Timeout:    "10s",
			APIVersion: "v2",
		}
		if am.PathPrefix != "" {
			cfg.PathPrefix = am.PathPrefix
		}
		if am.Scheme != "" {
			if am.Scheme != "http" && am.Scheme != "https" {
				return nil, nil, fmt.Errorf("alertmanager %s/%s: unsupported scheme %q: must be \"http\" or \"https\"", am.Namespace, am.Name, am.Scheme)
			}
			cfg.Scheme = am.Scheme
		}
		if am.APIVersion != "" {
			if am.APIVersion != "v1" && am.APIVersion != "v2" {
				return nil, nil, fmt.Errorf("alertmanager %s/%s: unsupported API version %q: must be \"v1\" or \"v2\"", am.Namespace, am.Name, am.APIVersion)
			}
			cfg.APIVersion = am.APIVersion
		}
		if am.Timeout != "" {
			if _, err := prommodel.ParseDuration(am.Timeout); err != nil {
				return nil, nil, fmt.Errorf("invalid timeout: %w", err)
			}
			cfg.Timeout = am.Timeout
		}

		// Resolve Kubernetes Service targets via Thanos DNS service discovery.
		switch {
		case am.Port.IntVal != 0:
			cfg.StaticAddresses = []string{fmt.Sprintf("dns+%s.%s.svc:%d", am.Name, am.Namespace, am.Port.IntVal)}
		case am.Port.StrVal != "":
			cfg.StaticAddresses = []string{fmt.Sprintf("dnssrv+_%s._tcp.%s.%s.svc", am.Port.StrVal, am.Name, am.Namespace)}
		default:
			return nil, nil, fmt.Errorf("alertmanager %s/%s: port must be specified", am.Namespace, am.Name)
		}

		var httpCfg thanosHTTPClientCfg
		hasHTTPConfig := false

		// Authorization.
		if am.Authorization != nil {
			if am.Authorization.Type != "" && !strings.EqualFold(am.Authorization.Type, "Bearer") {
				return nil, nil, fmt.Errorf("unsupported alertmanager authorization type %q: Thanos Ruler supports Bearer tokens", am.Authorization.Type)
			}
			if c := am.Authorization.Credentials; c != nil {
				b, err := getSecretKeyBytes(ctx, r.client, r.opts.PublicNamespace, c)
				if err != nil {
					return nil, nil, err
				}
				p := pathForSelector(r.opts.PublicNamespace, &monitoringv1.SecretOrConfigMap{Secret: c})
				secretData[p] = b
				httpCfg.BearerTokenFile = path.Join(secretsDir, p)
				hasHTTPConfig = true
			}
		}

		// TLS config.
		if am.TLS != nil {
			// Thanos clientconfig.TLSConfig uses yaml.UnmarshalStrict and does not support
			// min_version or max_version; reject them explicitly rather than silently dropping.
			if am.TLS.MinVersion != "" || am.TLS.MaxVersion != "" {
				return nil, nil, fmt.Errorf("alertmanager %s/%s: TLS minVersion/maxVersion are not supported by Thanos Ruler", am.Namespace, am.Name)
			}

			tlsCfg := &thanosTLSConfig{
				InsecureSkipVerify: am.TLS.InsecureSkipVerify,
				ServerName:         am.TLS.ServerName,
			}
			if am.TLS.CA != nil {
				p := pathForSelector(r.opts.PublicNamespace, am.TLS.CA)
				b, err := getSecretOrConfigMapBytes(ctx, r.client, r.opts.PublicNamespace, am.TLS.CA)
				if err != nil {
					return nil, nil, err
				}
				secretData[p] = b
				tlsCfg.CAFile = path.Join(secretsDir, p)
			}
			if am.TLS.Cert != nil {
				p := pathForSelector(r.opts.PublicNamespace, am.TLS.Cert)
				b, err := getSecretOrConfigMapBytes(ctx, r.client, r.opts.PublicNamespace, am.TLS.Cert)
				if err != nil {
					return nil, nil, err
				}
				secretData[p] = b
				tlsCfg.CertFile = path.Join(secretsDir, p)
			}
			if am.TLS.KeySecret != nil {
				p := pathForSelector(r.opts.PublicNamespace, &monitoringv1.SecretOrConfigMap{Secret: am.TLS.KeySecret})
				b, err := getSecretKeyBytes(ctx, r.client, r.opts.PublicNamespace, am.TLS.KeySecret)
				if err != nil {
					return nil, nil, err
				}
				secretData[p] = b
				tlsCfg.KeyFile = path.Join(secretsDir, p)
			}

			httpCfg.TLSConfig = tlsCfg
			hasHTTPConfig = true
		}

		if hasHTTPConfig {
			cfg.HTTPConfig = &httpCfg
		}
		configs = append(configs, cfg)
	}

	return configs, secretData, nil
}

// getSecretOrConfigMapBytes is a helper function to conditionally fetch
// the secret or configmap selector payloads.
func getSecretOrConfigMapBytes(ctx context.Context, c client.Reader, namespace string, scm *monitoringv1.SecretOrConfigMap) ([]byte, error) {
	var (
		b   []byte
		err error
	)
	if secret := scm.Secret; secret != nil {
		b, err = getSecretKeyBytes(ctx, c, namespace, secret)
		if err != nil {
			return b, err
		}
	} else if cm := scm.ConfigMap; cm != nil {
		b, err = getConfigMapKeyBytes(ctx, c, namespace, cm)
		if err != nil {
			return b, err
		}
	}
	return b, nil
}

// getSecretKeyBytes processes the given NamespacedSecretKeySelector and returns the referenced data.
func getSecretKeyBytes(ctx context.Context, c client.Reader, namespace string, sel *corev1.SecretKeySelector) ([]byte, error) {
	var (
		secret = &corev1.Secret{}
		nn     = types.NamespacedName{
			Namespace: namespace,
			Name:      sel.Name,
		}
	)
	err := c.Get(ctx, nn, secret)
	if err != nil {
		return nil, fmt.Errorf("get secret: %w", err)
	}
	if b, ok := secret.Data[sel.Key]; ok {
		return b, nil
	} else if s, ok := secret.StringData[sel.Key]; ok {
		return []byte(s), nil
	}
	return nil, fmt.Errorf("key %q in secret %q not found", sel.Key, sel.Name)
}

// getConfigMapKeyBytes processes the given NamespacedConfigMapKeySelector and returns the referenced data.
func getConfigMapKeyBytes(ctx context.Context, c client.Reader, namespace string, sel *corev1.ConfigMapKeySelector) ([]byte, error) {
	var (
		cm = &corev1.ConfigMap{}
		nn = types.NamespacedName{
			Namespace: namespace,
			Name:      sel.Name,
		}
	)
	err := c.Get(ctx, nn, cm)
	if err != nil {
		return nil, fmt.Errorf("get configmap: %w", err)
	}
	if s, ok := cm.Data[sel.Key]; ok {
		return []byte(s), nil
	} else if b, ok := cm.BinaryData[sel.Key]; ok {
		return b, nil
	}
	return nil, fmt.Errorf("key %q in configmap %q not found", sel.Key, sel.Name)
}

// pathForSelector creates the filepath for the provided NamespacedSecretOrConfigMap.
// This can be used to avoid naming collisions of like-keys across K8s resources.
func pathForSelector(namespace string, scm *monitoringv1.SecretOrConfigMap) string {
	if scm == nil {
		return ""
	}
	if scm.ConfigMap != nil {
		return fmt.Sprintf("%s_%s_%s_%s", "configmap", namespace, scm.ConfigMap.Name, scm.ConfigMap.Key)
	}
	if scm.Secret != nil {
		return fmt.Sprintf("%s_%s_%s_%s", "secret", namespace, scm.Secret.Name, scm.Secret.Key)
	}
	return ""
}

// defaultOperatorConfig defaults OperatorConfig external labels from the operator
// options, returning true if the OperatorConfig was updated.
func defaultOperatorConfig(opts Options, oc *monitoringv1.OperatorConfig) bool {
	// Upsert projectID, location, and cluster to external labels.
	// If not present in external labels, use the values passed to the operator.
	// If present in external labels, this is effectively a no-op.
	// Do this for both collection and rule-evaluator configuration.
	collectionUpdated := defaultExternalLabels(opts, &oc.Collection.ExternalLabels)
	rulesUpdated := defaultExternalLabels(opts, &oc.Rules.ExternalLabels)
	return collectionUpdated || rulesUpdated
}

func defaultExternalLabels(opts Options, externalLabels *map[string]string) bool {
	projectID, location, cluster := resolveLabels(opts.ProjectID, opts.Location, opts.Cluster, *externalLabels)
	expected := map[string]string{
		export.KeyProjectID: projectID,
		export.KeyLocation:  location,
		export.KeyCluster:   cluster,
	}
	if *externalLabels == nil {
		*externalLabels = expected
		return true
	}
	updated := false
	for key, val := range expected {
		if (*externalLabels)[key] != val {
			(*externalLabels)[key] = val
			updated = true
		}
	}
	return updated
}

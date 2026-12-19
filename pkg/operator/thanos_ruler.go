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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"

	prommodel "github.com/prometheus/common/model"
)

const (
	// RuleEvaluatorQueryConfigFilename is the ConfigMap key holding the Thanos Ruler --query.config-file YAML.
	RuleEvaluatorQueryConfigFilename = "query.yaml"
	// RuleEvaluatorRemoteWriteConfigFilename is the ConfigMap key holding the Thanos Ruler --remote-write.config-file YAML.
	RuleEvaluatorRemoteWriteConfigFilename = "remote-write.yaml"
	// RuleEvaluatorAlertmanagersConfigFilename is the ConfigMap key holding the Thanos Ruler --alertmanagers.config-file YAML.
	RuleEvaluatorAlertmanagersConfigFilename = "alertmanagers.yaml"

	// RuleEvaluatorConfigHashAnnotation tracks the hash of Thanos Ruler configs and the mirrored
	// rules Secret ResourceVersion on the pod template so config or secret changes roll the Deployment
	// (Thanos Ruler /-/reload reloads rule files only).
	RuleEvaluatorConfigHashAnnotation = "monitoring.googleapis.com/rule-evaluator-config-hash"

	gcmHost                        = "monitoring.googleapis.com:443"
	gcmRemoteWriteV2URL            = "https://monitoring.googleapis.com/v1/prometheus/api/v2/write"
	gcmRW2ProtobufMessage          = "io.prometheus.write.v2.Request"
	gcmRW2ModeStatelessST          = "stateless-st"
	gcmRW2MaxSamplesPerSend        = 200
	cloudConsoleBaseURL            = "https://console.cloud.google.com"
	cloudConsoleMetricsExplorerURL = cloudConsoleBaseURL + "/monitoring/metrics-explorer"
	defaultAlertQueryTmpl          = "/graph?g0.expr={{.Expr}}&g0.tab=1"
	thanosFlagLabel                = "--label"
	thanosFlagAlertQueryURL        = "--alert.query-url"
	thanosFlagAlertQueryTmpl       = "--alert.query-template"
)

// thanosQueryConfig matches github.com/thanos-io/thanos/pkg/clientconfig.Config YAML schema.
type thanosQueryConfig struct {
	Scheme          string               `yaml:"scheme"`
	PathPrefix      string               `yaml:"path_prefix,omitempty"`
	StaticAddresses []string             `yaml:"static_configs"`
	HTTPConfig      *thanosHTTPClientCfg `yaml:"http_config,omitempty"`
}

// thanosHTTPClientCfg matches github.com/thanos-io/thanos/pkg/clientconfig.HTTPClientConfig YAML schema.
type thanosHTTPClientCfg struct {
	BearerTokenFile string              `yaml:"bearer_token_file,omitempty"`
	GoogleIAM       *thanosGoogleIAMCfg `yaml:"google_iam,omitempty"`
	TLSConfig       *thanosTLSConfig    `yaml:"tls_config,omitempty"`
}

// thanosGoogleIAMCfg matches Google Cloud IAM auth config for both Thanos query clients and Prometheus remote_write.
type thanosGoogleIAMCfg struct {
	CredentialsFile string `yaml:"credentials_file,omitempty"`
}

// thanosTLSConfig matches github.com/thanos-io/thanos/pkg/clientconfig.TLSConfig YAML schema.
type thanosTLSConfig struct {
	CAFile             string `yaml:"ca_file,omitempty"`
	CertFile           string `yaml:"cert_file,omitempty"`
	KeyFile            string `yaml:"key_file,omitempty"`
	ServerName         string `yaml:"server_name,omitempty"`
	InsecureSkipVerify bool   `yaml:"insecure_skip_verify,omitempty"`
}

// thanosRemoteWriteFile matches the YAML schema expected by Thanos Ruler --remote-write.config-file.
type thanosRemoteWriteFile struct {
	RemoteWrite []thanosRemoteWriteConfig `yaml:"remote_write"`
}

type thanosRemoteWriteConfig struct {
	Name                 string                     `yaml:"name,omitempty"`
	URL                  string                     `yaml:"url"`
	ProtobufMessage      string                     `yaml:"protobuf_message"`
	Mode                 string                     `yaml:"mode"`
	SendNativeHistograms bool                       `yaml:"send_native_histograms,omitempty"`
	Headers              map[string]string          `yaml:"headers,omitempty"`
	QueueConfig          *thanosRemoteWriteQueueCfg `yaml:"queue_config,omitempty"`
	GoogleIAM            *thanosGoogleIAMCfg        `yaml:"google_iam,omitempty"`
}

type thanosRemoteWriteQueueCfg struct {
	MaxSamplesPerSend int  `yaml:"max_samples_per_send,omitempty"`
	RetryOnHTTP429    bool `yaml:"retry_on_http_429,omitempty"`
}

// thanosAlertingConfig matches github.com/thanos-io/thanos/pkg/alert.AlertingConfig YAML schema.
type thanosAlertingConfig struct {
	Alertmanagers []thanosAlertmanagerConfig `yaml:"alertmanagers"`
}

type thanosAlertmanagerConfig struct {
	HTTPConfig      *thanosHTTPClientCfg `yaml:"http_config,omitempty"`
	StaticAddresses []string             `yaml:"static_configs"`
	Scheme          string               `yaml:"scheme"`
	PathPrefix      string               `yaml:"path_prefix,omitempty"`
	Timeout         string               `yaml:"timeout,omitempty"`
	APIVersion      string               `yaml:"api_version"`
}

// cloudConsoleAlertQueryTemplate builds a Thanos --alert.query-template that produces
// Cloud Console Metrics Explorer URLs matching the legacy rule-evaluator format.
func cloudConsoleAlertQueryTemplate(projectID string) string {
	return fmt.Sprintf(
		`/monitoring/metrics-explorer;endTime={{.FiredAt.UTC.Format "2006-01-02T15:04:05Z07:00"}};startTime={{(addDuration .FiredAt "-1h").UTC.Format "2006-01-02T15:04:05Z07:00"}}?project=%s&pageState={{printf "{\"xyChart\":{\"dataSets\":[{\"prometheusQuery\":%%s}]}}" (toJson .RawExpr) | urlquery}}`,
		url.QueryEscape(projectID),
	)
}

// escapeKubeContainerArg escapes Kubernetes $(VAR) env expansion syntax in container args.
func escapeKubeContainerArg(s string) string {
	return strings.ReplaceAll(s, "$(", "$$(")
}

// thanosRulerManagedArgs builds the operator-managed CLI flags for the Thanos Ruler container.
func thanosRulerManagedArgs(externalLabels map[string]string, queryProjectID, generatorURL string) ([]string, error) {
	var args []string
	for _, k := range slices.Sorted(maps.Keys(externalLabels)) {
		if !prommodel.UTF8Validation.IsValidLabelName(k) || strings.Contains(k, "=") {
			return nil, fmt.Errorf("invalid external label name %q", k)
		}
		// Thanos --label uses strconv.Unquote on the value portion.
		args = append(args, fmt.Sprintf("%s=%s=%s", thanosFlagLabel, escapeKubeContainerArg(k), escapeKubeContainerArg(strconv.Quote(externalLabels[k]))))
	}
	trimmedGeneratorURL := strings.TrimRight(generatorURL, "/")
	if trimmedGeneratorURL != "" && trimmedGeneratorURL != cloudConsoleMetricsExplorerURL {
		args = append(args,
			fmt.Sprintf("%s=%s", thanosFlagAlertQueryURL, escapeKubeContainerArg(trimmedGeneratorURL)),
			fmt.Sprintf("%s=%s", thanosFlagAlertQueryTmpl, defaultAlertQueryTmpl),
		)
	} else {
		args = append(args,
			fmt.Sprintf("%s=%s", thanosFlagAlertQueryURL, cloudConsoleBaseURL),
			fmt.Sprintf("%s=%s", thanosFlagAlertQueryTmpl, cloudConsoleAlertQueryTemplate(queryProjectID)),
		)
	}
	return args, nil
}

// mergeThanosRulerArgs replaces operator-managed Thanos Ruler flags while preserving
// all other existing container arguments in place.
func mergeThanosRulerArgs(existing, managed []string) []string {
	out := make([]string, 0, len(existing)+len(managed))
	for i := 0; i < len(existing); i++ {
		arg := existing[i]
		if isManagedThanosFlag(arg) {
			// Skip separate value argument when the flag is written as "--flag value".
			if !strings.Contains(arg, "=") && i+1 < len(existing) {
				i++
			}
			continue
		}
		out = append(out, arg)
	}
	return append(out, managed...)
}

func isManagedThanosFlag(arg string) bool {
	for _, flag := range []string{thanosFlagLabel, thanosFlagAlertQueryURL, thanosFlagAlertQueryTmpl} {
		if arg == flag || strings.HasPrefix(arg, flag+"=") {
			return true
		}
	}
	return false
}

// ruleEvaluatorConfigHash computes a deterministic hash over the generated Thanos Ruler
// ConfigMap data and the mirrored rules Secret ResourceVersion so the operator rolls pods
// when either changes without hashing raw secret bytes into a public annotation.
func ruleEvaluatorConfigHash(configData map[string]string, secretResourceVersion string) string {
	h := sha256.New()
	for _, k := range slices.Sorted(maps.Keys(configData)) {
		_, _ = fmt.Fprintf(h, "cm:%s=%d:%s\n", k, len(configData[k]), configData[k])
	}
	_, _ = fmt.Fprintf(h, "secret-rv:%s\n", secretResourceVersion)
	return hex.EncodeToString(h.Sum(nil))[:16]
}

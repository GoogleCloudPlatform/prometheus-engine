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

package v1

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	prommodel "github.com/prometheus/common/model"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
)

func TestOperatorConfigCRDValidation(t *testing.T) {
	openapiValidator, structural, celValidator := compileCRDValidators(t, "operatorconfigs.monitoring.googleapis.com")

	validateCRD := func(obj map[string]any) []string {
		defaulting.PruneNonNullableNullsWithoutDefaults(obj, structural)
		defaulting.Default(obj, structural)

		var errs []string
		openapiResult := openapiValidator.Validate(obj)
		for _, e := range openapiResult.Errors {
			errs = append(errs, e.Error())
		}
		celErrors, _ := celValidator.Validate(t.Context(), nil, structural, obj, nil, celconfig.RuntimeCELCostBudget)
		for _, e := range celErrors {
			errs = append(errs, e.Error())
		}
		return errs
	}

	alertmanagerPayload := func(am map[string]any) map[string]any {
		return map[string]any{
			"apiVersion": "monitoring.googleapis.com/v1",
			"kind":       "OperatorConfig",
			"metadata": map[string]any{
				"name":      "config",
				"namespace": "gmp-public",
			},
			"rules": map[string]any{
				"alerting": map[string]any{
					"alertmanagers": []any{am},
				},
			},
		}
	}

	tests := []struct {
		name                    string
		payload                 map[string]any
		wantErrMsg              string
		wantManagedAlertmanager map[string]any
	}{
		{
			name: "valid minimal defaults managedAlertmanager",
			payload: map[string]any{
				"apiVersion": "monitoring.googleapis.com/v1",
				"kind":       "OperatorConfig",
				"metadata": map[string]any{
					"name":      "config",
					"namespace": "gmp-public",
				},
			},
			wantManagedAlertmanager: map[string]any{
				"configSecret": map[string]any{
					"name": "alertmanager",
					"key":  "alertmanager.yaml",
				},
			},
		},
		{
			name: "partial managedAlertmanager defaults configSecret",
			payload: map[string]any{
				"apiVersion": "monitoring.googleapis.com/v1",
				"kind":       "OperatorConfig",
				"metadata": map[string]any{
					"name":      "config",
					"namespace": "gmp-public",
				},
				"managedAlertmanager": map[string]any{
					"externalURL": "https://alertmanager.example.com",
				},
			},
			wantManagedAlertmanager: map[string]any{
				"configSecret": map[string]any{
					"name": "alertmanager",
					"key":  "alertmanager.yaml",
				},
				"externalURL": "https://alertmanager.example.com",
			},
		},
		{
			name: "non-nullable null fields are pruned before validation",
			payload: map[string]any{
				"apiVersion": "monitoring.googleapis.com/v1",
				"kind":       "OperatorConfig",
				"metadata": map[string]any{
					"name":      "config",
					"namespace": "gmp-public",
				},
				"exports": nil,
			},
		},
		{
			name: "valid fully-populated config with secret selectors",
			payload: map[string]any{
				"apiVersion": "monitoring.googleapis.com/v1",
				"kind":       "OperatorConfig",
				"metadata": map[string]any{
					"name":      "config",
					"namespace": "gmp-public",
				},
				"collection": map[string]any{
					"externalLabels": map[string]any{
						"env": "prod",
					},
					"compression": "gzip",
					"credentials": map[string]any{
						"name": "collection-sa",
						"key":  "key.json",
					},
					"kubeletScraping": map[string]any{
						"interval":              "30s",
						"tlsInsecureSkipVerify": true,
					},
				},
				"exports": []any{
					map[string]any{
						"url": "https://remote-write.example.com/api/v1/write",
					},
				},
				"managedAlertmanager": map[string]any{
					"configSecret": map[string]any{
						"name": "custom-alertmanager",
						"key":  "alertmanager.yaml",
					},
					"externalURL": "https://alertmanager.example.com",
				},
				"features": map[string]any{
					"targetStatus": map[string]any{
						"enabled": true,
					},
					"config": map[string]any{
						"compression": "gzip",
					},
				},
				"scaling": map[string]any{
					"vpa": map[string]any{
						"enabled": true,
					},
				},
				"rules": map[string]any{
					"externalLabels": map[string]any{
						"region": "us-central1",
					},
					"queryProjectID": "my-project",
					"generatorUrl":   "https://example.com/graph",
					"credentials": map[string]any{
						"name": "rules-sa",
						"key":  "key.json",
					},
					"alerting": map[string]any{
						"alertmanagers": []any{
							map[string]any{
								"name":      "am-secrets",
								"namespace": "gmp-public",
								"port":      9093,
								"scheme":    "https",
								"timeout":   "10s",
								"authorization": map[string]any{
									"type": "Bearer",
									"credentials": map[string]any{
										"name": "am-auth",
										"key":  "token",
									},
								},
								"tls": map[string]any{
									"ca": map[string]any{
										"secret": map[string]any{
											"name": "am-ca",
											"key":  "ca.crt",
										},
									},
									"cert": map[string]any{
										"secret": map[string]any{
											"name": "am-cert",
											"key":  "tls.crt",
										},
									},
									"keySecret": map[string]any{
										"name": "am-key",
										"key":  "tls.key",
									},
								},
							},
							map[string]any{
								"name":      "am-configmaps",
								"namespace": "gmp-public",
								"port":      "web",
								"tls": map[string]any{
									"ca": map[string]any{
										"configMap": map[string]any{
											"name": "am-ca-cm",
											"key":  "ca.crt",
										},
									},
									"cert": map[string]any{
										"configMap": map[string]any{
											"name": "am-cert-cm",
											"key":  "tls.crt",
										},
									},
								},
							},
						},
					},
				},
			},
			wantManagedAlertmanager: map[string]any{
				"configSecret": map[string]any{
					"name": "custom-alertmanager",
					"key":  "alertmanager.yaml",
				},
				"externalURL": "https://alertmanager.example.com",
			},
		},
		{
			name: "TLS CA secret and configMap mutually exclusive",
			payload: alertmanagerPayload(map[string]any{
				"name":      "am",
				"namespace": "gmp-public",
				"port":      9093,
				"tls": map[string]any{
					"ca": map[string]any{
						"secret": map[string]any{
							"name": "my-secret",
							"key":  "ca.crt",
						},
						"configMap": map[string]any{
							"name": "my-configmap",
							"key":  "ca.crt",
						},
					},
				},
			}),
			wantErrMsg: "SecretOrConfigMap fields are mutually exclusive",
		},
		{
			name: "TLS Cert secret and configMap mutually exclusive",
			payload: alertmanagerPayload(map[string]any{
				"name":      "am",
				"namespace": "gmp-public",
				"port":      9093,
				"tls": map[string]any{
					"cert": map[string]any{
						"secret": map[string]any{
							"name": "my-secret",
							"key":  "tls.crt",
						},
						"configMap": map[string]any{
							"name": "my-configmap",
							"key":  "tls.crt",
						},
					},
				},
			}),
			wantErrMsg: "SecretOrConfigMap fields are mutually exclusive",
		},
		{
			name: "missing collection credentials secret name",
			payload: map[string]any{
				"collection": map[string]any{
					"credentials": map[string]any{
						"key": "key.json",
					},
				},
			},
			wantErrMsg: "missing secret key selector name",
		},
		{
			name: "empty collection credentials secret name",
			payload: map[string]any{
				"collection": map[string]any{
					"credentials": map[string]any{
						"name": "",
						"key":  "key.json",
					},
				},
			},
			wantErrMsg: "missing secret key selector name",
		},
		{
			name: "missing managedAlertmanager configSecret name",
			payload: map[string]any{
				"managedAlertmanager": map[string]any{
					"configSecret": map[string]any{
						"key": "alertmanager.yaml",
					},
				},
			},
			wantErrMsg: "missing secret key selector name",
		},
		{
			name: "missing rules credentials secret name",
			payload: map[string]any{
				"rules": map[string]any{
					"credentials": map[string]any{
						"key": "key.json",
					},
				},
			},
			wantErrMsg: "missing secret key selector name",
		},
		{
			name: "missing alertmanager authorization credentials secret name",
			payload: alertmanagerPayload(map[string]any{
				"name":      "am",
				"namespace": "gmp-public",
				"port":      9093,
				"authorization": map[string]any{
					"credentials": map[string]any{
						"key": "token",
					},
				},
			}),
			wantErrMsg: "missing secret key selector name",
		},
		{
			name: "missing alertmanager TLS keySecret name",
			payload: alertmanagerPayload(map[string]any{
				"name":      "am",
				"namespace": "gmp-public",
				"port":      9093,
				"tls": map[string]any{
					"keySecret": map[string]any{
						"key": "tls.key",
					},
				},
			}),
			wantErrMsg: "missing secret key selector name",
		},
		{
			name: "missing alertmanager TLS CA secret name",
			payload: alertmanagerPayload(map[string]any{
				"name":      "am",
				"namespace": "gmp-public",
				"port":      9093,
				"tls": map[string]any{
					"ca": map[string]any{
						"secret": map[string]any{
							"key": "ca.crt",
						},
					},
				},
			}),
			wantErrMsg: "missing secret key selector name",
		},
		{
			name: "missing alertmanager TLS Cert secret name",
			payload: alertmanagerPayload(map[string]any{
				"name":      "am",
				"namespace": "gmp-public",
				"port":      9093,
				"tls": map[string]any{
					"cert": map[string]any{
						"secret": map[string]any{
							"key": "tls.crt",
						},
					},
				},
			}),
			wantErrMsg: "missing secret key selector name",
		},
		{
			name: "invalid collection compression enum",
			payload: map[string]any{
				"collection": map[string]any{
					"compression": "snappy",
				},
			},
			wantErrMsg: "collection.compression in body should be one of [none gzip]",
		},
		{
			name: "invalid features config compression enum",
			payload: map[string]any{
				"features": map[string]any{
					"config": map[string]any{
						"compression": "snappy",
					},
				},
			},
			wantErrMsg: "features.config.compression in body should be one of [none gzip]",
		},
		{
			name: "invalid kubeletScraping interval duration",
			payload: map[string]any{
				"collection": map[string]any{
					"kubeletScraping": map[string]any{
						"interval": "xyz",
					},
				},
			},
			wantErrMsg: "collection.kubeletScraping.interval in body must be of type duration",
		},
		{
			name: "empty kubeletScraping interval",
			payload: map[string]any{
				"collection": map[string]any{
					"kubeletScraping": map[string]any{
						"interval": "",
					},
				},
			},
			wantErrMsg: "collection.kubeletScraping.interval in body must be of type duration",
		},
		{
			name: "fractional kubeletScraping interval rejected",
			payload: map[string]any{
				"collection": map[string]any{
					"kubeletScraping": map[string]any{
						"interval": "1.5s",
					},
				},
			},
			wantErrMsg: "collection.kubeletScraping.interval in body should match",
		},
		{
			name: "negative kubeletScraping interval rejected",
			payload: map[string]any{
				"collection": map[string]any{
					"kubeletScraping": map[string]any{
						"interval": "-5s",
					},
				},
			},
			wantErrMsg: "collection.kubeletScraping.interval in body should match",
		},
		{
			name: "overflowing kubeletScraping interval rejected",
			payload: map[string]any{
				"collection": map[string]any{
					"kubeletScraping": map[string]any{
						"interval": "10000000000s",
					},
				},
			},
			wantErrMsg: "collection.kubeletScraping.interval in body should match",
		},
		{
			name: "out-of-order kubeletScraping interval units rejected",
			payload: map[string]any{
				"collection": map[string]any{
					"kubeletScraping": map[string]any{
						"interval": "1m1d",
					},
				},
			},
			wantErrMsg: "collection.kubeletScraping.interval in body should match",
		},
		{
			name: "omitted kubeletScraping interval required",
			payload: map[string]any{
				"collection": map[string]any{
					"kubeletScraping": map[string]any{},
				},
			},
			wantErrMsg: "collection.kubeletScraping.interval in body is required",
		},
		{
			name: "invalid alertmanager timeout duration",
			payload: alertmanagerPayload(map[string]any{
				"name":      "am",
				"namespace": "gmp-public",
				"port":      9093,
				"timeout":   "xyz",
			}),
			wantErrMsg: "rules.alerting.alertmanagers[0].timeout in body must be of type duration",
		},
		{
			name: "omitted alertmanager required fields",
			payload: alertmanagerPayload(map[string]any{
				"name": "am",
			}),
			wantErrMsg: "namespace in body is required",
		},
		{
			name: "omitted secret key required field",
			payload: map[string]any{
				"collection": map[string]any{
					"credentials": map[string]any{
						"name": "my-secret",
					},
				},
			},
			wantErrMsg: "collection.credentials.key in body is required",
		},
		{
			name: "invalid rules generatorUrl",
			payload: map[string]any{
				"rules": map[string]any{
					"generatorUrl": "http://:::",
				},
			},
			wantErrMsg: "generatorUrl must be a valid URL",
		},
		{
			name: "invalid exports url",
			payload: map[string]any{
				"exports": []any{
					map[string]any{
						"url": "http://:::",
					},
				},
			},
			wantErrMsg: "url must be a valid URL",
		},
		{
			name: "invalid managedAlertmanager externalURL",
			payload: map[string]any{
				"managedAlertmanager": map[string]any{
					"externalURL": "http://:::",
				},
			},
			wantErrMsg: "externalURL must be a valid URL",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			errs := validateCRD(tc.payload)
			joined := strings.Join(errs, "; ")
			if tc.wantErrMsg == "" && len(errs) > 0 {
				t.Errorf("expected no errors, got: %s", joined)
			}
			if tc.wantErrMsg != "" && !strings.Contains(joined, tc.wantErrMsg) {
				t.Errorf("expected error containing %q, got: %s", tc.wantErrMsg, joined)
			}
			if tc.wantManagedAlertmanager != nil {
				if diff := cmp.Diff(tc.wantManagedAlertmanager, tc.payload["managedAlertmanager"]); diff != "" {
					t.Errorf("managedAlertmanager diff (-want +got):\n%s", diff)
				}
			}
		})
	}

	t.Run("valid kubeletScraping Prometheus durations match ParseDuration", func(t *testing.T) {
		for _, interval := range []string{"0", "500ms", "15s", "1m30s", "2h", "1d", "1w"} {
			t.Run(interval, func(t *testing.T) {
				errs := validateCRD(map[string]any{
					"collection": map[string]any{
						"kubeletScraping": map[string]any{
							"interval": interval,
						},
					},
				})
				if len(errs) > 0 {
					t.Errorf("expected %q to be valid in CRD, got: %s", interval, strings.Join(errs, "; "))
				}
				if _, err := prommodel.ParseDuration(interval); err != nil {
					t.Errorf("expected %q to be valid in prommodel.ParseDuration, got: %v", interval, err)
				}
			})
		}
	})
}

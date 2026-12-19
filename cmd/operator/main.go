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

package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"cloud.google.com/go/compute/metadata"
	"github.com/go-logr/logr"
	"github.com/oklog/run"
	versioninfo "github.com/prometheus/client_golang/prometheus/collectors/version"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap/zapcore"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	// Blank import required to register GCP auth handlers to talk to GKE clusters.
	_ "k8s.io/client-go/plugin/pkg/client/auth/gcp"

	"github.com/GoogleCloudPlatform/prometheus-engine/pkg/operator"
	"github.com/GoogleCloudPlatform/prometheus-engine/pkg/secutil"
)

const (
	defaultTLSDir      = "/etc/tls/private"
	gceMetadataTimeout = 5 * time.Second
)

type metadataProvider interface {
	OnGCEWithContext(ctx context.Context) bool
	ProjectIDWithContext(ctx context.Context) (string, error)
	InstanceAttributeValueWithContext(ctx context.Context, attr string) (string, error)
}

func populateMetadataDefaults(ctx context.Context, md metadataProvider, projectID, cluster, location *string) error {
	if projectID == nil || cluster == nil || location == nil {
		return errors.New("projectID, cluster, and location pointers must not be nil")
	}
	if *projectID != "" && *cluster != "" && *location != "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, gceMetadataTimeout)
	defer cancel()

	if !md.OnGCEWithContext(ctx) {
		return nil
	}
	var errList []error
	if *projectID == "" {
		if val, err := md.ProjectIDWithContext(ctx); err != nil {
			errList = append(errList, err)
		} else {
			*projectID = val
		}
	}
	if *cluster == "" {
		if val, err := md.InstanceAttributeValueWithContext(ctx, "cluster-name"); err != nil {
			errList = append(errList, err)
		} else {
			*cluster = val
		}
	}
	if *location == "" {
		if val, err := md.InstanceAttributeValueWithContext(ctx, "cluster-location"); err != nil {
			errList = append(errList, err)
		} else {
			*location = val
		}
	}
	return errors.Join(errList...)
}

// warnDeprecatedWebhookFlags logs a one-time warning if any deprecated webhook
// or TLS flags were explicitly passed on the command line.
func warnDeprecatedWebhookFlags(fs *flag.FlagSet, logger logr.Logger) {
	var set []string
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "tls-cert-base64", "tls-key-base64", "ca-cert-base64", "cert-dir", "webhook-addr":
			set = append(set, "-"+f.Name)
		}
	})
	if len(set) > 0 {
		logger.Info("deprecated webhook flags are ignored and will be removed in a future release", "flags", set)
	}
}

func main() {
	ctx := context.Background()

	var (
		logVerbosity      = flag.Int("v", 0, "Logging verbosity")
		projectID         = flag.String("project-id", "", "Project ID of the cluster. May be left empty on GKE.")
		location          = flag.String("location", "", "Google Cloud region or zone where your data will be stored. May be left empty on GKE.")
		cluster           = flag.String("cluster", "", "Name of the cluster the operator acts on. May be left empty on GKE.")
		operatorNamespace = flag.String("operator-namespace", operator.DefaultOperatorNamespace,
			"Namespace in which the operator manages its resources.")
		publicNamespace = flag.String("public-namespace", operator.DefaultPublicNamespace,
			"Namespace in which the operator reads user-provided resources.")

		// The operator no longer serves admission webhooks. These flags are accepted
		// and ignored so that existing manifests keep working during upgrades.
		_ = flag.String("tls-cert-base64", "", "Deprecated: no-op. The operator no longer serves admission webhooks.")
		_ = flag.String("tls-key-base64", "", "Deprecated: no-op. The operator no longer serves admission webhooks.")
		_ = flag.String("ca-cert-base64", "", "Deprecated: no-op. The operator no longer serves admission webhooks.")
		_ = flag.String("cert-dir", defaultTLSDir, "Deprecated: no-op. The operator no longer serves admission webhooks.")
		_ = flag.String("webhook-addr", ":10250", "Deprecated: no-op. The operator no longer serves admission webhooks.")

		probeAddr   = flag.String("probe-addr", ":18081", "Address to outputs probe statuses (e.g. /readyz and /healthz)")
		metricsAddr = flag.String("metrics-addr", ":18080", "Address to emit metrics on.")

		// Permit the operator to cleanup previously-managed resources that
		// are missing the provided annotation. An empty string disables this
		// feature.
		cleanupAnnotKey = flag.String("cleanup-unless-annotation-key", "",
			"Clean up operator-managed workloads without the provided annotation key.")
		disableRuleEvaluatorGCMAuth = flag.Bool("rules.debug.disable-auth", false,
			"Disable Google IAM authentication in generated Thanos Ruler query and remote-write configs (for debugging/testing).")
	)
	flag.Parse()

	logger := zap.New(zap.Level(zapcore.Level(-*logVerbosity)))
	ctrl.SetLogger(logger)
	warnDeprecatedWebhookFlags(flag.CommandLine, logger)

	if err := secutil.CheckFIPS140(slog.New(logr.ToSlogHandler(logger))); err != nil {
		os.Exit(1)
	}

	if err := populateMetadataDefaults(ctx, metadata.NewClient(nil), projectID, cluster, location); err != nil {
		logger.Error(err, "unable to fetch Google Cloud metadata")
	}

	cfg, err := ctrl.GetConfig()
	if err != nil {
		logger.Error(err, "loading kubeconfig failed")
		os.Exit(1)
	}

	// controller-runtime creates a registry against which its metrics are registered globally.
	// Using it as our non-global registry is the easiest way to combine metrics into a single
	// /metrics endpoint.
	// It already has the GoCollector and ProcessCollector metrics installed.
	metrics := ctrlmetrics.Registry
	metrics.MustRegister(versioninfo.NewCollector("operator")) // Add build_info metric.

	op, err := operator.New(logger, cfg, operator.Options{
		ProjectID:                   *projectID,
		Location:                    *location,
		Cluster:                     *cluster,
		OperatorNamespace:           *operatorNamespace,
		PublicNamespace:             *publicNamespace,
		ProbeAddr:                   *probeAddr,
		CleanupAnnotKey:             *cleanupAnnotKey,
		DisableRuleEvaluatorGCMAuth: *disableRuleEvaluatorGCMAuth,
	})
	if err != nil {
		logger.Error(err, "instantiating operator failed")
		os.Exit(1)
	}

	var g run.Group
	// Termination handler.
	{
		term := make(chan os.Signal, 1)
		cancel := make(chan struct{})
		signal.Notify(term, os.Interrupt, syscall.SIGTERM)

		g.Add(
			func() error {
				select {
				case <-term:
					logger.Info("received SIGTERM, exiting gracefully...")
				case <-cancel:
				}
				return nil
			},
			func(error) {
				close(cancel)
			},
		)
	}
	// Operator monitoring.
	{
		server := &http.Server{Addr: *metricsAddr}
		http.Handle("/metrics", promhttp.HandlerFor(metrics, promhttp.HandlerOpts{Registry: metrics}))
		g.Add(func() error {
			return server.ListenAndServe()
		}, func(error) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			if err := server.Shutdown(ctx); err != nil {
				logger.Error(err, "Server failed to shut down gracefully.")
			}
			cancel()
		})
	}
	// Main operator loop.
	{
		ctx, cancel := context.WithCancel(context.Background())
		g.Add(func() error {
			return op.Run(ctx, metrics)
		}, func(error) {
			cancel()
		})
	}
	if err := g.Run(); err != nil {
		logger.Error(err, "exit with error")
		os.Exit(1)
	}
}

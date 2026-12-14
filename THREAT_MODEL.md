# Security Threat Model

`GoogleCloudPlatform/prometheus-engine` provides the Kubernetes operator, manifests, rule evaluator, query proxy, and supporting tools for Google Cloud Managed Service for Prometheus (GMP). This document defines the repository's trust boundaries, security invariants, sensitive data flows, and behaviors that are intentional or out of scope.

## Scope

Production components deployed in Kubernetes clusters:

- `cmd/operator` and `pkg/operator`: Kubernetes operator that watches `monitoring.googleapis.com/v1` Custom Resources and generates collector, rule-evaluator, and managed Alertmanager configs and secrets in `gmp-system`.
- `manifests/` and `charts/`: Static deployment manifests and Helm templates for the operator, collector DaemonSet running the GMP Prometheus image and `config-reloader`, rule-evaluator Deployment, and Alertmanager StatefulSet.
- `cmd/config-reloader`: Sidecar container watching mounted configuration and secret files and issuing `POST /-/reload` over loopback `127.0.0.1` to Prometheus, `rule-evaluator`, or Alertmanager.
- `cmd/rule-evaluator`: Deployment that evaluates Prometheus recording and alerting rules against Google Cloud Monitoring (GCM) and forwards firing alerts to configured Alertmanagers.
- `cmd/frontend`: Optional, user-deployed authorizing HTTP proxy and query UI that attaches Google Cloud `monitoring.read` credentials to PromQL API requests forwarded to GCM and merges rule and alert responses from `rule-evaluator`.
- `cmd/datasource-syncer`: Optional CronJob or CLI that periodically fetches short-lived Google Cloud OAuth2 `monitoring.read` tokens and writes them into configured Grafana Prometheus data sources.

Non-production and offline directories:

- `cmd/gmp-migrate`: Standalone offline CLI that converts Prometheus Operator manifests into GMP YAML manifests.
- `examples/`, `e2e/`, `hack/`, `tools/`, and `ops/gmpctl/`: Reference examples, synthetic test workloads, integration tests, build scripts, and release tooling. None of these run in production clusters.

## Trust Model & Assumptions

### Actors

- **Cluster administrators and `gmp-public` administrators (trusted):** Manage `gmp-system`, `gmp-public`, `OperatorConfig`, cluster-scoped Custom Resources (`ClusterPodMonitoring`, `ClusterNodeMonitoring`, `ClusterRules`, `GlobalRules`), Google Cloud credentials, Alertmanager configuration secrets, CLI flags, and container environment variables.
- **Namespace-scoped tenants (untrusted across namespace boundaries):** May create `PodMonitoring` and `Rules` resources within their own Kubernetes namespaces and run workload pods whose `/metrics` endpoints are scraped.
- **Query clients of `frontend`:** Untrusted until authenticated when Basic Auth or external ingress is configured. Once authenticated in a single-tenant deployment, query clients are trusted.

### Deployment, Auth, and RBAC Boundaries

- **Cluster-internal by default:** Core components (`operator`, `collector`, `rule-evaluator`, `config-reloader`) bind cluster-internal ports only and are not exposed to the public internet. Cluster operators may optionally expose `frontend` behind an Ingress or load balancer.
- **Kubernetes RBAC:** The `gmp-system/operator` ServiceAccount has read-only access to Secrets in `gmp-public` and read/write access only to named Secrets (`collection`, `rules`, `alertmanager`) and ConfigMaps (`collector`, `rule-evaluator`, `rules-generated`) in `gmp-system`. The `gmp-system/collector` ServiceAccount has read-only access to pods, endpoints, services, nodes, `nodes/metrics`, configmaps, and `/metrics`, with no cluster-wide Secret read permissions in the default manifest.
- **Cloud API credentials:** Outbound calls to GCM (`monitoring.googleapis.com`) authenticate via Workload Identity, GCE metadata server default credentials, or an operator-supplied service account JSON key.
- **Optional `frontend` authentication:** When `AUTH_USERNAME` and `AUTH_PASSWORD` are set, `frontend` enforces HTTP Basic Auth via constant-time comparison (`secutil.ConstTimeEqual`) on `/api/*`, `/api/v1/rules`, `/api/v1/alerts`, and `/`.
- **FIPS 140-3 startup enforcement:** Service binaries verify FIPS 140-3 mode at startup via `secutil.CheckFIPS140`.

## Security Boundaries & In-Scope Vulnerabilities

The following classes of defects cross a security boundary and are treated as vulnerabilities:

1. **Cross-namespace secret access in `PodMonitoring`:** Any bypass of CRD CEL validation in `pkg/operator/apis/monitoring/v1/pod_types.go` or scrape config generation in `pkg/operator/apis/monitoring/v1/pod_config.go` that lets a namespace-scoped `PodMonitoring` read a Kubernetes Secret from another namespace.
2. **Tenant isolation bypass and protected-label spoofing:** Any way for a namespaced `PodMonitoring` to overwrite protected labels (`project_id`, `location`, `cluster`, `namespace`, `job`, `instance`, `top_level_controller`, `top_level_controller_type`, `__address__`), or for a namespaced `Rules` resource to bypass PromQL AST scoping in `pkg/operator/apis/monitoring/v1/rules_config.go` and query, alert on, or write metrics for another namespace, cluster, location, or project.
3. **Authentication bypass, path traversal, or credential leakage in `frontend`:** Any route bypass when `AUTH_USERNAME` and `AUTH_PASSWORD` are configured in `cmd/frontend/main.go`, or any path or URL handling flaw in `forward` that escapes the configured GCM project path or sends Google Cloud bearer tokens to an unintended host.
4. **Unauthorized secret access or credential disclosure:** Any bug allowing untrusted Custom Resources to coerce `operator` into reading Secrets outside `gmp-public`, or leaking GCP credentials, OAuth2 tokens, Alertmanager receiver secrets, or Grafana API tokens into logs, Kubernetes Events, or CRD status fields.

## Out of Scope & Intended Behavior

The following behaviors are intentional by design and are not security vulnerabilities:

- **Unauthenticated in-cluster HTTP ports on collector, `rule-evaluator`, `operator`, and `config-reloader`:**
  - The collector DaemonSet in `manifests/operator.yaml` starts Prometheus with `--web.enable-lifecycle` and listens on `:19090` on the pod IP. `--web.enable-lifecycle` is required so `config-reloader` can reload configuration via `http://127.0.0.1:19090/-/reload`, and binding `:19090` is required for kubelet probes and metrics scraping.
  - `rule-evaluator` exposes `/-/reload`, `/api/v1/rules`, `/api/v1/alerts`, `/api/v1/status/*`, and `/metrics` on `:19092` without authentication for `config-reloader`, `frontend`, and monitoring scrapes.
  - `operator` listens on `:18080` for metrics and `:18081` for health probes, and `config-reloader` listens on `:19091` for metrics, without authentication.
  - Preventing a compromised pod inside the same Kubernetes cluster from killing, reloading, or DoS-ing the collector or `rule-evaluator` is outside this threat model. A hostile pod in the same cluster already has trivial ways to kill the collector, such as exposing high-cardinality or oversized scrape targets to OOM-kill it, and Kubernetes restarts the pod automatically. Cluster operators who require pod-to-pod network isolation enforce it with Kubernetes NetworkPolicies.
- **Resource exhaustion or DoS by cluster admins or authenticated callers:**
  - Cluster administrators authoring `OperatorConfig`, `ClusterPodMonitoring`, `ClusterNodeMonitoring`, `ClusterRules`, `GlobalRules`, or passing CLI flags and environment variables are fully trusted.
  - `frontend` is a single-tenant query proxy. Expensive PromQL queries or high request volume from authenticated callers, or from cluster-internal callers when Basic Auth is intentionally omitted, are not security vulnerabilities.
  - Oversized or high-cardinality `/metrics` responses from scraped workloads causing collector OOM or CPU exhaustion are operational concerns mitigated via scrape limits, container memory limits, and VPA, not security vulnerabilities.
- **Deprecated admission webhook flags in `cmd/operator`:**
  - The operator no longer runs validating or mutating admission webhooks; CRD validation runs inside the Kubernetes API server via CEL `XValidation` rules. Deprecated `--webhook-addr` and TLS flags are no-ops kept for upgrade compatibility.
- **Non-production code and offline tools:**
  - `examples/` including `examples/instrumentation/go-synthetic` and `examples/scripts/`, `e2e/`, `hack/`, `tools/`, and `ops/gmpctl/` are not deployed in production clusters.
  - `cmd/gmp-migrate` is a local offline CLI operating solely on user-owned manifest files.

## Attack Surface & Entry Points

| Entry Point                                                                                           | Component        | Input Type     | Trusted?                                    | Validation / Guard                                                                                                                |
|-------------------------------------------------------------------------------------------------------|------------------|----------------|---------------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------|
| `PodMonitoring`, `Rules` CRDs                                                                         | `operator`       | Kubernetes API | No (namespace tenant)                       | CRD OpenAPI schema + CEL `XValidation` in `pkg/operator/apis/monitoring/v1/`; reconciler config generation and PromQL AST scoping |
| `OperatorConfig`, `ClusterPodMonitoring`, `ClusterNodeMonitoring`, `ClusterRules`, `GlobalRules` CRDs | `operator`       | Kubernetes API | Yes (cluster / `gmp-public` admin)          | CRD OpenAPI schema + CEL `XValidation`                                                                                            |
| Secrets in `gmp-public`                                                                               | `operator`       | Kubernetes API | Yes (`gmp-public` admin)                    | Read only from configured `PublicNamespace` and copied into fixed `gmp-system` Secret names                                       |
| Scraped pod `/metrics` responses                                                                      | `collector`      | HTTP client    | No (workload pod)                           | Upstream Prometheus scrape limits (`sampleLimit`, `labelLimit`, body limits)                                                      |
| HTTP `/api/*`, `/api/v1/rules`, `/api/v1/alerts`, `/`                                                 | `frontend`       | HTTP server    | No when exposed; trusted once authenticated | Optional Basic Auth via `authenticate` (`secutil.ConstTimeEqual`); `..` segment rejection in `forward`                            |
| HTTP `/-/reload`, `/api/v1/rules`, `/api/v1/alerts`, `/metrics`                                       | `rule-evaluator` | HTTP server    | Cluster-internal                            | `POST` check on `/-/reload`; unauthenticated in-cluster endpoints by design                                                       |
| CLI flags, env vars, mounted config files                                                             | All binaries     | Process config | Yes (cluster / pod operator)                | Flag validation and `secutil.CheckFIPS140` startup check                                                                          |

## Sensitive Data Flows

| Data Type                                                                         | Source                                                               | Destination                                                                                                    | Protection                                                                                |
|-----------------------------------------------------------------------------------|----------------------------------------------------------------------|----------------------------------------------------------------------------------------------------------------|-------------------------------------------------------------------------------------------|
| GCP collection and query credentials                                              | Secret in `gmp-public`, Workload Identity, or GCE metadata           | Copied to `gmp-system` Secret `collection` or `rules`, mounted read-only into `collector` and `rule-evaluator` | Scoped RBAC on `gmp-public` and `gmp-system`; TLS to GCM API                              |
| Alertmanager config and receiver secrets                                          | Secret in `gmp-public` (`alertmanager`)                              | Copied to `gmp-system` Secret `alertmanager`, mounted read-only into Alertmanager StatefulSet                  | Scoped RBAC; `alertmanagerConfigMarshal` edits YAML without logging redacted secrets      |
| Scrape endpoint credentials (bearer tokens, basic auth, TLS keys, OAuth2 secrets) | User Secrets referenced by `PodMonitoring` or `ClusterPodMonitoring` | Resolved by collector Prometheus via Kubernetes secret provider at scrape time                                 | CEL `XValidation` forbids cross-namespace Secret references on `PodMonitoring`            |
| GCP OAuth2 access tokens and Grafana API tokens                                   | GCE metadata or JSON key file and env/file token                     | Sent to Grafana API by `datasource-syncer` or to GCM API by `frontend`                                         | Short-lived OAuth2 tokens scoped to `monitoring.read`; TLS with optional custom CA / mTLS |

## Security-Critical Code Paths

| Operation                                                    | Location                                                                                                                                                                            | Guard                                                                                                                                                             |
|--------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Copying secrets from `gmp-public` to `gmp-system`            | `pkg/operator/collection.go:ensureCollectorSecrets`, `pkg/operator/operator_config.go:ensureRuleEvaluatorSecrets`, `pkg/operator/operator_config.go:ensureAlertmanagerConfigSecret` | Hardcoded `PublicNamespace` source and `OperatorNamespace` destination; RBAC limits Secret reads to `gmp-public` and writes to fixed Secret names in `gmp-system` |
| Generating scrape configs and relabel rules from tenant CRDs | `pkg/operator/apis/monitoring/v1/pod_config.go:ScrapeConfigs`, `convertRelabelingRule`, `matchesAnyProtectedLabel`                                                                  | CRD CEL rules in `pod_types.go` and protected-label checks block cross-namespace Secret references and protected-label spoofing                                   |
| Scoping tenant PromQL rules to namespace and cluster         | `pkg/operator/apis/monitoring/v1/rules_config.go:RuleGroupsConfig`, `scopeRules`, `setSelector`, `setLabel`                                                                         | Parses PromQL AST and enforces `project_id`, `location`, `cluster`, and `namespace` matchers and output labels                                                    |
| Proxying authenticated requests to GCM                       | `cmd/frontend/main.go:authenticate`, `forward`                                                                                                                                      | Constant-time Basic Auth (`secutil.ConstTimeEqual`) when configured; rejects `..` path segments; fixed upstream host from `--query.target-url`                    |
| Syncing OAuth2 tokens to Grafana data sources                | `cmd/datasource-syncer/main.go:getOAuth2Token`, `buildUpdateDataSourceRequest`                                                                                                      | Operator-supplied flags and Grafana Service Account token; `monitoring.read` scope only                                                                           |

## Reporting Security Issues

If you discover a vulnerability that crosses one of the in-scope boundaries above, report it through Google's Vulnerability Reward Program at [bughunters.google.com](https://bughunters.google.com/) instead of opening a public GitHub issue.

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

const fs = require('fs');
const path = require('path');
const { createRequire } = require('module');

// Load Renovate internal modules from container environment
const renovateRequire = createRequire('/usr/local/renovate/package.json');
const json5 = renovateRequire('json5');
const { applyPackageRules } = renovateRequire('./dist/util/package-rules/index.js');
const { Vulnerabilities } = renovateRequire('./dist/workers/repository/process/vulnerabilities.js');
const { applyVulnerabilityFixFilter } = renovateRequire('./dist/workers/repository/process/lookup/vulnerability.js');
const { classifyRelease } = renovateRequire('./dist/workers/repository/process/lookup/update-type.js');
const { get: getVersioning } = renovateRequire('./dist/modules/versioning/index.js');
const { compile: compileTemplate } = renovateRequire('./dist/util/template/index.js');
const { getConfig: getDefaultConfig } = renovateRequire('./dist/config/defaults.js');
const { resolveConfigPresets } = renovateRequire('./dist/config/presets/index.js');
const { mergeChildConfig } = renovateRequire('./dist/config/utils.js');
const { migrateConfig } = renovateRequire('./dist/config/migration.js');
const { massageConfig } = renovateRequire('./dist/config/massage.js');
const { validateConfig } = renovateRequire('./dist/config/validation.js');
const { flattenUpdates } = renovateRequire('./dist/workers/repository/updates/flatten.js');
const { generateBranchConfig } = renovateRequire('./dist/workers/repository/updates/generate.js');

const configFile = path.resolve(__dirname, '../.github/renovate.json5');
const configRaw = fs.readFileSync(configFile, 'utf8');
const config = json5.parse(configRaw);
let fullConfig = config;

let totalTests = 0;
let passedTests = 0;
let failedTests = 0;

function assert(condition, message) {
  totalTests++;
  if (condition) {
    passedTests++;
    console.log(`  ✓ ${message}`);
  } else {
    failedTests++;
    console.error(`  ✗ FAIL: ${message}`);
  }
}

function hasSchedule(res, expected) {
  return Array.isArray(res.schedule) && res.schedule.length === 1 && res.schedule[0] === expected;
}

function hasAutomergeLabel(res) {
  return Array.isArray(res.addLabels) && res.addLabels.includes('automerge');
}

async function evaluatePackageRules(inputConfig) {
  const stage1 = await applyPackageRules(inputConfig, 'datasource-merge');
  return await applyPackageRules(stage1, 'update-type-merge');
}

async function simulateDep(depName, opts = {}) {
  return await evaluatePackageRules({
    ...fullConfig,
    packageFile: opts.packageFile || 'go.mod',
    manager: opts.manager || 'gomod',
    packageName: depName,
    depName: depName,
    updateType: opts.updateType || 'minor',
    baseBranch: opts.baseBranch || 'main',
    ...opts,
  });
}

async function runTests() {
  console.log('Running Renovate Configuration Regression Test Suite...\n');

  // Validate as a repository config (catches globalOnly options like `force`).
  const { isMigrated, migratedConfig } = migrateConfig(config);
  const validationResult = await validateConfig('repo', massageConfig(migratedConfig));
  assert(
    !isMigrated && validationResult.errors.length === 0 && validationResult.warnings.length === 0,
    `Repository config passes strict repo-mode validation (isMigrated=${isMigrated}, errors=${validationResult.errors.length}, warnings=${validationResult.warnings.length})`
  );

  // Resolve presets and Renovate defaults up front so all suites match production behavior.
  fullConfig = mergeChildConfig(getDefaultConfig(), (await resolveConfigPresets(config)).config);

  async function renderBranches(manager, packageFiles, baseBranch = 'main', extraPackageRules = []) {
    const upgrades = await flattenUpdates(
      {
        ...fullConfig,
        baseBranch,
        hasBaseBranches: true,
        packageRules: [...fullConfig.packageRules, ...extraPackageRules],
      },
      { [manager]: packageFiles }
    );
    const branches = new Map();
    for (const upgrade of upgrades) {
      branches.set(upgrade.branchName, [...(branches.get(upgrade.branchName) || []), upgrade]);
    }
    return [...branches.values()].map((branchUpgrades) => generateBranchConfig(branchUpgrades));
  }

  async function renderBranch(manager, packageFile, deps, baseBranch = 'main', extraPackageRules = []) {
    const branches = await renderBranches(manager, [{ packageFile, deps }], baseBranch, extraPackageRules);
    return branches[0];
  }

  function dockerDep(depName, update, extra = {}) {
    return { depName, packageName: depName, datasource: 'docker', updates: [update], ...extra };
  }

  function goDep(depName, currentValue, newValue, updateType = 'minor', newMajor = 0) {
    return {
      depName,
      packageName: depName,
      datasource: 'go',
      depType: 'require',
      currentValue,
      updates: [{ updateType, newValue, newVersion: newValue, newMajor }],
    };
  }

  const digestUpdate = (short) => ({ updateType: 'digest', newDigest: `sha256:${short}${'0'.repeat(57)}` });

  // Suite 1: Prometheus Special Case
  console.log('Test Suite 1: Prometheus Repositories (GMP fork management)');
  assert(
    Array.isArray(config.ignoreDeps) &&
      config.ignoreDeps.includes('github.com/prometheus/prometheus'),
    'ignoreDeps contains github.com/prometheus/prometheus'
  );
  assert(
    Array.isArray(config.ignoreDeps) &&
      config.ignoreDeps.includes('github.com/GoogleCloudPlatform/prometheus'),
    'ignoreDeps contains github.com/GoogleCloudPlatform/prometheus'
  );

  const promCore = await simulateDep('github.com/prometheus/prometheus', {
    updateType: 'patch',
  });
  assert(
    promCore.automerge !== true && !hasAutomergeLabel(promCore),
    'github.com/prometheus/prometheus patch update is excluded from automerge'
  );

  const gmpProm = await simulateDep('github.com/GoogleCloudPlatform/prometheus', {
    updateType: 'patch',
  });
  assert(
    gmpProm.automerge !== true && !hasAutomergeLabel(gmpProm),
    'github.com/GoogleCloudPlatform/prometheus patch update is excluded from automerge'
  );

  const promClientPatch = await simulateDep('github.com/prometheus/client_golang', {
    updateType: 'patch',
  });
  assert(
    promClientPatch.groupName === 'deps' &&
      promClientPatch.automerge === true &&
      promClientPatch.automergeType === 'pr' &&
      hasAutomergeLabel(promClientPatch),
    'Non-fork Prometheus library patch update automerges in "deps"'
  );

  const promAlertmanagerPatch = await simulateDep('github.com/prometheus/alertmanager', {
    updateType: 'patch',
  });
  assert(
    promAlertmanagerPatch.groupName === 'deps' &&
      promAlertmanagerPatch.automerge === true &&
      hasAutomergeLabel(promAlertmanagerPatch),
    'Non-fork github.com/prometheus/alertmanager patch update automerges in "deps"'
  );

  for (const updateType of ['minor', 'major']) {
    const promCommon = await simulateDep('github.com/prometheus/common', {
      updateType,
    });
    assert(
      promCommon.groupName === 'prometheus-libs' &&
        promCommon.groupSlug === 'prometheus-libs' &&
        promCommon.automerge === false &&
        !hasAutomergeLabel(promCommon),
      `Non-fork Prometheus library ${updateType} update stays manual in "prometheus-libs"`
    );
  }

  // Suite 2: Container Image Lanes (base-images, gmp-images, docker-3p)
  console.log('\nTest Suite 2: Container Image Lanes & Versioning');
  const firstPartyBaseImages = [
    ['google-go.pkg.dev/golang', 'dockerfile', 'cmd/operator/Dockerfile'],
    ['gke.gcr.io/gke-distroless/libc', 'dockerfile', 'cmd/operator/Dockerfile'],
    ['gke.gcr.io/gke-distroless/static', 'dockerfile', 'cmd/operator/Dockerfile'],
    ['gke.gcr.io/gke-distroless/bash', 'custom.regex', 'charts/values.global.yaml'],
    ['gke.gcr.io/debian-base', 'dockerfile', 'Dockerfile'],
    ['gcr.io/distroless/static-debian12', 'dockerfile', 'cmd/operator/Dockerfile'],
    ['us-central1-docker.pkg.dev/serverless-runtimes/google-24-full/runtimes/nodejs24', 'dockerfile', 'cmd/frontend/Dockerfile'],
  ];
  for (const [img, manager, packageFile] of firstPartyBaseImages) {
    // Lookup phase (no updateType yet) must bypass cooldown, schedule, and concurrency limits.
    const lookupRes = await applyPackageRules({
      ...fullConfig,
      packageFile,
      manager,
      packageName: img,
      depName: img,
      baseBranch: 'main',
    });
    assert(
      lookupRes.minimumReleaseAge === null &&
        hasSchedule(lookupRes, 'at any time') &&
        lookupRes.prHourlyLimit === 0 &&
        lookupRes.prConcurrentLimit === 0,
      `1P base image ${img} (${manager}) runs at any time with no release age or PR limits at lookup`
    );

    for (const updateType of ['patch', 'digest']) {
      const res = await simulateDep(img, {
        manager,
        packageFile,
        updateType,
      });
      assert(
        res.enabled !== false &&
          res.groupName === 'base-images' &&
          res.groupSlug === 'base-images' &&
          res.automerge === true &&
          res.automergeType === 'pr' &&
          hasAutomergeLabel(res),
        `1P base image ${img} (${manager}, ${updateType}) automerges in "base-images"`
      );
    }
  }

  // Go builder image minor/major bumps on main stay manual for go.mod / GOTOOLCHAIN parity.
  for (const updateType of ['minor', 'major']) {
    const goBuilderManual = await simulateDep('google-go.pkg.dev/golang', {
      manager: 'dockerfile',
      packageFile: 'cmd/operator/Dockerfile',
      updateType,
    });
    assert(
      goBuilderManual.enabled !== false &&
        goBuilderManual.groupName === 'golang-minor' &&
        goBuilderManual.groupSlug === 'golang-minor' &&
        goBuilderManual.automerge === false &&
        !hasAutomergeLabel(goBuilderManual),
      `google-go.pkg.dev/golang ${updateType} on main stays manual in "golang-minor" without automerge label`
    );
  }

  // Non-Go 1P base image minor/major stays in base-images-minor without poisoning base-images.
  const distrolessMinor = await simulateDep('gcr.io/distroless/static-debian12', {
    manager: 'dockerfile',
    packageFile: 'cmd/operator/Dockerfile',
    updateType: 'minor',
  });
  assert(
    distrolessMinor.groupName === 'base-images-minor' &&
      distrolessMinor.automerge === false &&
      !hasAutomergeLabel(distrolessMinor),
    'Non-Go 1P base image minor update stays manual in "base-images-minor"'
  );

  // 3P Docker images retain weekend schedule and 7-day cooldown; non-major automerges in docker-3p, major is manual.
  const thirdPartyImages = [
    'varnish',
    'docker',
    'debian',
    'docker.io/node',
    'quay.io/prometheus/alertmanager',
    'gcr.io/other-project/app',
    'us-central1-docker.pkg.dev/other-project/repo/app',
  ];
  for (const img of thirdPartyImages) {
    for (const manager of ['dockerfile', 'custom.regex']) {
      const packageFile = manager === 'dockerfile' ? 'Dockerfile' : 'manifests/operator.yaml';
      for (const updateType of ['minor', 'patch', 'digest']) {
        const res = await simulateDep(img, {
          manager,
          packageFile,
          updateType,
        });
        assert(
          res.enabled !== false &&
            res.groupName === 'docker-3p' &&
            res.groupSlug === 'docker-3p' &&
            res.automerge === true &&
            res.automergeType === 'pr' &&
            hasAutomergeLabel(res) &&
            res.minimumReleaseAge === '7 days' &&
            hasSchedule(res, 'every weekend'),
          `3P image ${img} (${manager}, ${updateType}) automerges in "docker-3p" with weekend schedule and 7d cooldown`
        );
      }

      const majorRes = await simulateDep(img, {
        manager,
        packageFile,
        updateType: 'major',
      });
      assert(
        majorRes.groupName === 'docker-3p-major' &&
          majorRes.automerge === false &&
          !hasAutomergeLabel(majorRes),
        `3P image ${img} (${manager}, major) stays manual in "docker-3p-major"`
      );
    }
  }

  // GitHub Actions updates
  const actionsUpdate = await simulateDep('actions/checkout', {
    manager: 'github-actions',
    packageFile: '.github/workflows/presubmit.yml',
    updateType: 'patch',
  });
  assert(
    actionsUpdate.groupName === 'github-actions' && actionsUpdate.groupSlug === 'github-actions',
    'GitHub Actions update is grouped under "github-actions"'
  );
  assert(
    actionsUpdate.automerge === false && !hasAutomergeLabel(actionsUpdate),
    'GitHub Actions update disables automerge and omits automerge label'
  );

  // GMP component images (Lane 1: gmp-images)
  const selfImages = [
    'gke.gcr.io/prometheus-engine/frontend',
    'gke-release/prometheus-engine/config-reloader',
    'gcr.io/gke-release/prometheus-engine/rule-evaluator',
  ];
  for (const img of selfImages) {
    for (const manager of ['dockerfile', 'custom.regex']) {
      const packageFile = manager === 'dockerfile' ? 'Dockerfile' : 'charts/values.global.yaml';

      const lookupRes = await applyPackageRules({
        ...fullConfig,
        packageFile,
        manager,
        packageName: img,
        depName: img,
        baseBranch: 'main',
      });
      assert(
        typeof lookupRes.versioning === 'string' &&
          lookupRes.versioning.startsWith('regex:') &&
          lookupRes.minimumReleaseAge === null &&
          hasSchedule(lookupRes, 'at any time') &&
          lookupRes.prHourlyLimit === 0 &&
          lookupRes.prConcurrentLimit === 0,
        `GMP component image ${img} (${manager}) configures regex versioning and fast-lane lookup`
      );

      for (const blockedType of ['major', 'minor']) {
        const blockedRes = await simulateDep(img, {
          manager,
          packageFile,
          updateType: blockedType,
        });
        assert(
          blockedRes.enabled === false,
          `GMP component image ${img} (${manager}) disables ${blockedType} updates`
        );
      }

      for (const allowedType of ['patch', 'digest']) {
        const allowedRes = await simulateDep(img, {
          manager,
          packageFile,
          updateType: allowedType,
        });
        assert(
          allowedRes.enabled !== false &&
            allowedRes.groupName === 'gmp-images' &&
            allowedRes.groupSlug === 'gmp-images' &&
            allowedRes.automerge === true &&
            hasAutomergeLabel(allowedRes),
          `GMP component image ${img} (${manager}, ${allowedType}) automerges in "gmp-images"`
        );
      }
    }
  }

  // Verify prometheus-engine regex versioning classifies patch, build (-gmp.N), and revision (-gke.N) updates as 'patch'
  const engineLookup = await applyPackageRules({
    ...fullConfig,
    packageFile: 'charts/values.global.yaml',
    manager: 'custom.regex',
    packageName: 'gke.gcr.io/prometheus-engine/operator',
    depName: 'gke.gcr.io/prometheus-engine/operator',
    baseBranch: 'main',
  });
  const engineVersioning = getVersioning(engineLookup.versioning);
  const patchBuildRevisionPairs = [
    ['v0.17.2-gke.0', 'v0.17.2-gke.2', 'revision bump (-gke.0 -> -gke.2)'],
    ['v0.17.2-gke.2', 'v0.17.3-gke.0', 'patch bump across -gke.N suffixes'],
    ['v0.27.0-gmp.4-gke.4', 'v0.27.0-gmp.5-gke.0', 'build bump (-gmp.4 -> -gmp.5)'],
    ['v0.27.0-gmp.5-gke.0', 'v0.27.0-gmp.5-gke.1', 'revision bump on -gmp.M-gke.N tag'],
    ['v2.53.5-gmp.1-gke.2', 'v2.53.5-gmp.2-gke.0', 'Prometheus build bump (-gmp.1 -> -gmp.2)'],
  ];
  for (const [fromVer, toVer, desc] of patchBuildRevisionPairs) {
    assert(
      engineVersioning.isValid(fromVer) &&
        engineVersioning.isValid(toVer) &&
        engineVersioning.isCompatible(toVer, fromVer) &&
        engineVersioning.isGreaterThan(toVer, fromVer) &&
        classifyRelease(engineVersioning, fromVer, toVer) === 'patch',
      `Engine versioning classifies ${fromVer} -> ${toVer} (${desc}) as compatible 'patch'`
    );
  }
  assert(
    classifyRelease(engineVersioning, 'v0.17.3-gke.0', 'v0.18.1-gke.0') === 'minor',
    'Engine versioning classifies v0.17.3-gke.0 -> v0.18.1-gke.0 as "minor"'
  );
  assert(
    classifyRelease(engineVersioning, 'v2.53.5-gmp.2-gke.0', 'v3.13.0-gmp.1-gke.0') === 'major',
    'Engine versioning classifies v2.53.5-gmp.2-gke.0 -> v3.13.0-gmp.1-gke.0 as "major"'
  );

  // Verify gke-distroless regex versioning parses date-based tags as patch updates and ignores arch/non-release tags
  const expectedDistrolessVersioning = 'regex:^gke_distroless_(?<patch>\\d+)\\.(?<build>\\d+)_p(?<revision>\\d+)$';
  const distrolessTargets = [
    ['gke.gcr.io/gke-distroless/libc', 'dockerfile', 'examples/instrumentation/go-synthetic/Dockerfile'],
    ['gke.gcr.io/gke-distroless/libc', 'dockerfile', 'cmd/operator/Dockerfile'],
    ['gke.gcr.io/gke-distroless/bash', 'custom.regex', 'charts/values.global.yaml'],
  ];
  for (const [img, manager, packageFile] of distrolessTargets) {
    const lookupRes = await applyPackageRules({
      ...fullConfig,
      packageFile,
      manager,
      packageName: img,
      depName: img,
      baseBranch: 'main',
    });
    assert(
      lookupRes.versioning === expectedDistrolessVersioning,
      `gke-distroless image ${img} (${manager}, ${packageFile}) configures expected regex versioning`
    );

    for (const branch of ['main', 'release/0.20', 'release/0.19', 'release/0.18', 'release/0.17', 'release/0.15']) {
      for (const updateType of ['patch', 'digest']) {
        const updateRes = await simulateDep(img, {
          manager,
          packageFile,
          baseBranch: branch,
          updateType,
        });
        assert(
          updateRes.enabled !== false &&
            updateRes.groupName === 'base-images' &&
            updateRes.automerge === true &&
            hasAutomergeLabel(updateRes) &&
            updateRes.minimumReleaseAge === null &&
            hasSchedule(updateRes, 'at any time') &&
            updateRes.prConcurrentLimit === 0,
          `gke-distroless image ${img} (${manager}, ${branch}, ${updateType}) automerges immediately under "base-images"`
        );
      }
    }
  }

  const distrolessLookup = await applyPackageRules({
    ...fullConfig,
    packageFile: 'examples/instrumentation/go-synthetic/Dockerfile',
    manager: 'dockerfile',
    packageName: 'gke.gcr.io/gke-distroless/libc',
    depName: 'gke.gcr.io/gke-distroless/libc',
    baseBranch: 'main',
  });
  const distrolessVersioning = getVersioning(distrolessLookup.versioning);

  const distrolessPairs = [
    ['gke_distroless_20260928.00_p0', 'gke_distroless_20261115.00_p0', 'date bump'],
    ['gke_distroless_20261115.00_p0', 'gke_distroless_20261115.01_p0', 'build bump'],
    ['gke_distroless_20261115.00_p0', 'gke_distroless_20261115.00_p1', 'revision bump'],
    ['gke_distroless_20261115.00_p5', 'gke_distroless_20261115.01_p0', 'build outranks revision'],
    ['gke_distroless_20261115.00_p2', 'gke_distroless_20261115.00_p10', 'numeric revision ordering'],
  ];
  for (const [fromVer, toVer, desc] of distrolessPairs) {
    assert(
      distrolessVersioning.isValid(fromVer) &&
        distrolessVersioning.isValid(toVer) &&
        distrolessVersioning.isCompatible(toVer, fromVer) &&
        distrolessVersioning.isGreaterThan(toVer, fromVer) &&
        classifyRelease(distrolessVersioning, fromVer, toVer) === 'patch',
      `gke-distroless versioning classifies ${fromVer} -> ${toVer} (${desc}) as compatible 'patch'`
    );
  }
  const rejectedDistrolessTags = [
    'gke_distroless_20261115.00_p0-linux-amd64',
    'gke_distroless_20261115.00_p0-linux-arm64',
    'latest',
    'update-available-fe4f650',
  ];
  for (const tag of rejectedDistrolessTags) {
    assert(
      !distrolessVersioning.isValid(tag),
      `gke-distroless versioning ignores non-release tag "${tag}"`
    );
  }

  // Verify prometheus-engine image commit headers fit .conform.yaml limits (header <= 120, description <= 120).
  const dockerDefaultTopic = '{{{depName}}} Docker tag';
  const engineTopicImages = [
    ['gke.gcr.io/prometheus-engine/datasource-syncer', 'datasource-syncer image'],
    ['gke.gcr.io/prometheus-engine/alertmanager', 'alertmanager image'],
    ['gke-release/prometheus-engine/config-reloader', 'config-reloader image'],
    ['gcr.io/gke-release/prometheus-engine/rule-evaluator', 'rule-evaluator image'],
  ];
  const longestEngineTag = 'v2.45.3-gmp.11-gke.10';
  for (const [img, expectedTopic] of engineTopicImages) {
    for (const manager of ['dockerfile', 'custom.regex']) {
      const res = await simulateDep(img, {
        manager,
        packageFile: manager === 'dockerfile' ? 'Dockerfile' : 'charts/values.global.yaml',
        updateType: 'patch',
        datasource: 'docker',
        commitMessageTopic: dockerDefaultTopic,
      });
      const topic = compileTemplate(res.commitMessageTopic, { depName: img });
      assert(
        topic === expectedTopic,
        `Engine image ${img} (${manager}) renders commit topic "${expectedTopic}" (got "${topic}")`
      );
      const description = `update ${topic} to ${longestEngineTag}`;
      const header = `${config.semanticCommitType}(${config.semanticCommitScope}): ${description}`;
      assert(
        header.length <= 120 && description.length <= 120,
        `Engine image ${img} (${manager}) commit header fits conform limits (${header.length}/120, ${description.length}/120)`
      );
    }
  }
  const thirdPartyTopic = await simulateDep('quay.io/prometheus/alertmanager', {
    manager: 'custom.regex',
    packageFile: 'manifests/operator.yaml',
    updateType: 'patch',
    datasource: 'docker',
    commitMessageTopic: dockerDefaultTopic,
  });
  assert(
    compileTemplate(thirdPartyTopic.commitMessageTopic, { depName: 'quay.io/prometheus/alertmanager' }) === 'alertmanager image',
    '3P image quay.io/prometheus/alertmanager renders the short "alertmanager image" commit topic'
  );

  // Suite 3: OpenTelemetry Synchronization & Automerge
  console.log('\nTest Suite 3: OpenTelemetry Module Synchronization');
  const otelModules = [
    'go.opentelemetry.io/otel',
    'go.opentelemetry.io/otel/sdk',
    'go.opentelemetry.io/otel/trace',
    'go.opentelemetry.io/otel/metric',
    'go.opentelemetry.io/otel/exporters/otlp/otlptrace',
    'go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc',
    'go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp',
  ];
  for (const mod of otelModules) {
    for (const updateType of ['minor', 'patch', 'digest']) {
      const res = await simulateDep(mod, { updateType });
      assert(
        res.groupName === 'opentelemetry' &&
          res.groupSlug === 'opentelemetry' &&
          res.automerge === true &&
          res.automergeType === 'pr' &&
          hasAutomergeLabel(res),
        `${mod} (${updateType}) automerges in lockstep group "opentelemetry"`
      );
    }
    const majorRes = await simulateDep(mod, { updateType: 'major' });
    assert(
      majorRes.groupName === 'opentelemetry-major' &&
        majorRes.automerge === false &&
        !hasAutomergeLabel(majorRes),
      `${mod} (major) stays manual in "opentelemetry-major"`
    );
  }

  // Suite 4: Kubernetes Dependencies (Split Patch Automerge vs Manual Minor/Major)
  console.log('\nTest Suite 4: Kubernetes Dependencies');
  const k8sModules = [
    'k8s.io/client-go',
    'k8s.io/api',
    'k8s.io/apimachinery',
    'sigs.k8s.io/controller-runtime',
  ];
  for (const mod of k8sModules) {
    for (const updateType of ['patch', 'digest']) {
      const res = await simulateDep(mod, { updateType });
      assert(
        res.groupName === 'k8s-deps-patch' &&
          res.groupSlug === 'k8s-deps-patch' &&
          res.automerge === true &&
          res.automergeType === 'pr' &&
          hasAutomergeLabel(res),
        `${mod} (${updateType}) automerges in "k8s-deps-patch"`
      );
    }
    for (const updateType of ['minor', 'major']) {
      const res = await simulateDep(mod, { updateType });
      assert(
        res.groupName === 'k8s-deps' &&
          res.groupSlug === 'k8s-deps' &&
          res.automerge === false &&
          !hasAutomergeLabel(res) &&
          (!res.reviewers || res.reviewers.length === 0),
        `${mod} (${updateType}) stays manual in "k8s-deps"`
      );
    }
  }

  // Suite 5: General Go Dependencies & 0.x Exceptions
  console.log('\nTest Suite 5: General Go Dependencies & 0.x Exceptions');
  for (const updateType of ['minor', 'patch', 'digest']) {
    const generalRes = await simulateDep('github.com/stretchr/testify', {
      updateType,
    });
    assert(
      generalRes.groupName === 'deps' &&
        generalRes.groupSlug === 'deps' &&
        generalRes.automerge === true &&
        generalRes.automergeType === 'pr' &&
        hasAutomergeLabel(generalRes) &&
        generalRes.minimumReleaseAge === '7 days' &&
        hasSchedule(generalRes, 'every weekend'),
      `General Go dependency ${updateType} automerges in "deps" with weekend schedule and 7d cooldown`
    );
  }

  const generalMajor = await simulateDep('github.com/stretchr/testify', {
    updateType: 'major',
  });
  assert(
    generalMajor.groupName === 'deps-major' &&
      generalMajor.automerge === false &&
      !hasAutomergeLabel(generalMajor),
    'General Go major update stays manual in "deps-major"'
  );

  for (const zeroXMod of [
    'github.com/thanos-io/thanos',
    'github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring',
  ]) {
    const patchRes = await simulateDep(zeroXMod, { updateType: 'patch' });
    assert(
      patchRes.groupName === 'deps' && patchRes.automerge === true && hasAutomergeLabel(patchRes),
      `${zeroXMod} patch update automerges in "deps"`
    );
    const minorRes = await simulateDep(zeroXMod, { updateType: 'minor' });
    assert(
      minorRes.groupName === 'deps-0x-minor' &&
        minorRes.automerge === false &&
        !hasAutomergeLabel(minorRes),
      `${zeroXMod} minor update stays manual in "deps-0x-minor"`
    );
    const majorRes = await simulateDep(zeroXMod, { updateType: 'major' });
    assert(
      majorRes.groupName === 'deps-major' &&
        majorRes.automerge === false &&
        !hasAutomergeLabel(majorRes),
      `${zeroXMod} major update stays manual in "deps-major"`
    );
  }

  assert(
    config.commitMessageTopic === '{{depName}}',
    'commitMessageTopic uses {{depName}}'
  );

  // Suite 6: Auxiliary Go Modules
  console.log('\nTest Suite 6: Auxiliary Go Modules');
  for (const [dep, packageFile] of [
    ['github.com/golangci/golangci-lint', 'tools/go.mod'],
    ['github.com/spf13/cobra', 'ops/gmpctl/go.mod'],
    ['github.com/stretchr/testify', 'examples/scripts/go.mod'],
  ]) {
    for (const updateType of ['minor', 'patch', 'digest']) {
      const res = await simulateDep(dep, { packageFile, updateType });
      assert(
        res.groupName === 'auxiliary-modules' &&
          res.groupSlug === 'auxiliary-modules' &&
          res.automerge === true &&
          res.automergeType === 'pr' &&
          hasAutomergeLabel(res) &&
          res.minimumReleaseAge === '7 days',
        `${dep} (${updateType}) in ${packageFile} automerges in "auxiliary-modules" with 7d cooldown`
      );
    }
    const majorRes = await simulateDep(dep, { packageFile, updateType: 'major' });
    assert(
      majorRes.groupName === 'auxiliary-modules-major' &&
        majorRes.automerge === false &&
        !hasAutomergeLabel(majorRes),
      `${dep} (major) in ${packageFile} stays manual in "auxiliary-modules-major"`
    );
  }

  const codeGenTool = await simulateDep('sigs.k8s.io/controller-tools', {
    packageFile: 'tools/go.mod',
    updateType: 'patch',
  });
  assert(
    codeGenTool.enabled === false,
    'Code generators in tools/go.mod remain disabled for routine updates'
  );

  // Suite 7: Maintenance Release Branch Policies
  console.log('\nTest Suite 7: Release Branch Policies (release/*)');
  const sampleReleaseBranches = [
    'release/0.15',
    'release/0.19',
    'release/0.20',
    'release/1.0',
  ];

  for (const relBranch of sampleReleaseBranches) {
    const relRootMinor = await simulateDep('github.com/google/go-cmp', {
      baseBranch: relBranch,
      updateType: 'minor',
    });
    assert(
      relRootMinor.enabled === false && relRootMinor.rebaseWhen === 'behind-base-branch',
      `Non-security minor update for root go.mod is disabled and sets rebaseWhen='behind-base-branch' on ${relBranch}`
    );

    const relRootPatch = await simulateDep('github.com/google/go-cmp', {
      baseBranch: relBranch,
      updateType: 'patch',
    });
    assert(
      relRootPatch.enabled === false,
      `Non-security patch update for root go.mod is disabled on ${relBranch}`
    );

    const relToolsRoutine = await simulateDep('oras.land/oras-go/v2', {
      packageFile: 'tools/go.mod',
      baseBranch: relBranch,
      updateType: 'minor',
    });
    assert(
      relToolsRoutine.enabled === false,
      `Routine updates for auxiliary modules are disabled on ${relBranch}`
    );

    // 1P base images on release branches
    const relGoPatch = await simulateDep('google-go.pkg.dev/golang', {
      manager: 'dockerfile',
      packageFile: 'cmd/operator/Dockerfile',
      baseBranch: relBranch,
      updateType: 'patch',
    });
    assert(
      relGoPatch.enabled !== false &&
        relGoPatch.groupName === 'base-images' &&
        relGoPatch.automerge === true &&
        hasAutomergeLabel(relGoPatch) &&
        hasSchedule(relGoPatch, 'at any time') &&
        relGoPatch.minimumReleaseAge === null &&
        relGoPatch.prConcurrentLimit === 0 &&
        relGoPatch.rebaseWhen === 'behind-base-branch',
      `google-go.pkg.dev/golang patch automerges immediately under "base-images" with behind-base-branch rebase on ${relBranch}`
    );

    const relGoMinor = await simulateDep('google-go.pkg.dev/golang', {
      manager: 'dockerfile',
      packageFile: 'cmd/operator/Dockerfile',
      baseBranch: relBranch,
      updateType: 'minor',
    });
    assert(
      relGoMinor.enabled === false,
      `google-go.pkg.dev/golang minor updates are disabled on ${relBranch}`
    );

    // 3P Docker updates on release branches
    const relDocker3pPatch = await simulateDep('varnish', {
      manager: 'dockerfile',
      packageFile: 'Dockerfile',
      baseBranch: relBranch,
      updateType: 'patch',
    });
    assert(
      relDocker3pPatch.enabled !== false &&
        relDocker3pPatch.groupName === 'docker-3p' &&
        relDocker3pPatch.automerge === true &&
        relDocker3pPatch.rebaseWhen === 'behind-base-branch',
      `3P Dockerfile patch updates automerge under "docker-3p" on ${relBranch}`
    );

    const relDocker3pMinor = await simulateDep('varnish', {
      manager: 'dockerfile',
      packageFile: 'Dockerfile',
      baseBranch: relBranch,
      updateType: 'minor',
    });
    assert(
      relDocker3pMinor.enabled === false,
      `3P Dockerfile minor updates are disabled on ${relBranch}`
    );

    // GitHub Actions updates on release branches: keep patch/digest enabled (manual), disable major/minor
    const relActionsPatch = await simulateDep('actions/checkout', {
      manager: 'github-actions',
      packageFile: '.github/workflows/presubmit.yml',
      baseBranch: relBranch,
      updateType: 'patch',
    });
    assert(
      relActionsPatch.enabled !== false &&
        relActionsPatch.groupName === 'github-actions' &&
        relActionsPatch.automerge === false &&
        !hasAutomergeLabel(relActionsPatch) &&
        relActionsPatch.rebaseWhen === 'behind-base-branch',
      `GitHub Actions patch updates remain enabled (manual) on ${relBranch}`
    );

    const relActionsMinor = await simulateDep('actions/checkout', {
      manager: 'github-actions',
      packageFile: '.github/workflows/presubmit.yml',
      baseBranch: relBranch,
      updateType: 'minor',
    });
    assert(
      relActionsMinor.enabled === false,
      `GitHub Actions minor updates are disabled on ${relBranch}`
    );
  }

  // Suite 8: Indirect Go Module Dependencies
  console.log('\nTest Suite 8: Indirect Go Module Dependencies');
  const hasInvalidVulnUpdateType = (config.packageRules || []).some(
    (r) => Array.isArray(r.matchUpdateTypes) && r.matchUpdateTypes.includes('vulnerability')
  );
  assert(
    !hasInvalidVulnUpdateType,
    'packageRules do not use invalid matchUpdateTypes: ["vulnerability"]'
  );

  for (const updateType of ['patch', 'minor']) {
    const indirectRes = await simulateDep('go.mongodb.org/mongo-driver', {
      manager: 'gomod',
      packageFile: 'go.mod',
      depType: 'indirect',
      updateType,
    });
    assert(
      indirectRes.enabled === false,
      `Indirect Go module routine ${updateType} updates are disabled`
    );
  }

  // Suite 9: Repository, Rate Limits, Rebase & Base Branch Configuration
  console.log('\nTest Suite 9: Repository Configuration, Rate Limits & Base Branch Patterns');
  assert(
    Array.isArray(config.ignorePaths) && config.ignorePaths.includes('**/vendor/**'),
    'ignorePaths excludes vendor directory from package scanning'
  );
  assert(
    config.osvVulnerabilityAlerts === true,
    'osvVulnerabilityAlerts is enabled for cross-branch vulnerability tracking'
  );
  assert(
    config.prHourlyLimit === 0 && config.prConcurrentLimit === 25,
    'Top-level rate limits set prHourlyLimit: 0 and prConcurrentLimit: 25'
  );
  assert(
    config.rebaseWhen === 'auto',
    'Top-level rebaseWhen is "auto"'
  );

  function matchesBaseBranch(branchName) {
    return (config.baseBranchPatterns || []).some((pattern) => {
      if (pattern === branchName) return true;
      if (typeof pattern === 'string' && pattern.startsWith('/') && pattern.endsWith('/')) {
        return new RegExp(pattern.slice(1, -1)).test(branchName);
      }
      return false;
    });
  }

  const testReleaseBranches = [
    'release/0.14',
    'release/0.25',
    'release/1.0',
    'release/2026.01',
    'release/v2.0',
  ];
  for (const b of testReleaseBranches) {
    assert(
      matchesBaseBranch(b),
      `baseBranchPatterns dynamically matches release branch format ${b}`
    );
  }

  const testNonReleaseBranches = [
    'archive/0.13',
    'archive/0.16',
    'feature/test',
    'hotfix/123',
    'pr/456',
  ];
  for (const b of testNonReleaseBranches) {
    assert(
      !matchesBaseBranch(b),
      `baseBranchPatterns rejects non-release branch ${b}`
    );
  }

  // Suite 10: Custom Managers for Chart & Manifest Images
  console.log('\nTest Suite 10: Custom Managers for Chart & Manifest Images');
  assert(
    Array.isArray(config.customManagers) && config.customManagers.length > 0,
    'customManagers is configured'
  );

  if (Array.isArray(config.customManagers) && config.customManagers.length > 0) {
    const { extractPackageFile } = renovateRequire('./dist/modules/manager/custom/regex/index.js');
    const { matchRegexOrGlob } = renovateRequire('./dist/util/string-match.js');
    const customManager = config.customManagers[0];

    assert(
      Array.isArray(customManager.managerFilePatterns) &&
        customManager.managerFilePatterns.length > 0 &&
        customManager.fileMatch === undefined,
      'customManager uses managerFilePatterns instead of deprecated fileMatch'
    );

    const expectedMatchedFiles = [
      'charts/values.global.yaml',
      'manifests/operator.yaml',
      'cmd/datasource-syncer/datasource-syncer.yaml',
    ];
    for (const file of expectedMatchedFiles) {
      const matched = customManager.managerFilePatterns.some((pattern) =>
        matchRegexOrGlob(file, pattern)
      );
      assert(matched, `managerFilePatterns matches ${file}`);
    }

    const expectedUnmatchedFiles = [
      'charts/Chart.yaml',
      'README.md',
      'examples/inject-gmp-sidecar.sh',
    ];
    for (const file of expectedUnmatchedFiles) {
      const matched = customManager.managerFilePatterns.some((pattern) =>
        matchRegexOrGlob(file, pattern)
      );
      assert(!matched, `managerFilePatterns does not match ${file}`);
    }

    const chartContent = fs.readFileSync(path.resolve(__dirname, '../charts/values.global.yaml'), 'utf8');
    const chartRes = extractPackageFile(chartContent, 'charts/values.global.yaml', customManager);

    assert(
      chartRes && Array.isArray(chartRes.deps) && chartRes.deps.length === 7,
      'customManager extracts all 7 images from charts/values.global.yaml'
    );

    const expectedImages = [
      'gke.gcr.io/gke-distroless/bash',
      'gke.gcr.io/prometheus-engine/alertmanager',
      'gke.gcr.io/prometheus-engine/prometheus',
      'gke.gcr.io/prometheus-engine/config-reloader',
      'gke.gcr.io/prometheus-engine/operator',
      'gke.gcr.io/prometheus-engine/rule-evaluator',
      'gke.gcr.io/prometheus-engine/datasource-syncer',
    ];

    const extractedChartNames = (chartRes?.deps || []).map((d) => d.depName);
    for (const img of expectedImages) {
      assert(
        extractedChartNames.includes(img),
        `customManager extracts ${img} from charts/values.global.yaml`
      );
    }

    const manifestContent = fs.readFileSync(path.resolve(__dirname, '../manifests/operator.yaml'), 'utf8');
    const manifestRes = extractPackageFile(manifestContent, 'manifests/operator.yaml', customManager);
    assert(
      manifestRes && Array.isArray(manifestRes.deps) && manifestRes.deps.length > 0,
      'customManager extracts matching images from manifests/operator.yaml'
    );

    const singleQuotedChart = "image: 'gke.gcr.io/gke-distroless/bash'\n    tag: 'gke_distroless_20260815.00_p0'";
    const singleQuotedChartRes = extractPackageFile(singleQuotedChart, 'charts/values.global.yaml', customManager);
    assert(
      singleQuotedChartRes &&
        singleQuotedChartRes.deps.length === 1 &&
        singleQuotedChartRes.deps[0].currentValue === 'gke_distroless_20260815.00_p0' &&
        !singleQuotedChartRes.deps[0].currentValue.endsWith("'"),
      'customManager does not include trailing single quote in currentValue for chart format'
    );

    const unquotedChart = 'image: gke.gcr.io/gke-distroless/bash\n    tag: gke_distroless_20260815.00_p0';
    const unquotedChartRes = extractPackageFile(unquotedChart, 'charts/values.global.yaml', customManager);
    assert(
      unquotedChartRes &&
        unquotedChartRes.deps.length === 1 &&
        unquotedChartRes.deps[0].currentValue === 'gke_distroless_20260815.00_p0',
      'customManager extracts unquoted tag from chart format'
    );

    const singleQuotedManifest = "image: 'gke.gcr.io/gke-distroless/bash:gke_distroless_20260815.00_p0'";
    const singleQuotedManifestRes = extractPackageFile(singleQuotedManifest, 'manifests/operator.yaml', customManager);
    assert(
      singleQuotedManifestRes &&
        singleQuotedManifestRes.deps.length === 1 &&
        singleQuotedManifestRes.deps[0].currentValue === 'gke_distroless_20260815.00_p0' &&
        !singleQuotedManifestRes.deps[0].currentValue.endsWith("'"),
      'customManager does not include trailing single quote in currentValue for manifest format'
    );

    const genericManifest = "image: 'quay.io/prometheus/alertmanager:v0.28.0'";
    const genericManifestRes = extractPackageFile(genericManifest, 'manifests/operator.yaml', customManager);
    assert(
      genericManifestRes &&
        genericManifestRes.deps.length === 1 &&
        genericManifestRes.deps[0].depName === 'quay.io/prometheus/alertmanager' &&
        genericManifestRes.deps[0].currentValue === 'v0.28.0',
      'customManager extracts generic registry image from manifest format'
    );
  }

  // Suite 11: End-to-End Vulnerability Alert Engine Integration
  // IMPORTANT: Always pass fullConfig.vulnerabilityAlerts (merged with Renovate's getDefaultConfig()) so defaults
  // such as groupName: null are exercised identically to production.
  console.log('\nTest Suite 11: End-to-End Vulnerability Alert Engine Integration');
  const vulnHelper = new Vulnerabilities();
  const semverVersioning = getVersioning('semver');

  function makeGoVulnRule(id, packageName, depVersion, fixedVersion, depType) {
    return vulnHelper.vulnerabilityToPackageRules({
      vulnerability: { id, severity: [{ type: 'CVSS_V3', score: '9.8' }] },
      affected: {},
      packageName,
      ...(depType ? { depType } : {}),
      depVersion,
      fixedVersion,
      datasource: 'go',
      packageFileConfig: {
        vulnerabilityAlerts: fullConfig.vulnerabilityAlerts,
      },
    });
  }

  // 11.1: Root go.mod vulnerability alert (GO-2026-7051 on golang.org/x/net) on release/0.19 and main
  const xNetVulnRule = makeGoVulnRule('GO-2026-7051', 'golang.org/x/net', 'v0.63.0', '>= 0.64.0');
  assert(
    xNetVulnRule && xNetVulnRule.isVulnerabilityAlert === true && xNetVulnRule.force?.enabled === true,
    'vulnerabilityToPackageRules generates package rule with isVulnerabilityAlert and force: { enabled: true }'
  );

  for (const branch of ['main', 'release/0.19', 'release/0.15']) {
    const xNetApplied = await evaluatePackageRules({
      ...fullConfig,
      depName: 'golang.org/x/net',
      packageName: 'golang.org/x/net',
      currentValue: 'v0.63.0',
      manager: 'gomod',
      packageFile: 'go.mod',
      baseBranch: branch,
      updateType: 'minor',
      datasource: 'go',
      packageRules: [...fullConfig.packageRules, xNetVulnRule],
    });
    assert(
      xNetApplied.enabled === true &&
        xNetApplied.automerge === true &&
        xNetApplied.automergeType === 'pr' &&
        hasAutomergeLabel(xNetApplied) &&
        xNetApplied.vulnerabilityFixStrategy === 'lowest' &&
        xNetApplied.minimumReleaseAge === null &&
        xNetApplied.prHourlyLimit === 0 &&
        xNetApplied.prConcurrentLimit === 0 &&
        hasSchedule(xNetApplied, 'at any time'),
      `Root go.mod vulnerability alert on ${branch} is enabled, automerged, and immediate`
    );
    if (branch.startsWith('release/')) {
      assert(
        xNetApplied.rebaseWhen === 'behind-base-branch',
        `Root go.mod vulnerability alert on ${branch} keeps rebaseWhen='behind-base-branch'`
      );
    }
  }

  // 11.2: Auxiliary module vulnerability alert stays isolated from root go.mod vulnerability alert
  const auxVulnRule = makeGoVulnRule('GHSA-test-aux', 'oras.land/oras-go/v2', 'v2.3.0', '>= 2.5.0');
  const auxVulnRel = await evaluatePackageRules({
    ...fullConfig,
    depName: 'oras.land/oras-go/v2',
    packageName: 'oras.land/oras-go/v2',
    currentValue: 'v2.3.0',
    manager: 'gomod',
    packageFile: 'tools/go.mod',
    baseBranch: 'release/0.19',
    updateType: 'minor',
    datasource: 'go',
    packageRules: [...fullConfig.packageRules, auxVulnRule],
  });
  assert(
    auxVulnRel.enabled === true &&
      auxVulnRel.automerge === true &&
      hasAutomergeLabel(auxVulnRel) &&
      auxVulnRel.vulnerabilityFixStrategy === 'lowest',
    'Auxiliary module vulnerability alert on release/0.19 is enabled, automerged, and uses "lowest"'
  );

  const auxCandidateReleases = [{ version: '2.5.0' }, { version: '2.6.0' }];
  const auxFixFilterRes = applyVulnerabilityFixFilter(auxVulnRel, {}, semverVersioning, auxCandidateReleases);
  assert(
    auxFixFilterRes.shrinkedViaVulnerability === true &&
      auxFixFilterRes.releases.length === 1 &&
      auxFixFilterRes.releases[0].version === '2.5.0',
    'applyVulnerabilityFixFilter selects the lowest fixed version (2.5.0) for auxiliary module vulnerability'
  );

  // Verify root go.mod and tools/go.mod CVEs render into separate per-dependency vulnerability branches
  const isolatedVulnBranches = await renderBranches(
    'gomod',
    [
      { packageFile: 'go.mod', deps: [goDep('golang.org/x/net', 'v0.63.0', 'v0.64.0')] },
      { packageFile: 'tools/go.mod', deps: [goDep('oras.land/oras-go/v2', 'v2.3.0', 'v2.5.0', 'minor', 2)] },
    ],
    'release/0.19',
    [xNetVulnRule, auxVulnRule]
  );
  const xNetBranch = isolatedVulnBranches.find((b) => b.branchName === 'renovate/go-golang.org-x-net-vulnerability');
  const auxVulnBranch = isolatedVulnBranches.find((b) => b.branchName === 'renovate/go-oras.land-oras-go-v2-vulnerability');
  assert(
    isolatedVulnBranches.length === 2 &&
      xNetBranch &&
      xNetBranch.groupName === undefined &&
      xNetBranch.automerge === true &&
      xNetBranch.addLabels.includes('automerge') &&
      xNetBranch.commitMessage.split('\n')[0] === 'chore(deps): update module x/net to v0.64.0 [security]' &&
      auxVulnBranch &&
      auxVulnBranch.groupName === undefined &&
      auxVulnBranch.automerge === true &&
      auxVulnBranch.addLabels.includes('automerge') &&
      auxVulnBranch.commitMessage.split('\n')[0] === 'chore(deps): update module oras-go/v2 to v2.5.0 [security]',
    'Root go.mod and tools/go.mod vulnerability alerts open separate automerged PRs with default vulnerability branch names'
  );

  // 11.3: Indirect dependency vulnerability alert overrides enabled: false
  const indirectVulnRule = makeGoVulnRule(
    'GHSA-test-indirect',
    'go.mongodb.org/mongo-driver',
    'v1.11.0',
    '>= 1.11.8',
    'indirect'
  );
  const indirectVulnApplied = await evaluatePackageRules({
    ...fullConfig,
    depName: 'go.mongodb.org/mongo-driver',
    packageName: 'go.mongodb.org/mongo-driver',
    depType: 'indirect',
    currentValue: 'v1.11.0',
    manager: 'gomod',
    packageFile: 'go.mod',
    baseBranch: 'release/0.19',
    updateType: 'patch',
    datasource: 'go',
    packageRules: [...fullConfig.packageRules, indirectVulnRule],
  });
  assert(
    indirectVulnApplied.enabled === true &&
      indirectVulnApplied.automerge === true &&
      hasAutomergeLabel(indirectVulnApplied),
    'Indirect dependency vulnerability alert overrides enabled: false and automerges individually'
  );

  // 11.4: OpenTelemetry vulnerability alerts stay grouped in lockstep under "otel-security"
  const otelSdkVuln = makeGoVulnRule('GO-2026-otel-1', 'go.opentelemetry.io/otel/sdk', 'v1.39.0', '>= 1.40.0');
  const otelTraceVuln = makeGoVulnRule('GO-2026-otel-2', 'go.opentelemetry.io/otel/trace', 'v1.39.0', '>= 1.40.0');
  const otelVulnBranches = await renderBranches(
    'gomod',
    [
      {
        packageFile: 'go.mod',
        deps: [
          goDep('go.opentelemetry.io/otel/sdk', 'v1.39.0', 'v1.40.0', 'minor', 1),
          goDep('go.opentelemetry.io/otel/trace', 'v1.39.0', 'v1.40.0', 'minor', 1),
        ],
      },
    ],
    'release/0.19',
    [otelSdkVuln, otelTraceVuln]
  );
  assert(
    otelVulnBranches.length === 1 &&
      otelVulnBranches[0].branchName === 'renovate/otel-security' &&
      otelVulnBranches[0].groupName === 'otel-security' &&
      otelVulnBranches[0].upgrades.length === 2 &&
      otelVulnBranches[0].automerge === true &&
      otelVulnBranches[0].addLabels.includes('automerge') &&
      otelVulnBranches[0].commitMessage.split('\n')[0] === 'chore(deps): update otel-security to v1.40.0 [security]',
    'OpenTelemetry vulnerability alerts group together into one automerged "otel-security" PR on release/0.19'
  );

  // 11.5: Root Kubernetes vulnerability alerts stay grouped under "k8s-security", while tools/go.mod stays isolated
  const k8sClientVuln = makeGoVulnRule('GO-2026-k8s-1', 'k8s.io/client-go', 'v0.33.0', '>= 0.33.1');
  const k8sApiVuln = makeGoVulnRule('GO-2026-k8s-2', 'k8s.io/api', 'v0.33.0', '>= 0.33.1');
  const k8sToolsVuln = makeGoVulnRule('GO-2026-k8s-3', 'k8s.io/code-generator', 'v0.33.0', '>= 0.33.1');
  const k8sVulnBranches = await renderBranches(
    'gomod',
    [
      {
        packageFile: 'go.mod',
        deps: [
          goDep('k8s.io/client-go', 'v0.33.0', 'v0.33.1', 'patch', 0),
          goDep('k8s.io/api', 'v0.33.0', 'v0.33.1', 'patch', 0),
        ],
      },
      {
        packageFile: 'tools/go.mod',
        deps: [goDep('k8s.io/code-generator', 'v0.33.0', 'v0.33.1', 'patch', 0)],
      },
    ],
    'release/0.19',
    [k8sClientVuln, k8sApiVuln, k8sToolsVuln]
  );
  const k8sSecBranch = k8sVulnBranches.find((b) => b.branchName === 'renovate/k8s-security');
  const k8sToolsBranch = k8sVulnBranches.find((b) => b.branchName === 'renovate/go-k8s.io-code-generator-vulnerability');
  assert(
    k8sVulnBranches.length === 2 &&
      k8sSecBranch &&
      k8sSecBranch.groupName === 'k8s-security' &&
      k8sSecBranch.upgrades.length === 2 &&
      k8sSecBranch.automerge === true &&
      k8sSecBranch.addLabels.includes('automerge'),
    'Root go.mod Kubernetes vulnerability alerts group together into one automerged "k8s-security" PR'
  );
  assert(
    k8sToolsBranch &&
      k8sToolsBranch.groupName === undefined &&
      k8sToolsBranch.upgrades.length === 1 &&
      k8sToolsBranch.automerge === true,
    'tools/go.mod Kubernetes vulnerability alert stays isolated from root "k8s-security" PR'
  );

  // 11.6: GitHub Actions vulnerability alert isolation (must stay in github-actions and never automerge)
  const ghaVulnRule = {
    matchDatasources: ['github-tags'],
    matchPackageNames: ['github/codeql-action'],
    matchCurrentVersion: '!/^v4\\.38\\.3$/',
    vulnerabilityFixVersion: 'v4.38.3',
    vulnerabilitySeverity: 'HIGH',
    isVulnerabilityAlert: true,
    force: { ...fullConfig.vulnerabilityAlerts },
  };
  const ghaVulnBranches = await renderBranches(
    'github-actions',
    [
      {
        packageFile: '.github/workflows/govulncheck.yml',
        deps: [
          {
            depName: 'github/codeql-action',
            packageName: 'github/codeql-action',
            datasource: 'github-tags',
            currentValue: 'v4.38.0',
            updates: [{ updateType: 'patch', newValue: 'v4.38.3', newVersion: 'v4.38.3', newMajor: 4 }],
          },
        ],
      },
    ],
    'main',
    [ghaVulnRule]
  );
  assert(
    ghaVulnBranches.length === 1 &&
      ghaVulnBranches[0].branchName === 'renovate/github-actions' &&
      ghaVulnBranches[0].commitMessage.split('\n')[0].startsWith('ci(deps): ') &&
      ghaVulnBranches[0].automerge === false &&
      !ghaVulnBranches[0].addLabels.includes('automerge'),
    'GitHub Actions vulnerability alert stays in "github-actions" branch with "ci" commit type and automerge disabled'
  );

  // Suite 12: End-to-End Commit Message & PR Title Rendering
  console.log('\nTest Suite 12: End-to-End Commit Message & PR Title Rendering');
  const commitCases = [
    {
      desc: 'Long Artifact Registry image digest on release branch (PR #2431)',
      manager: 'dockerfile',
      packageFile: 'cmd/frontend/Dockerfile',
      baseBranch: 'release/0.19',
      deps: [dockerDep(
        'us-central1-docker.pkg.dev/serverless-runtimes/google-24-full/runtimes/nodejs24',
        digestUpdate('b154243'),
        { currentDigest: `sha256:${'a'.repeat(64)}` }
      )],
      expectedHeader: 'chore(deps): update nodejs24 image to b154243',
      expectedPrTitle: 'chore(deps): update nodejs24 image to b154243 (release/0.19)',
    },
    {
      desc: 'Pinned image tag digest',
      manager: 'dockerfile',
      packageFile: 'cmd/operator/Dockerfile',
      deps: [dockerDep('gcr.io/distroless/static-debian12', digestUpdate('c0ffee1'), {
        currentValue: 'nonroot',
        currentDigest: `sha256:${'a'.repeat(64)}`,
      })],
      expectedHeader: 'chore(deps): update static-debian12 image to c0ffee1',
    },
    {
      desc: 'Chart image with long tag',
      manager: 'custom.regex',
      packageFile: 'charts/values.global.yaml',
      deps: [dockerDep('gke.gcr.io/gke-distroless/bash', {
        updateType: 'patch',
        newValue: 'gke_distroless_20260915.00_p0',
        newVersion: 'gke_distroless_20260915.00_p0',
      }, { currentValue: 'gke_distroless_20260815.00_p0' })],
      expectedHeader: 'chore(deps): update bash image to gke_distroless_20260915.00_p0',
    },
    {
      desc: 'Dockerfile gke-distroless/libc tag and digest bump',
      manager: 'dockerfile',
      packageFile: 'examples/instrumentation/go-synthetic/Dockerfile',
      deps: [dockerDep('gke.gcr.io/gke-distroless/libc', {
        updateType: 'patch',
        newValue: 'gke_distroless_20261115.00_p0',
        newVersion: 'gke_distroless_20261115.00_p0',
        newDigest: `sha256:${'b'.repeat(64)}`,
      }, {
        currentValue: 'gke_distroless_20260928.00_p0',
        currentDigest: `sha256:${'a'.repeat(64)}`,
      })],
      expectedHeader: 'chore(deps): update libc image to gke_distroless_20261115.00_p0',
    },
    {
      desc: 'Prometheus-engine image with longest -gmp.N-gke.N tag',
      manager: 'custom.regex',
      packageFile: 'charts/values.global.yaml',
      deps: [dockerDep('gke.gcr.io/prometheus-engine/datasource-syncer', {
        updateType: 'patch',
        newValue: 'v2.45.3-gmp.11-gke.10',
        newVersion: 'v2.45.3-gmp.11-gke.10',
      }, { currentValue: 'v2.45.3-gmp.11-gke.9' })],
      expectedHeader: 'chore(deps): update datasource-syncer image to v2.45.3-gmp.11-gke.10',
    },
    {
      desc: 'Long nested Go module path',
      manager: 'gomod',
      packageFile: 'go.mod',
      deps: [goDep('github.com/GoogleCloudPlatform/opentelemetry-operations-go/exporter/metric', 'v0.54.0', 'v0.55.0')],
      expectedHeader: 'fix(deps): update module exporter/metric to v0.55.0',
    },
    {
      desc: 'Short Go module path is kept as is',
      manager: 'gomod',
      packageFile: 'go.mod',
      deps: [goDep('google.golang.org/api', 'v0.302.0', 'v0.303.0')],
      expectedHeader: 'fix(deps): update module google.golang.org/api to v0.303.0',
    },
    {
      desc: 'Go module with major version suffix keeps the suffix',
      manager: 'gomod',
      packageFile: 'ops/gmpctl/go.mod',
      deps: [goDep('github.com/mikefarah/yq/v4', 'v4.44.0', 'v4.45.0')],
      expectedHeader: 'fix(deps): update module yq/v4 to v4.45.0',
    },
    {
      desc: 'Multi-update base-images group uses the group name',
      manager: 'dockerfile',
      packageFile: 'cmd/operator/Dockerfile',
      deps: [
        dockerDep('gcr.io/distroless/static-debian12', digestUpdate('c0ffee1'), { currentDigest: `sha256:${'a'.repeat(64)}` }),
        dockerDep('google-go.pkg.dev/golang', { updateType: 'patch', newValue: '1.25.3', newVersion: '1.25.3' }, { currentValue: '1.25.2' }),
      ],
      expectedHeader: 'chore(deps): update base-images',
    },
  ];
  for (const c of commitCases) {
    const branch = await renderBranch(c.manager, c.packageFile, c.deps, c.baseBranch);
    const header = branch.commitMessage.split('\n')[0];
    const description = header.replace(/^[^:]+:\s*/, '');
    assert(
      header.length <= 120 && description.length <= 120,
      `${c.desc}: commit header fits conform limits (${header.length}/120, ${description.length}/120): "${header}"`
    );
    assert(
      header === c.expectedHeader,
      `${c.desc}: commit header is "${c.expectedHeader}" (got "${header}")`
    );
    if (c.expectedPrTitle) {
      assert(
        branch.prTitle === c.expectedPrTitle,
        `${c.desc}: PR title is "${c.expectedPrTitle}" (got "${branch.prTitle}")`
      );
    }
  }

  // Suite 13: 1P Google Go Modules & Group-Poisoning Prevention
  console.log('\nTest Suite 13: 1P Google Go Modules & Zero Group Poisoning');
  const googleModuleCases = [
    ['google.golang.org/api', 'go.mod', 'minor'],
    ['google.golang.org/api', 'examples/scripts/go.mod', 'minor'],
    ['google.golang.org/grpc', 'go.mod', 'patch'],
    ['google.golang.org/protobuf', 'go.mod', 'minor'],
    ['google.golang.org/genproto/googleapis/api', 'examples/scripts/go.mod', 'digest'],
    ['cloud.google.com/go/monitoring', 'go.mod', 'minor'],
    ['cloud.google.com/go/compute/metadata', 'go.mod', 'patch'],
    ['golang.org/x/net', 'go.mod', 'minor'],
    ['golang.org/x/mod', 'go.mod', 'minor'],
    ['golang.org/x/oauth2', 'examples/scripts/go.mod', 'minor'],
    ['github.com/googleapis/gax-go/v2', 'go.mod', 'minor'],
    ['github.com/google/go-cmp', 'go.mod', 'minor'],
    ['github.com/google/go-containerregistry', 'ops/gmpctl/go.mod', 'minor'],
    ['github.com/GoogleCloudPlatform/opentelemetry-operations-go/exporter/metric', 'go.mod', 'minor'],
  ];
  for (const [dep, packageFile, updateType] of googleModuleCases) {
    const res = await simulateDep(dep, { packageFile, updateType });
    assert(
      res.enabled !== false &&
        res.groupName === 'google-go-modules' &&
        res.groupSlug === 'google-go-modules' &&
        res.automerge === true &&
        res.automergeType === 'pr' &&
        hasAutomergeLabel(res) &&
        hasSchedule(res, 'at any time') &&
        res.minimumReleaseAge === '1 day' &&
        res.prHourlyLimit === 0 &&
        res.prConcurrentLimit === 0,
      `${dep} ${updateType} in ${packageFile} automerges in "google-go-modules" at any time with 1-day cooldown`
    );
  }

  const googleMajor = await simulateDep('cloud.google.com/go/monitoring', { updateType: 'major' });
  assert(
    googleMajor.groupName === 'deps-major' &&
      googleMajor.automerge === false &&
      !hasAutomergeLabel(googleMajor),
    '1P Google Go module major update stays manual in "deps-major"'
  );

  const googleIndirect = await simulateDep('google.golang.org/api', { depType: 'indirect' });
  assert(
    googleIndirect.enabled === false,
    'Indirect 1P Google Go module updates remain disabled'
  );

  const googleRelease = await simulateDep('google.golang.org/api', { baseBranch: 'release/0.19' });
  assert(
    googleRelease.enabled === false && googleRelease.groupName !== 'google-go-modules',
    'Routine 1P Google Go module updates remain disabled on release branches'
  );

  // Branch-level verification: no manual update ever shares a group with automergeable updates.
  const crossModuleBranches = await renderBranches('gomod', [
    { packageFile: 'go.mod', deps: [goDep('google.golang.org/api', 'v0.300.0', 'v0.304.0')] },
    { packageFile: 'examples/scripts/go.mod', deps: [goDep('google.golang.org/api', 'v0.303.0', 'v0.304.0')] },
    {
      packageFile: 'ops/gmpctl/go.mod',
      deps: [
        goDep('github.com/spf13/cobra', 'v1.9.1', 'v1.10.0', 'minor', 1),
        goDep('github.com/urfave/cli/v2', 'v2.27.0', 'v3.0.0', 'major', 3),
      ],
    },
  ]);
  const googleBranch = crossModuleBranches.find((b) => b.branchName.endsWith('google-go-modules'));
  const auxBranch = crossModuleBranches.find((b) => b.branchName.endsWith('auxiliary-modules'));
  const auxMajorBranch = crossModuleBranches.find((b) => b.branchName.endsWith('auxiliary-modules-major'));
  assert(
    googleBranch &&
      googleBranch.upgrades.length === 2 &&
      googleBranch.automerge === true &&
      googleBranch.addLabels.includes('automerge'),
    '1P Google Go module updates across root and auxiliary modules share one automerge PR'
  );
  assert(
    auxBranch &&
      auxBranch.upgrades.length === 1 &&
      auxBranch.automerge === true &&
      auxBranch.addLabels.includes('automerge'),
    'Non-major 3P auxiliary module update automerges in "auxiliary-modules" without being poisoned by major bumps'
  );
  assert(
    auxMajorBranch &&
      auxMajorBranch.upgrades.length === 1 &&
      auxMajorBranch.automerge === false &&
      !auxMajorBranch.addLabels.includes('automerge'),
    'Major 3P auxiliary module update stays isolated and manual in "auxiliary-modules-major"'
  );

  // Root go.mod group-poisoning test: deps + deps-0x-minor + prometheus-libs + deps-major + k8s split
  function findBranchBySlug(branches, slug) {
    return branches.find((b) => b.branchName.endsWith(`/${slug}`) || b.branchName.endsWith(`-${slug}`));
  }

  const rootMixedBranches = await renderBranches('gomod', [
    {
      packageFile: 'go.mod',
      deps: [
        goDep('github.com/stretchr/testify', 'v1.10.0', 'v1.11.0', 'minor', 1),
        goDep('github.com/prometheus/alertmanager', 'v0.35.0', 'v0.35.1', 'patch', 0),
        goDep('github.com/thanos-io/thanos', 'v0.40.0', 'v0.41.0', 'minor', 0),
        goDep('github.com/prometheus/common', 'v0.65.0', 'v0.66.0', 'minor', 0),
        goDep('github.com/foo/bar', 'v1.2.0', 'v2.0.0', 'major', 2),
        goDep('k8s.io/client-go', 'v0.33.1', 'v0.33.2', 'patch', 0),
        goDep('k8s.io/api', 'v0.33.1', 'v0.34.0', 'minor', 0),
      ],
    },
  ]);
  const rootDepsBranch = findBranchBySlug(rootMixedBranches, 'deps');
  const root0xMinorBranch = findBranchBySlug(rootMixedBranches, 'deps-0x-minor');
  const rootPromLibsBranch = findBranchBySlug(rootMixedBranches, 'prometheus-libs');
  const rootMajorBranch = findBranchBySlug(rootMixedBranches, 'deps-major');
  const rootK8sPatchBranch = findBranchBySlug(rootMixedBranches, 'k8s-deps-patch');
  const rootK8sMinorBranch = findBranchBySlug(rootMixedBranches, 'k8s-deps');
  assert(
    rootDepsBranch &&
      rootDepsBranch.upgrades.length === 2 &&
      rootDepsBranch.automerge === true &&
      rootDepsBranch.addLabels.includes('automerge'),
    'Root "deps" automerges testify minor + alertmanager patch without poisoning'
  );
  assert(
    root0xMinorBranch &&
      root0xMinorBranch.upgrades.length === 1 &&
      root0xMinorBranch.automerge === false &&
      !root0xMinorBranch.addLabels.includes('automerge'),
    'Thanos 0.x minor stays isolated and manual in "deps-0x-minor"'
  );
  assert(
    rootPromLibsBranch &&
      rootPromLibsBranch.upgrades.length === 1 &&
      rootPromLibsBranch.automerge === false &&
      !rootPromLibsBranch.addLabels.includes('automerge'),
    'Prometheus common minor stays isolated and manual in "prometheus-libs"'
  );
  assert(
    rootMajorBranch &&
      rootMajorBranch.upgrades.length === 1 &&
      rootMajorBranch.automerge === false &&
      !rootMajorBranch.addLabels.includes('automerge'),
    'Root major bump stays isolated and manual in "deps-major"'
  );
  assert(
    rootK8sPatchBranch &&
      rootK8sPatchBranch.upgrades.length === 1 &&
      rootK8sPatchBranch.automerge === true &&
      rootK8sPatchBranch.addLabels.includes('automerge'),
    'k8s patch automerges in "k8s-deps-patch" even alongside a k8s minor update'
  );
  assert(
    rootK8sMinorBranch &&
      rootK8sMinorBranch.upgrades.length === 1 &&
      rootK8sMinorBranch.automerge === false &&
      !rootK8sMinorBranch.addLabels.includes('automerge'),
    'k8s minor stays isolated and manual in "k8s-deps"'
  );

  // Docker lane separation test: base-images + golang-minor + gmp-images + docker-3p
  const dockerMixedBranches = await renderBranches('dockerfile', [
    {
      packageFile: 'cmd/operator/Dockerfile',
      deps: [
        dockerDep('google-go.pkg.dev/golang', { updateType: 'patch', newValue: '1.27.5', newVersion: '1.27.5' }, { currentValue: '1.27.4' }),
        dockerDep('google-go.pkg.dev/golang', { updateType: 'minor', newValue: '1.28.0', newVersion: '1.28.0' }, { currentValue: '1.27.4' }),
        dockerDep('gke.gcr.io/gke-distroless/libc', { updateType: 'patch', newValue: 'gke_distroless_20261124.00_p0', newVersion: 'gke_distroless_20261124.00_p0' }, { currentValue: 'gke_distroless_20261101.00_p0' }),
        dockerDep('gke.gcr.io/prometheus-engine/operator', { updateType: 'patch', newValue: 'v0.19.1-gke.1', newVersion: 'v0.19.1-gke.1' }, { currentValue: 'v0.19.1-gke.0' }),
        dockerDep('varnish', { updateType: 'patch', newValue: '7.6.1', newVersion: '7.6.1' }, { currentValue: '7.6.0' }),
      ],
    },
  ]);
  const dockerBaseBranch = findBranchBySlug(dockerMixedBranches, 'base-images');
  const dockerGolangMinorBranch = findBranchBySlug(dockerMixedBranches, 'golang-minor');
  const dockerGmpBranch = findBranchBySlug(dockerMixedBranches, 'gmp-images');
  const docker3pBranch = findBranchBySlug(dockerMixedBranches, 'docker-3p');
  assert(
    dockerBaseBranch &&
      dockerBaseBranch.upgrades.length === 2 &&
      dockerBaseBranch.automerge === true &&
      dockerBaseBranch.addLabels.includes('automerge'),
    'golang patch and gke-distroless patch group and automerge in "base-images"'
  );
  assert(
    dockerGolangMinorBranch &&
      dockerGolangMinorBranch.upgrades.length === 1 &&
      dockerGolangMinorBranch.automerge === false &&
      !dockerGolangMinorBranch.addLabels.includes('automerge'),
    'golang minor stays isolated and manual in "golang-minor" without poisoning "base-images"'
  );
  assert(
    dockerGmpBranch &&
      dockerGmpBranch.upgrades.length === 1 &&
      dockerGmpBranch.automerge === true &&
      dockerGmpBranch.addLabels.includes('automerge'),
    'prometheus-engine patch automerges in "gmp-images" independently of "base-images"'
  );
  assert(
    docker3pBranch &&
      docker3pBranch.upgrades.length === 1 &&
      docker3pBranch.automerge === true &&
      docker3pBranch.addLabels.includes('automerge'),
    '3P Docker patch automerges in "docker-3p" independently of 1P lanes'
  );

  console.log(`\n========================================`);
  console.log(`Total: ${totalTests} | Passed: ${passedTests} | Failed: ${failedTests}`);
  console.log(`========================================\n`);

  if (failedTests > 0) {
    process.exit(1);
  }
}

runTests().catch((err) => {
  console.error('Unexpected error running tests:', err);
  process.exit(1);
});

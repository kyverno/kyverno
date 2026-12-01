# Developer Instructions

This document covers basic needs to work with Kyverno codebase.

It contains instructions to build, run, and test Kyverno.

- [Open project in devcontainer](#open-project-in-devcontainer-recommended)
- [Tools](#tools)
- [Pre-commit checks](#pre-commit-checks)
- [Kubernetes CI matrix](#kubernetes-ci-matrix)
- [Building local binaries](#building-local-binaries)
  - [Building kyvernopre locally](#building-kyvernopre-locally)
  - [Building kyverno locally](#building-kyverno-locally)
  - [Building cli locally](#building-cli-locally)
- [Building local images](#building-local-images)
  - [Building local images with ko](#building-local-images-with-ko)
- [Pushing images](#pushing-images)
  - [Images tagging strategy](#images-tagging-strategy)
  - [Pushing images with ko](#pushing-images-with-ko)
- [Deploying a local build](#deploying-a-local-build)
  - [Create a local cluster](#create-a-local-cluster)
  - [Build and load local images](#build-and-load-local-images)
  - [Deploy with helm](#deploy-with-helm)
- [Running conformance tests](#running-conformance-tests)
  - [Run a suite locally](#run-a-suite-locally)
  - [Troubleshoot a failed run](#troubleshoot-a-failed-run)
- [Code generation](#code-generation)
  - [Generating kubernetes API client](#generating-kubernetes-api-client)
  - [Generating API deep copy functions](#generating-api-deep-copy-functions)
  - [Generating CRD definitions](#generating-crd-definitions)
  - [Generating API docs](#generating-api-docs)
  - [Generating helm charts CRDs](#generating-helm-charts-crds)
  - [Generating helm charts docs](#generating-helm-charts-docs)
- [Debugging local code](#debugging-local-code)
- [Profiling](#profiling)
- [API Design](#api-design)
- [Controllers Design](#controllers-design)
- [Logging](#logging)
- [Feature Flags](#feature-flags)
- [Reports Design](#reports-design)
- [Troubleshooting](#troubleshooting)
- [Selecting Issues](#selecting-issues)
- [Release Instructions](#release-instructions)

## Open project in devcontainer (recommended)

- Clone the project to your local machine.
- Make sure that you have the Visual Studio Code editor installed on your system.

- **For windows:** Make sure that you have WSL (Ubuntu preferred) and Docker installed on your system and on WSL too (docker.sock (UNIX socket) file is necessary to enable the devcontainer to communicate with docker running in host machine).

- **For linux/mac os :** only docker is required

- Open the project in Visual Studio Code, once the project is opened, hit F1 and type WSL, now click on "Reopen in WSL".

- If you haven't already done so, install the **Dev Containers** extension in Visual Studio Code.

- Once the extension is installed, you should see a green icon in the bottom left corner of the window.

- After you have installed the Dev Containers extension, it should automatically detect the .devcontainer folder inside the project opened in WSL, and should suggest you to open the project in container.

- If it doesn't suggest you, then press <kbd>Ctrl</kbd> + <kbd>Shift</kbd> + <kbd>p</kbd> and search "reopen in container" and click on it.

- If everything goes well, the project should be opened in your devcontainer.

- Then follow the steps as mentioned below to configure the project.

## Tools

Building and/or testing Kyverno requires additional tooling.

We use `make` to simplify installing the tools we use.

Tools will be installed in the `.tools` folder when possible, this allows keeping installed tools local to the Kyverno repository.
The `.tools` folder is ignored by `git` and binaries should not be committed.

> **Note**: If you don't install tools, they will be downloaded/installed as necessary when running `make` targets.

You can manually install tools by running:

```console
make install-tools
```

To remove installed tools, run:

```console
make clean-tools
```

## Pre-commit checks

To run fast local checks on only the Go files and packages you changed (typically finishing in a few seconds), run:

```console
make precommit
```

`make precommit` inspects the working-tree state of Go files and packages touched on your branch or working tree relative to `upstream/main` or `origin/main` (override with `PRECOMMIT_BASE=<ref>`, or disable the module check with `PRECOMMIT_MOD_TIDY=0`):

- `gofmt -l` and `goimports -l` on changed Go files
- `go vet` on directly changed Go packages (reverse dependents are intentionally left to `make vet` / `make test-unit` / CI so single-package checks finish in seconds)
- `go mod tidy -diff` on `go.mod` / `go.sum`

To also run `golangci-lint` (`--new-from-rev`) on the directly changed Go packages, set `PRECOMMIT_LINT=1`:

```console
make precommit PRECOMMIT_LINT=1
```

### Optional Git `pre-commit` hook

You can wire `make precommit` into a local Git `pre-commit` hook (`PRECOMMIT_HOOK=1` scopes checks to staged index changes and rejects unstaged edits on staged Go/module files so the checked snapshot matches the commit):

```sh
cat <<'EOF' > .git/hooks/pre-commit
#!/usr/bin/env bash
exec make precommit PRECOMMIT_HOOK=1
EOF
chmod +x .git/hooks/pre-commit
```

## Kubernetes CI matrix

The reusable workflow [`.github/workflows/kubernetes-matrix.yaml`](.github/workflows/kubernetes-matrix.yaml)
is the source of truth for the Kubernetes conformance matrix in both `kyverno/kyverno`
and `kyverno/policies`. It exports JSON version arrays, a version-to-image map, and
the compatible kind version without checking out the caller's repository.

Use the latest **published kind node image** for each supported minor (currently
1.34 through 1.37), pinned by digest from the
[kind release notes](https://github.com/kubernetes-sigs/kind/releases).
Kubernetes patch releases can precede their kind images: do not update a version
until its node image exists. Testing a newer patch before then requires building
and publishing a custom node image; a Kubernetes release tag alone is insufficient.

Update the workflow's `NODES` data and `KIND_VERSION` together when appropriate.
The beta/stable MutatingAdmissionPolicy subsets preserve API-specific coverage;
the smoke subset runs version-independent tests on the newest supported version.
The 1.33-only alpha MutatingAdmissionPolicy jobs are no longer in the supported matrix.
Keep release-branch matrices independent of changes to main.

Kyverno calls the workflow using a relative path, so matrix changes are tested in
the same revision. Policies pins the external workflow to a full commit SHA;
after publishing a matrix update, update that pin (Dependabot also tracks GitHub
Actions references). Roll out the shared workflow before its policies consumer.
Do not resolve latest versions dynamically during a test run.

## Building local binaries

The Kyverno repository contains code for three different binaries:

- [`kyvernopre`](#building-kyvernopre-locally):
  Binary to update/cleanup existing resources in clusters. This is typically run as an init container before the Kyverno controller starts.
- [`kyverno`](#building-kyverno-locally):
  The Kyverno controller binary.
- [`cli`](#building-cli-locally):
  The Kyverno command line interface.

> **Note**: You can build all binaries at once by running `make build-all`.

### Building kyvernopre locally

To build `kyvernopre` binary on your local system, run:

```console
make build-kyverno-init
```

The binary should be created at `./cmd/kyverno-init/kyvernopre`.

### Building kyverno locally

To build `kyverno` binary on your local system, run:

```console
make build-kyverno
```

The binary should be created at `./cmd/kyverno/kyverno`.

### Building cli locally

To build `cli` binary on your local system, run:

```console
make build-cli
```

The binary should be created at `./cmd/cli/kubectl-kyverno/kubectl-kyverno`.

## Building local images

In the same spirit as [building local binaries](#building-local-binaries), you can build local docker images instead of local binaries.

`ko` is used to build images, please refer to [Building local images with ko](#building-local-images-with-ko).

### Image tags

Building images uses repository tags. To fetch repository tags into your fork, run the following commands:

```sh
git remote add upstream  https://github.com/kyverno/kyverno
git fetch upstream --tags
```

### Building local images with ko

When building local images with ko you can't specify the registry used to create the image names. It will always be `ko.local`.

> **Note**: You can build all local images at once by running `make ko-build-all`.

#### Building kyvernopre image locally

To build `kyvernopre` image on your local system, run:

```console
make ko-build-kyverno-init
```

The resulting image should be available locally, named `ko.local/github.com/kyverno/kyverno/cmd/initcontainer`.

#### Building kyverno image locally

To build `kyverno` image on your local system, run:

```console
make ko-build-kyverno
```

The resulting image should be available locally, named `ko.local/github.com/kyverno/kyverno/cmd/kyverno`.

#### Building cli image locally

To build `cli` image on your local system, run:

```console
make ko-build-cli
```

The resulting image should be available locally, named `ko.local/github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno`.

## Pushing images

Pushing images is very similar to [building local images](#building-local-images), except that built images will be published on a remote image registry.

`ko` is used to build and publish images, please refer to [Pushing images with ko](#pushing-images-with-ko).

When pushing images, you can specify the registry you want to publish images to by setting the `REGISTRY` environment variable (default value is `ghcr.io`).

### Images tagging strategy

When publishing images, we are using the following strategy:

- All published images are tagged with `latest`. Images tagged with `latest` should not be considered stable and can come from multiple release branches or main.
- In addition to `latest`, dev images are tagged with the following pattern `<major>.<minor>-dev-N-<git hash>` where `N` is a two-digit number beginning at one for the major-minor combination and incremented by one on each subsequent tagged image.
- In addition to `latest`, release images are tagged with the following pattern `<major>.<minor>.<patch>-<pre release>`. The pre release part is optional and only applies to pre releases (`-beta.1`, `-rc.2`, ...).

### Pushing images with ko

Authenticating to the remote registry is done automatically in the `Makefile` with `ko login`.

To allow authentication, you will need to set `REGISTRY_USERNAME` and `REGISTRY_PASSWORD` environment variables before invoking targets responsible for pushing images.

> **Note**: You can push all images at once by running `make ko-publish-all` or `make ko-publish-all-dev`.

#### Pushing kyvernopre image

To push `kyvernopre` image on a remote registry, run:

```console
# push stable image
make ko-publish-kyverno-init
```

or

```console
# push dev image
make ko-publish-kyverno-init-dev
```

The resulting image should be available remotely, named `ghcr.io/kyverno/kyvernopre` (by default, if `REGISTRY` environment variable was not set).

#### Pushing kyverno image

To push `kyverno` image on a remote registry, run:

```console
# push stable image
make ko-publish-kyverno
```

or

```console
# push dev image
make ko-publish-kyverno-dev
```

The resulting image should be available remotely, named `ghcr.io/kyverno/kyverno` (by default, if `REGISTRY` environment variable was not set).

#### Pushing cli image

To push `cli` image on a remote registry, run:

```console
# push stable image
make ko-publish-cli
```

or

```console
# push dev image
make ko-publish-cli-dev
```

The resulting image should be available remotely, named `ghcr.io/kyverno/kyverno-cli` (by default, if `REGISTRY` environment variable was not set).

## Deploying a local build

After [building local images](#building-local-images), it is often useful to deploy those images in a local cluster.

We use [KinD](https://kind.sigs.k8s.io/) to create local clusters easily and have targets to:

- [Create a local cluster](#create-a-local-cluster)
- [Build and load local images](#build-and-load-local-images)
- [Deploy with helm](#deploy-with-helm)

### Create a local cluster

If you already have a local KinD cluster running, you can skip this step.

To create a local KinD cluster, run:

```console
make kind-create-cluster
```

You can override the k8s version by setting the `KIND_IMAGE` environment variable (default value is `kindest/node:v1.35.1`).

You can also override the KinD cluster name by setting the `KIND_NAME` environment variable (default value is `kind`).

### Build and load local images

To build local images and load them on a local KinD cluster, run:

```console
# build kyvernopre image and load it in KinD cluster
make kind-load-kyverno-init
```

or

```console
# build kyverno image and load it in KinD cluster
make kind-load-kyverno
```

or

```console
# build kyvernopre and kyverno images and load them in KinD cluster
make kind-load-all
```

You can override the KinD cluster name by setting the `KIND_NAME` environment variable (default value is `kind`).

### Deploy with helm

To build local images, load them on a local KinD cluster, and deploy helm charts, run:

```console
# build images, load them in KinD cluster and deploy kyverno helm chart
make kind-deploy-kyverno
```

or

```console
# deploy kyverno-policies helm chart
make kind-deploy-kyverno-policies
```

or

```console
# build images, load them in KinD cluster and deploy helm charts
make kind-deploy-all
```

This will build local images, load built images in every node of the KinD cluster, and deploy `kyverno` and/or `kyverno-policies` helm charts in the cluster (overriding image repositories and tags).

You can override the KinD cluster name by setting the `KIND_NAME` environment variable (default value is `kind`).

## Running conformance tests

The conformance (E2E) tests are [chainsaw](https://kyverno.github.io/chainsaw/latest/quick-start/) tests in
`test/conformance/chainsaw`. The Tests workflow (`.github/workflows/check-tests.yaml`) runs each suite, a
directory under `test/conformance/chainsaw`, on the Kubernetes versions of the
[Kubernetes CI matrix](#kubernetes-ci-matrix).

### Run a suite locally

To run a suite the way CI does, run:

```console
make test-e2e-local SUITE=<suite> [TEST=<regex>] [K8S=<version>] [VARIANT=<variant>]
```

- `SUITE` is the `tests-path` of a job in `.github/workflows/tests-conformance.yaml`, such as
  `validating-policies` or `tls-certificates/rsa-cert-manager`.
- `TEST` is a regular expression for the names of the tests to run (`metadata.name` in `chainsaw-test.yaml`).
  By default, every test of the suite runs.
- `K8S` is a Kubernetes version from the matrix, such as `1.36` or `v1.36.4`. By default, the latest version
  that CI tests the suite on is used.
- `VARIANT` picks one job of a suite that CI runs with several settings: the `variant` input of that job. For
  example, the `rbac` suite runs with the `standard`, `default`, and `force-failure-policy-ignore` Kyverno
  configs. By default, the first one is used.

For example:

```console
make test-e2e-local SUITE=validating-policies TEST='^should-autogen' K8S=1.34
```

The target reads the suite settings from the workflows with `scripts/e2e/settings.sh`: the digest-pinned kind
node image, the kind config, the Kyverno Helm values, the extra Helm settings, and whether to install
cert-manager or the `kubectl-evict` plugin. Then it does what a CI job does:

1. Installs `kubectl-evict` in `.tools`, if the suite needs it.
1. Creates a kind cluster with `make kind-create-cluster`.
1. Installs cert-manager, if the suite needs it.
1. Builds the images and deploys Kyverno with `make kind-deploy-kyverno`.
1. Applies the CRDs from `config/crds` and waits for the Kyverno pods.
1. Runs chainsaw for the suite, with `.tools` on the `PATH`.

Unlike CI, the target doesn't skip the tests in `test/conformance/quarantine.yaml`.

Before you start, install [chainsaw](https://kyverno.github.io/chainsaw/latest/quick-start/install/),
[yq](https://github.com/mikefarah/yq), `jq`, `kubectl`, Go, and Docker. To print the settings without
creating a cluster, run `[VARIANT=<variant>] ./scripts/e2e/settings.sh <suite> [<version>]`.

The cluster stays up after the tests, so you can inspect it. To run the tests again on it, run the chainsaw
command that the target printed. Delete the cluster with `make kind-delete-cluster` before you run
`make test-e2e-local` again. If `.tools/kind` is older than the kind version of the matrix, run
`make clean-tools` first, so the target installs the matching version.

### Troubleshoot a failed run

Each conformance job uploads these artifacts:

- `e2e-reports-<suite>[-<variant>]-<k8s>-<shard>`: the chainsaw reports as JSON (`results.json`) and JUnit
  (`results.xml`), and the job details (`meta.json`). Jobs upload it even when they fail.
- `diagnostics-<suite>[-<variant>]-<k8s>-<shard>`, only when the job fails: logs from every Kyverno pod,
  events, webhook configurations, the policies and policy reports with their status, and the Kyverno config
  maps. Each file is cut at 10 MiB. The `cli` suite runs the Kyverno CLI against a cluster without Kyverno,
  so it uploads no diagnostics.

The variant is the `variant` input of the conformance action. Set it on a job whose matrix has a dimension,
other than `k8s-version` and `shard-index`, that doesn't change `tests-path`, so its jobs don't overwrite each
other's artifacts. `scripts/e2e/test_report.py` checks this.

The `summarize` job of the Tests workflow writes one table to the run summary. It lists each failing test once,
with the Kubernetes versions it failed on, a link to each failing job, and the first error line:

- **All versions**: the test failed on every version it ran on, so the cause is likely deterministic.
- **Some versions**: the test failed on only some versions, so the cause is version-specific or the test is
  flaky.

Jobs of the same suite with different variants are grouped separately. The summary also counts the passed,
failed, and skipped test results, lists the skipped tests (by count only when there are many), and lists the
jobs that failed without a test report, for example while creating the cluster. The table
comes from `scripts/e2e/report.py`, which has tests in `scripts/e2e/test_report.py`.

## Code generation

We are using code generation tools to create the following portions of code:

- [Generating kubernetes API client](#generating-kubernetes-api-client)
- [Generating API deep copy functions](#generating-api-deep-copy-functions)
- [Generating CRD definitions](#generating-crd-definitions)
- [Generating API docs](#generating-api-docs)

> **Note**: You can run `make codegen-all` to build all generated code at once.

> **Note**: After bumping the `github.com/kyverno/api` dependency, run `make codegen-api-bump` (or `make codegen-all`): besides the CRD manifests, the API reference docs under `docs/user/crd/` are generated from the api module types and are checked by the "Verify codegen (docs)" CI job. If that job fails anyway, it uploads a `codegen-*-patch` artifact you can apply directly with `git apply` instead of re-running codegen locally.

### Generating kubernetes API client

Based on the [APIs golang code definitions](./api), you can generate the corresponding Kubernetes client by running:

```console
# generate clientset, listers and informers
make codegen-client-all
```

or

```console
# generate clientset
make codegen-client-clientset
```

or

```console
# generate listers
make codegen-client-listers
```

or

```console
# generate informers
make codegen-client-informers
```

This will output generated files in the [/pkg/client](./pkg/client) package.

### Generating API deep copy functions

Based on the [APIs golang code definitions](./api), you can generate the corresponding deep copy functions by running:

```console
# generate all deep copy functions
make codegen-deepcopy-all
```

or

```console
# generate kyverno deep copy functions
make codegen-deepcopy-kyverno
```

or

```console
# generate policy reports deep copy functions
make codegen-deepcopy-report
```

This will output files named `zz_generated.deepcopy.go` in every API package.

### Generating CRD definitions

Based on the [APIs golang code definitions](./api), you can generate the corresponding CRDs manifests by running:

```console
# generate all CRDs
make codegen-crds-all
```

or

```console
# generate Kyverno CRDs
make codegen-crds-kyverno
```

or

```console
# generate policy reports CRDs
make codegen-crds-report
```

This will output CRDs manifests [/config/crds](./config/crds).

### Generating API docs

Based on the [APIs golang code definitions](./api), you can generate the corresponding API reference docs by running:

```console
# generate API docs
make codegen-api-docs
```

This will output API docs in [/docs/user/crd](./docs/user/crd).

### Generating helm charts CRDs

Based on the [APIs golang code definitions](./api), you can generate the corresponding CRD definitions for helm charts by running:

```console
# generate helm CRDs
make codegen-helm-crds
```

This will output CRD templates in [`charts/kyverno/charts/crds/templates`](./charts/kyverno/charts/crds/templates).

> **Note**: You can run `make codegen-helm-all` to generate CRDs and docs at once.

### Generating helm charts docs

Based on the helm charts default values:

- [kyverno](./charts/kyverno/values.yaml)
- [kyverno-policies](./charts/kyverno-policies/values.yaml)

You can generate the corresponding helm chart docs by running:

```console
# generate helm docs
make codegen-helm-docs
```

This will output docs in helm charts respective `README.md`:

- [kyverno](./charts/kyverno/README.md)
- [kyverno-policies](./charts/kyverno-policies/README.md)

> **Note**: You can run `make codegen-helm-all` to generate CRDs and docs at once.

## Debugging local code

Running Kyverno on a local machine without deploying it in a remote cluster can be useful, especially for debugging purposes.
You can run Kyverno locally or in your IDE of choice with a few steps:

1. Create a local cluster
   - You can create a simple cluster with [KinD](https://kind.sigs.k8s.io/) with `make kind-create-cluster`
1. Deploy Kyverno manifests except the Kyverno `Deployment`
   - Kyverno is going to run on your local machine, so it should not run in cluster at the same time
   - You can deploy the manifests by running `make debug-deploy`
1. There are multiple environment variables that need to be configured. The variables can be found in [here](./.vscode/launch.json). Their values can be set using the command `export $NAME=value`
1. To run Kyverno locally against the remote cluster you will need to provide `--kubeconfig` and `--serverIP` arguments:
   - `--kubeconfig` must point to your kubeconfig file (usually `~/.kube/config`)
   - `--serverIP` must be set to `<local ip>:9443` (`<local ip>` is the private ip address of your local machine)
   - `--backgroundServiceAccountName` must be set to `system:serviceaccount:kyverno:kyverno-background-controller`
   - `--caSecretName` must be set to `kyverno-svc.kyverno.svc.kyverno-tls-ca`
   - `--tlsSecretName` must be set to `kyverno-svc.kyverno.svc.kyverno-tls-pair`

Once you are ready with the steps above, Kyverno can be started locally with:

```console
go run ./cmd/kyverno/ --kubeconfig ~/.kube/config --serverIP=<local-ip>:9443 --backgroundServiceAccountName=system:serviceaccount:kyverno:kyverno-background-controller --caSecretName=kyverno-svc.kyverno.svc.kyverno-tls-ca  --tlsSecretName=kyverno-svc.kyverno.svc.kyverno-tls-pair
```

You will need to adapt those steps to run debug sessions in your IDE of choice, but the general idea remains the same.

## Profiling

### Enable profiling

To profile Kyverno application running inside a Kubernetes pod, set `--profile` flag to `true` in [install.yaml](https://github.com/kyverno/kyverno/blob/main/definitions/install.yaml). The default profiling port is 6060, and it can be configured via `profile-port`.

```
  --profile
        Set this flag to 'true', to enable profiling.
  --profile-port string
        Enable profiling at given port, defaults to 6060. (default "6060")
```

### Expose the endpoint on a local port

You can get at the application in the pod by port forwarding with kubectl, for example:

```shell
$ kubectl -n kyverno get pod
NAME                                             READY   STATUS      RESTARTS       AGE
kyverno-admission-controller-57df6c565f-pxpnh    1/1     Running     0              20s
kyverno-background-controller-766589695-dhj9m    1/1     Running     0              20s
kyverno-cleanup-controller-54466dfbc6-5mlrc      1/1     Running     0              19s
kyverno-cleanup-update-requests-28695530-ft975   1/1     Running     0              19s
kyverno-reports-controller-76c49549f4-tljwm      1/1     Running     0              20s
```

Check the port of the pod you'd like to forward using the command below.

```bash
$ kubectl get pod kyverno-admission-controller-57df6c565f-pxpnh -n kyverno  --template='{{(index (index .spec.containers 0).ports 0).containerPort}}{{"\n"}}'
9443
```

Use the exposed port from above to run port-forward with the below command.

```bash
$ kubectl -n kyverno port-forward kyverno-admission-controller-57df6c565f-pxpnh 6060:9443
Forwarding from 127.0.0.1:6060 -> 9443
Forwarding from [::1]:6060 -> 9443
```

The HTTP endpoint will now be available as a local port.

Alternatively, use a Service of the type `LoadBalancer` to expose Kyverno. An example Service manifest is given below:

```yaml
apiVersion: v1
kind: Service
metadata:
  name: pproc-service
  namespace: kyverno
spec:
  selector:
    app: kyverno
  ports:
    - protocol: TCP
      port: 6060
      targetPort: 6060
  type: LoadBalancer
```

### Generate the data

You can then generate the file for the **memory** profile with curl and pipe the data to a file:

```shell
$ curl http://localhost:6060/debug/pprof/heap  > heap.pprof
```

Generate the file for the **CPU** profile with curl and pipe the data to a file:

```shell
curl "http://localhost:6060/debug/pprof/profile?seconds=60" > cpu.pprof
```

### Analyze the data

To analyze the data:

```shell
go tool pprof heap.pprof
```

### Read more about profiling

- [Profiling Golang Programs on Kubernetes](https://danlimerick.wordpress.com/2017/01/24/profiling-golang-programs-on-kubernetes/)
- [Official GO blog](https://blog.golang.org/pprof)

## API Design

See [docs/dev/api](./docs/dev/api/README.md)

## Controllers Design

See [docs/dev/controllers](./docs/dev/controllers/README.md)

## Logging

See [docs/dev/logging/logging.md](./docs/dev/logging/logging.md)

## Feature Flags

See [docs/dev/feature-flags](./docs/dev/feature-flags/README.md)

## Reports Design

See [docs/dev/reports](./docs/dev/reports/README.md)

## Troubleshooting

See [docs/dev/troubleshooting](./docs/dev/troubleshooting/)

## Selecting Issues

When you are ready to contribute, you can select an issue at [Good First Issues](https://github.com/orgs/kyverno/projects/10).

## Release Instructions

For release instructions, see [create-a-release.md](./docs/dev/releases/create-a-release.md).

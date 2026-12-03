# k8s-preview-environments-operator

**Every pull request should get its own short-lived copy of the app, and it should clean up after itself.** This is a Kubernetes operator in Go that turns one small `PreviewEnvironment` object, written by CI, into an isolated namespace with the app, a quota, network policies and a URL. It deletes all of it when the PR closes or the TTL runs out.

Built with controller-runtime v0.23 and Kubernetes 1.35 APIs. It is tested against a real API server with envtest. It has not been run on a real cluster yet (see [Limits](#limits-and-next-steps)).

```yaml
apiVersion: preview.esmeabha.dev/v1alpha1
kind: PreviewEnvironment
metadata:
  name: shop-pr-123
  namespace: previews          # CI may only write here (config/ci-access)
spec:
  repo: EsmeAbha/shop
  prNumber: 123
  gitSHA: 3f2c9a1d8b7e6f5a4c3b2a1908f7e6d5c4b3a291
  image: ghcr.io/esmeabha/shop@sha256:...   # pinned by digest or tag; ":latest" is rejected
  ttl: 48h                     # counted from the last new SHA; 1h to 168h
  size: small                  # small | medium | large quota preset
  prOpen: true                 # CI sets false when the PR closes
```

That produces namespace `pr-123-esmeabha-shop` containing a ResourceQuota, a LimitRange, three NetworkPolicies, a Deployment, a Service and an Ingress for `https://pr-123-esmeabha-shop.preview.example.com`.

## The reconcile loop

```text
 CI (GitHub Actions, OIDC)                 watches (all label-filtered to objects we made)
   │ kubectl apply / patch prOpen=false     PreviewEnvironment ─┐  Namespace, Deployment, Service,
   ▼                                                            │  Ingress, NetworkPolicy, Quota,
 PreviewEnvironment ───────────────────────────────────────────┤  LimitRange ── map by owner labels
                                                                ▼
                                                     ┌──────────────────────┐
                                                     │      Reconcile       │
                                                     └──────────┬───────────┘
   being deleted? ──yes──► delete namespace ─► gone? ─no─► Deleting, requeue (watch wakes us)
        │no                                      └─yes─► remove finalizer ─► object disappears
   add finalizer (then return; the update event brings us back)
   prOpen=false? ──yes──► delete the object  (same cleanup path as kubectl delete)
   new SHA? ──yes──► restart TTL clock, clear readyAt
   TTL passed? ──yes──► delete namespace ─► Expired  (no requeue; a new SHA revives it)
   within cluster limit? ──no──► Pending, Admitted=False/QuotaExceeded, recheck in 30s
   namespace exists but isn't ours? ──yes──► Failed/NamespaceConflict (never touched)
   create namespace (Create, not apply) ─► server-side apply 8 children, policies first
   Deployment rolled out? ── Ready (readyAt, histogram) / Provisioning / Failed (deadline)
   write status once, only if it changed  ─►  RequeueAfter = time left until expiry
```

## What it guarantees

| Guarantee | How | Tested by |
|---|---|---|
| Reconcile is idempotent | Desired state is built by pure functions; objects are written with server-side apply; status is written only when it changed | `TestBuildersAreDeterministic`; every envtest test reconciles many times |
| Nothing is left behind | A finalizer deletes the namespace and is removed only once the namespace is **gone**, not just terminating | `TestPRClosedDeletesEverything`, `TestFinalizerWaitsForTheNamespace` |
| Drift is undone as soon as the change is seen | Watches on every child type, mapped back to the owner by labels; apply with `ForceOwnership` | `TestDriftIsCorrected`: deleted NetworkPolicy, loosened ingress rule, removed Pod Security label, deleted Deployment all come back |
| ...and that test can fail | Same scenario with the NetworkPolicy watch removed: the policy stays deleted | `TestDriftNeedsTheWatch` |
| Expiry without polling | `RequeueAfter` = time until `expiresAt`; nothing scans all environments on a timer | `TestTTLExpiryUsesRequeueAfter`: after one nudge, only the requeue timer can expire it (measured 3.3 to 3.7 s for a 3 s wait) |
| A new commit rolls the app and resets the TTL | Image and a `git-sha` pod-template annotation change, so the Deployment rolls even if the tag is reused | `TestNewSHARollsTheDeployment` |
| At most N environments cluster-wide | "The oldest N active environments run", decided from creation timestamps only | `TestQuotaExceeded` + 4 unit tests on `Admitted` |
| Someone else's namespace is never touched | Namespace is created with `Create` (fails if it exists), ownership checked against the API server, delete uses a UID precondition | `TestNamespaceThatIsNotOursIsNeverTouched` |
| Least-privilege RBAC that actually works | Generated from kubebuilder markers; envtest runs the operator **as its ServiceAccount** bound to that ClusterRole, with RBAC enforced | Every envtest test; `TestOperatorRBACIsEnforced`; `TestClusterRoleHasNoWildcards` |
| Bad specs never reach the controller | OpenAPI + CEL rules in the CRD: PR > 0, TTL 1h to 168h, image pinned and not `:latest`, SHA is hex, repo and PR immutable | `TestCRDRejectsBadSpecs` (10 cases), `TestCRDKeepsRepoAndPRImmutable`, `TestCRDDefaults` |
| PR code is treated as untrusted | Pod Security `restricted` on the namespace; default-deny NetworkPolicy; ingress only from the ingress controller's namespace; egress only to DNS and public IPs (no cluster, VPC or `169.254.169.254`); no service-account token; no LoadBalancers or PVCs in the quota | Unit tests on the builders |

## Design decisions

**Why a finalizer and not owner references.** The `PreviewEnvironment` is namespaced (it lives in `previews`, where CI has a narrow Role). The Namespace it creates is cluster-scoped. Kubernetes doesn't allow a cluster-scoped object to have a namespaced owner. The garbage collector would treat the owner as missing. Owner references also can't cross namespaces, so the children inside `pr-123-…` can't point back to the CR either. So:
- **Cleanup is a finalizer.** Deleting the namespace deletes everything in it. The finalizer stays until the namespace is gone, so "the CR is gone" always means "the resources are gone". It also gives a visible `Deleting` phase and events.
- **Watches use labels instead of `Owns()`.** Every child carries `preview.esmeabha.dev/owner-name` and `owner-namespace`. A map function turns an event on any child into a reconcile of its owner.
- **The alternative** was a cluster-scoped CR that owns everything. Then GC cleans up for free, but CI would need cluster-wide rights on the CRD, and teams couldn't be split by namespace. I chose the narrower CI permissions.

**Server-side apply for children.** An apply configuration lists only the fields the operator owns. Re-applying it is a no-op. A deleted object is recreated. A field someone edited is set back. Fields the API server defaults (strategy, `terminationMessagePath`...) never show up as differences, which is the usual trap with `CreateOrUpdate`. The cost is nine small PATCH requests per reconcile (eight children and the namespace labels). When nothing changed, the server writes nothing to etcd.

**The namespace is the exception: `Create`, then apply.** The operator's cache only holds objects with its label, so it can't see a foreign namespace with the same name. The ownership check therefore reads from the API server. A plain apply would quietly take over an existing namespace. `Create` fails instead.

**Admission is "oldest N first", not "first come, first served".** The rule depends only on creation timestamps, which never change. It doesn't depend on any status the operator wrote earlier. So a stale cache can't let two environments take the last slot, and a new environment never pushes out a running one. Ties (one-second resolution) are broken by namespace/name.

**TTL counts from the last new SHA.** A PR someone is still pushing to stays up. A forgotten one goes away 48 h after its last push. An expired environment keeps its CR (phase `Expired`) as a record. The next push brings it back.

**The CR itself is read from the API server, not the cache.** Status holds timestamps the operator writes and later acts on (`deployedAt`, `readyAt`). The envtest suite caught a stale-cache read replaying the Ready transition and observing the histogram twice. One GET per reconcile fixed it. Children are still read from the cache.

**Status writes retry on conflict.** On a conflict (usually CI updating the spec mid-reconcile) the operator re-reads the object and writes the same status onto it. That is safe because it is the only status writer, and `observedGeneration` says which spec the status describes. The spec change has already queued another reconcile.

**Ready is defined like `kubectl rollout status`.** `observedGeneration` has caught up, all replicas are updated, no old ones remain, and the updated ones are available. The pod has a TCP readiness probe on the app port, so "available" means "accepting connections". `ProgressDeadlineExceeded` (5 min) becomes `Failed`.

**Two defaulting traps.** `prOpen` has no `omitempty`. With it, a Go client would drop `false` and the API server would default it back to `true`, so a closed PR would never clean up. `ttl` is a pointer. `omitempty` never drops a struct, so a Go client sent `"0s"`, the `48h` default didn't apply, and the CEL rule rejected the object. envtest caught this second one on the first run. The first was planned for, and `TestPRClosedDeletesEverything` covers it.

## Tests

Measured on Windows 11, Go 1.27.3, envtest with kube-apiserver and etcd 1.35.0:

| Suite | Tests | Time |
|---|---|---|
| Unit tests: naming, labels, TTL and expiry, admission, rollout state, presets, desired-object builders, phase metric | 23 | 0.5 s |
| Manifest checks (`hack/`): strict decode of every file in `config/`, ClusterRole has no wildcards / escalation verbs / Secrets, manager is hardened | 3 | 0.3 s |
| envtest integration: create to Ready, new SHA, drift (and the check that it can fail), TTL expiry, quota, PR closed, finalizer waits, foreign namespace, RBAC enforced, CRD validation (10 bad specs), defaults, immutability, sample | 14 (+10 subtests) | 33 s for the package, of which 3.6 to 6.5 s is starting kube-apiserver and etcd |

`go test -count=1 ./...` passed all 40 tests in 38 s wall time. The whole suite was also run three times in a row (`-count=3`): 111 of 111 passed. Without envtest binaries, the 14 integration tests skip with a message and the 26 others still run. CI also runs the suite with `-race` on Linux. That has not been run locally: the race detector needs a C compiler, and this machine has none.

Checks that the tests can fail, run by hand and then reverted:
- Putting a `*` into a verb list in `role.yaml` makes `TestClusterRoleHasNoWildcards` fail.
- Removing `create` from the Deployment rule makes the integration tests fail under the operator's real identity. Server-side apply needs `create` when the object doesn't exist yet.
- `TestDriftNeedsTheWatch` does the same for the NetworkPolicy watch, automatically.

**What envtest does and doesn't cover.** envtest is a real kube-apiserver and etcd, with RBAC, admission, CRD validation and CEL. It has no kube-controller-manager and no kubelet, so the suite does three cluster jobs itself, each in one place in `suite_test.go`:
- *Namespace controller:* a 200 ms loop deletes a terminating namespace's contents, then finalizes it. `TestFinalizerWaitsForTheNamespace` pauses it to hold a namespace in Terminating.
- *ResourceQuota controller:* fills in a new quota's status. Until that happens, quota admission rejects new Services. The operator treats that as a transient `ApplyFailed` and retries.
- *Deployment controller + kubelet:* `markDeploymentAvailable` writes the status the Deployment controller would write after a rollout. So **Ready in these tests means "the operator reacts correctly to a Deployment reporting available"**, not "a real pod served traffic".

Two Windows quirks, handled in the test code: envtest's `Stop()` sends SIGTERM, which Windows doesn't support, so etcd and kube-apiserver kept running after each run (`envtest_windows_test.go` stops them). client-go names events `<object>.<UnixNano>`, and Windows' coarse clock can give two events the same name, so the second is dropped. Tests check event reasons through a recording wrapper, and one test checks that real Events reach the API.

## Run it

```bash
# tests (Linux/macOS; on Windows run the same commands without make)
go tool setup-envtest use 1.35.0 --bin-dir ./bin      # kube-apiserver + etcd into ./bin (gitignored)
go test -count=1 ./...                                # finds ./bin/k8s/* automatically, or set KUBEBUILDER_ASSETS
go vet ./... && gofmt -l .

# regenerate CRD, RBAC and deepcopy after changing types or markers (CI fails if you forget)
make generate

# deploy (not yet tried on a real cluster)
docker build -t ghcr.io/esmeabha/k8s-preview-environments-operator:v0.1.0 .
kubectl apply -k config/default                       # CRD, RBAC, 2-replica manager in preview-system
kubectl apply -f config/ci-access/ci-role.yaml        # "previews" namespace + CI Role
kubectl apply -f config/samples/                      # a sample PreviewEnvironment
kubectl get preview -n previews                       # short name; shows Repo, PR, Phase, URL, Expires, Age
```

Flags: `--preview-domain`, `--ingress-class`, `--ingress-namespace`, `--max-preview-envs` (default 20, 0 = no limit), `--leader-elect` (default true), `--metrics-bind-address :8080`, `--health-probe-bind-address :8081`.

`examples/github-workflow.yml` shows the CI side: build and push, pin by digest, reach the cluster with GitHub OIDC (GKE Workload Identity as the example), apply on open/sync, wait for `condition=Ready`, set `prOpen: false` on close. Fork PRs are skipped. It is an example and has not been run.

## Metrics

| Metric | |
|---|---|
| `preview_environments{phase}` | Count by phase, computed **at scrape time** from the informer cache, so it can't drift if a reconcile is missed |
| `preview_provisioning_duration_seconds` | Histogram: new SHA seen → Deployment available. The number developers feel |
| `controller_runtime_reconcile_total`, `_errors_total`, `_time_seconds`, `workqueue_*` | Built into controller-runtime |

## Repository layout

| Path | |
|---|---|
| `api/v1alpha1/` | The CRD types, validation markers, generated deepcopy |
| `internal/controller/previewenvironment_controller.go` | Reconcile, finalizer, status writes, watches, RBAC markers |
| `internal/controller/lifecycle.go` | Pure decisions: TTL, admission, rollout state, size presets |
| `internal/controller/builders.go` | Pure desired-state builders (server-side apply configurations) |
| `internal/controller/naming.go` | Namespace and host names, owner labels, child → owner mapping |
| `internal/controller/metrics.go` | The two custom metrics |
| `internal/controller/*_test.go` | Unit tests, envtest suite and harness |
| `hack/manifests_test.go` | Strict decode of every manifest, RBAC wildcard check, manager hardening check |
| `config/` | CRD, generated ClusterRole, leader-election Role, manager Deployment, sample, CI Role |
| `cmd/main.go` | Manager setup: label-filtered cache, leader election, metrics, probes |

## Limits and next steps

- **Not run on a real cluster yet.** Everything above was tested against envtest. The image, `config/default` and the example workflow haven't been applied anywhere. Next step: kind in CI with ingress-nginx and a real image, checking the URL answers.
- **Ready under envtest is simulated** (see Tests). A real cluster also needs the readiness probe to make sense for the app. TCP-only is a lowest common denominator.
- **NetworkPolicies need a CNI that enforces them** (Calico, Cilium, GKE Dataplane V2). On kindnet or flannel they are accepted and ignored. Nothing here tests enforcement.
- **DNS and TLS are left to the platform.** It assumes a wildcard DNS record `*.preview.example.com` pointing at the ingress controller, and a wildcard certificate as the controller's default (the Ingress lists the host under `tls` without a secret). external-dns and cert-manager would be the next step. A per-PR Let's Encrypt certificate would hit rate limits.
- **Cost controls are basic.** A cluster-wide count limit, per-namespace quotas, no LoadBalancers or PVCs, and the TTL. No scale-to-zero when idle, no per-team budget, no node-pool isolation for untrusted PR code.
- **Lowering `--max-preview-envs` doesn't evict anything.** Environments over the new limit keep their objects but don't get updates until a slot frees.
- **One app container per PR.** No databases, seed data or sidecars. A real preview usually needs a database branch or a seeded Postgres.
- **The cache is filtered by the `managed-by` label.** If someone strips the label from a child, the filtered cache sees that as a delete, which triggers a reconcile, and the apply puts the label back. Stripping it from the namespace makes the operator report `NamespaceConflict` rather than guess. Neither case has a test yet.
- **Metrics are served over plain HTTP on :8080.** The controller-runtime authn/authz filter (TokenReview + SubjectAccessReview) would be the next hardening step. The `preview_environments` gauge is reported by both replicas; use `max()` in queries.
- **Dependency vulnerabilities are checked, not absent forever.** `govulncheck` reports no reachable vulnerabilities on Go 1.27.4 with `golang.org/x/net` v0.62.0 (it found 31 on Go 1.25.4 and x/net v0.48.0, which is why the Go version was raised; 1.27.4 fixes GO-2026-6859 in net/http). CI fails the build on any new finding. controller-runtime is still v0.23 and k8s libraries 0.35; nothing reachable in them is flagged today.
- **No validating webhook.** CEL rules in the CRD cover the validation needed here without running a webhook server and managing its certificate.

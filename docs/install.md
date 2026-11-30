# Installing on Kubernetes

doorstep ships a [kustomize](https://kustomize.io) base under `deploy/kustomize`. You write an overlay that sets the namespace, pins an image digest and supplies `config.yaml`.

| Path | Purpose |
| --- | --- |
| `deploy/kustomize/base` | ServiceAccount, RBAC, ConfigMap, Deployment and Service |
| `deploy/kustomize/components/registry-credentials` | Mounts [registry credentials](#registry-credentials) |
| `deploy/kustomize/components/job-gate` | Read access for the [`job` gate](#validation-jobs) |
| `deploy/kustomize/components/pod-diagnostics` | Pod reads for [retry diagnostics](#pod-diagnostics), granted per namespace |
| `deploy/kustomize/components/pod-diagnostics-cluster-wide` | The same pod read in every namespace |
| `deploy/kustomize/examples/homelab` | Complete example overlay: namespace, config, registry credentials, pod diagnostics |
| `deploy/kustomize/examples/self-hosted` | Overlay where doorstep deploys its own upgrades ([self-hosting.md](self-hosting.md)) |

## Prerequisites

- Kubernetes with [Argo CD](https://argo-cd.readthedocs.io).
- Postgres 15 or newer ([database.md](database.md)).
- A GitHub App ([github-app.md](github-app.md)).
- `kubectl` (for `kubectl apply -k`) or `kustomize`.

## What the base creates

| Object | Name | Purpose |
| --- | --- | --- |
| ServiceAccount | `doorstep` | Pod identity; its token reads Argo CD Applications ([argocd.md](argocd.md#in-the-cluster)) |
| ClusterRole + ClusterRoleBinding | `doorstep-applications-reader` | `get`, `list`, `watch` on `applications.argoproj.io` only |
| ConfigMap | `doorstep-config-<hash>` | Generated from `config.yaml` |
| Deployment | `doorstep` | One replica of `doorstep serve` |
| Service | `doorstep` | ClusterIP, ports `http` (8080) and `metrics` (9090) |

It creates no Namespace, Secret, Postgres, Ingress, NetworkPolicy or ServiceMonitor. The base sets no `namespace`: use it only from an overlay that sets `namespace:`, otherwise the ClusterRoleBinding subject has no namespace and the API server rejects it.

## Quick start

Create the namespace and the `doorstep` Secret. It is mounted at `/etc/doorstep/secrets`, one file per key:

```sh
kubectl create namespace doorstep
kubectl -n doorstep create secret generic doorstep \
  --from-literal=database-url='postgres://doorstep:CHANGE_ME@postgres.example.svc:5432/doorstep?sslmode=verify-full' \
  --from-file=github-app-private-key.pem=./doorstep.private-key.pem \
  --from-literal=github-webhook-secret="$(openssl rand -hex 32)" \
  --from-literal=slack-webhook-url='https://hooks.slack.com/services/T000/B000/XXXX'
```

With the registry credentials component (the example uses it), also:

```sh
kubectl -n doorstep create secret docker-registry doorstep-registry \
  --docker-server=ghcr.io --docker-username=robot --docker-password="$GHCR_TOKEN"
```

Copy `deploy/kustomize/examples/homelab` into your GitOps repository, then:

1. Edit `config.yaml`: the GitHub App ID, apps and notification targets ([configuration.md](configuration.md)).
2. Replace the example image digest in `kustomization.yaml` ([Pinning the image](#pinning-the-image)).
3. Point the overlay at a release, using the same tag everywhere:

   ```yaml kubernetes
   resources:
     - namespace.yaml
     - github.com/sharpintelligence/doorstep//deploy/kustomize/base?ref=vX.Y.Z
   components:
     - github.com/sharpintelligence/doorstep//deploy/kustomize/components/registry-credentials?ref=vX.Y.Z
   ```

4. `kubectl apply -k .`

The example namespace enforces the `restricted` Pod Security Standard, which the Deployment meets.

## Secret keys

Create the Secret `doorstep` however you like (kubectl, SealedSecrets, External Secrets); the base contains none.

| Key | Required | Used by |
| --- | --- | --- |
| `database-url` | yes | `DOORSTEP_DATABASE_URL_FILE`, set by the base |
| `github-app-private-key.pem` | for GitHub | `github.private_key_file` |
| `github-webhook-secret` | for webhooks | `github.webhook_secret_file`; same value as the App's webhook secret ([github-app.md](github-app.md#webhooks)). Omit both for a polling-only install |
| `slack-webhook-url` | for Slack | a notification target's `webhook_url_file` |

Each key is the file `/etc/doorstep/secrets/<key>`. Add other notification secrets the same way and reference them from their `*_file` setting.

Notification secrets and registry credentials are re-read on use, so rotation needs no restart. The database URL, GitHub App key and webhook secret are read once at startup: after changing them, run `kubectl -n doorstep rollout restart deployment/doorstep`.

## Pinning the image

The base sets the `ghcr.io/sharpintelligence/doorstep` digest to a placeholder of zeros, which fails with an obvious pull error rather than pulling `latest`. Override it in your overlay:

```yaml kubernetes
images:
  - name: ghcr.io/sharpintelligence/doorstep
    digest: sha256:<digest>
```

Get the digest from the GitHub Release notes or `crane digest ghcr.io/sharpintelligence/doorstep:vX.Y.Z`, and verify it first ([releasing.md](releasing.md#verifying-an-image)). This `images` entry is what doorstep's kustomize pin writes, so doorstep can deploy itself from this overlay ([self-hosting.md](self-hosting.md)).

## Configuration

`config.yaml` next to your `kustomization.yaml` feeds a `configMapGenerator` named `doorstep-config` (the base ships `apps: []`; the overlay uses `behavior: replace`). It is mounted at `/etc/doorstep/config/config.yaml` and selected with `DOORSTEP_CONFIG`. doorstep reads it once at startup, but the generator's name hash means any change rolls the Deployment automatically.

Validate it in your GitOps repository's CI:

```sh
doorstep config validate --config config.yaml
```

## Postgres

The base only reads a connection URL from the `database-url` key, such as `postgres://doorstep:<password>@<host>:5432/doorstep?sslmode=verify-full`. Use `verify-full` with `sslrootcert` across untrusted networks. Parameters are in [configuration.md](configuration.md#database), privileges in [database.md](database.md).

`serve` applies migrations before opening its listener; no Job is needed. The startup probe allows 300 seconds (150 × 2 s) for connecting and migrating; raise `failureThreshold` in your overlay if a migration needs longer.

To use a Secret generated by an operator instead, for example CloudNativePG's `pg-app` with the URL under `uri`:

```yaml kubernetes
patches:
  - target:
      kind: Deployment
      name: doorstep
    patch: |-
      apiVersion: apps/v1
      kind: Deployment
      metadata:
        name: doorstep
      spec:
        template:
          spec:
            containers:
              - name: doorstep
                env:
                  - name: DOORSTEP_DATABASE_URL_FILE
                    value: /etc/doorstep/database/database-url
                volumeMounts:
                  - name: database
                    mountPath: /etc/doorstep/database
                    readOnly: true
            volumes:
              - name: secrets
                secret:
                  secretName: doorstep
                  defaultMode: 0440
                  items:
                    - key: github-app-private-key.pem
                      path: github-app-private-key.pem
                    - key: github-webhook-secret
                      path: github-webhook-secret
                    - key: slack-webhook-url
                      path: slack-webhook-url
              - name: database
                secret:
                  secretName: pg-app
                  defaultMode: 0440
                  items:
                    - key: uri
                      path: database-url
```

## RBAC

Apps can name any Argo CD namespace (`argocd.namespace`), so the base grants read on Applications cluster-wide. doorstep only `get`s one Application and `watch`es its namespace filtered by name; it never patches or syncs, and reads no Secrets. Without `watch` it falls back to reading every 30 seconds. The ServiceAccount token is re-read per request, so token rotation needs no restart.

Check permissions and connectivity after installing ([argocd.md](argocd.md#doorstep-argocd-status)):

```sh
kubectl -n doorstep exec deploy/doorstep -- doorstep argocd status <app>
```

To restrict doorstep to one Argo CD namespace, delete the ClusterRoleBinding in your overlay:

```yaml kubernetes
patches:
  - patch: |-
      $patch: delete
      apiVersion: rbac.authorization.k8s.io/v1
      kind: ClusterRoleBinding
      metadata:
        name: doorstep-applications-reader
```

and apply a RoleBinding from a separate kustomization (an overlay-wide `namespace:` would move it):

```yaml kubernetes
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: doorstep-applications-reader
  namespace: argocd
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: doorstep-applications-reader
subjects:
  - kind: ServiceAccount
    name: doorstep
    namespace: doorstep
```

## Registry credentials

`components/registry-credentials` mounts the Secret `doorstep-registry` (type `kubernetes.io/dockerconfigjson`) at `/etc/doorstep/registry` and sets `DOORSTEP_REGISTRY_CREDENTIALS_FILE`. Leave it out for public images: `serve` refuses to start if the configured file is unreadable. Matching rules are in [configuration.md](configuration.md#registry-credentials).

## Validation Jobs

The [`job` gate](gates.md#job) reads a validation Job that Argo CD runs as a PostSync hook. `components/job-gate` adds the ClusterRole and ClusterRoleBinding `doorstep-jobs-reader`: `get` on `jobs.batch`, nothing else. doorstep never creates, changes or deletes Jobs ([ADR 0016](decisions/0016-validation-job-gate.md)).

```yaml kubernetes
components:
  - github.com/sharpintelligence/doorstep//deploy/kustomize/components/job-gate?ref=vX.Y.Z
```

Add it in the overlay that sets `namespace:`. Without the grant, a `job` gate records `403` as an evaluation error and fails at its timeout.

Job specs can carry inline env values. To grant the read only where your `job` gates look, skip the component and bind the role per namespace from a kustomization without an overlay-wide `namespace:`:

```yaml kubernetes
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: doorstep-jobs-reader
rules:
  - apiGroups: [batch]
    resources: [jobs]
    verbs: [get]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: doorstep-jobs-reader
  namespace: web-prod
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: doorstep-jobs-reader
subjects:
  - kind: ServiceAccount
    name: doorstep
    namespace: doorstep
```

## Pod diagnostics

Before [retrying](engine.md#retry-before-rollback) an unhealthy deploy, doorstep can read the pods' nodes, waiting reasons and exit codes to tell a bad node from a bad version. `components/pod-diagnostics` adds the ClusterRole `doorstep-pods-reader` (`list` on core `pods` only) and sets `DOORSTEP_KUBE_POD_DIAGNOSTICS=true`, but grants nothing by itself.

```yaml kubernetes
components:
  - github.com/sharpintelligence/doorstep//deploy/kustomize/components/pod-diagnostics?ref=vX.Y.Z
```

Bind it in each namespace your workloads run in, from your apps' manifests or a kustomization without an overlay-wide `namespace:`:

```yaml kubernetes
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: doorstep-pods-reader
  namespace: web-prod
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: doorstep-pods-reader
subjects:
  - kind: ServiceAccount
    name: doorstep
    namespace: doorstep
```

Or add `components/pod-diagnostics-cluster-wide` too (in the overlay that sets `namespace:`) for a ClusterRoleBinding. The homelab example uses only the namespaced component.

> **Pod lists carry whole pod specs**, including container args and literal `env` values. doorstep keeps only node, images, owners, `pod-template-hash`, phase, conditions and container states, but the rest crosses the wire. Keep secrets in Secrets (`valueFrom`) and bind only the namespaces you need.

doorstep lists pods only after a failed attempt: at most five namespaces from the Application's workloads, 10 pages of 500 per namespace (it logs a warning beyond that), keeping at most 200 pods. Without the component, or on `403`, failures are classified from the Application alone and retries still happen.

## Exposing the HTTP port

Route only `http` (8080) from an Ingress or Gateway; never `metrics`.

```yaml kubernetes
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: doorstep
spec:
  rules:
    - host: doorstep.example.com
      http:
        paths:
          - path: /
            pathType: Prefix
            backend:
              service:
                name: doorstep
                port:
                  name: http
```

GitHub only needs `POST /webhooks/github`, which authenticates every delivery by signature. To keep the rest private, expose just that path publicly (`pathType: Exact`) and serve the [web UI](ui.md), API and `/auth/...` on an internal ingress. The UI needs `server.public_url` and a sign-in provider ([authentication.md](authentication.md#sign-in)); `public_url` must be the origin users type, because form posts from other origins are refused. If GitHub cannot reach doorstep at all, leave the webhook inactive and rely on polling (`intake.poll_interval`, [configuration.md](configuration.md#intake)).

## Metrics

Metrics are on the `metrics` port ([metrics.md](metrics.md)). With the Prometheus Operator:

```yaml kubernetes
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: doorstep
spec:
  selector:
    matchLabels:
      app.kubernetes.io/name: doorstep
  endpoints:
    - port: metrics
```

## Security posture

The pod meets the restricted Pod Security Standard: user 65532, `RuntimeDefault` seccomp, no privilege escalation, no capabilities, read-only root filesystem, no writable volume. Kubernetes access is read-only: Applications, plus Jobs (`job-gate`) and pods in bound namespaces (`pod-diagnostics`) if enabled.

## Scaling

One replica is the default. More are safe, since queue claims and locks are coordinated in Postgres; add a PodDisruptionBudget when you raise `replicas` (the base has none because it would block drains at one replica).

## Upgrades

Bump the base and component `?ref=` and the image digest together, then apply, or let doorstep upgrade itself ([self-hosting.md](self-hosting.md)). Migrations are forward-only but compatible for one release: the previous image runs against the migrated schema, so rolling updates and reverting the digest one release work. Going back further, or across a release that raised the compatibility floor, needs a database backup ([database.md](database.md#compatibility-across-one-release)).

## Validating changes

`just lint-manifests` renders the base and examples and checks them with `kubeconform`. A Go test in `deploy/kustomize` also checks the rendered manifests against the code (known env vars, valid example configs, namespaced bindings). See [development.md](development.md).

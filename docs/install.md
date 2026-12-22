# Installing

doorstep ships a kustomize base. You write an overlay that sets the namespace, pins the doorstep image and supplies `config.yaml`; `deploy/kustomize/examples/homelab` is a complete one to copy.

| Path | Adds |
| --- | --- |
| `deploy/kustomize/base` | ServiceAccount, read-only RBAC on Argo CD Applications, ConfigMap, Deployment, Service (`http` 8080, `metrics` 9090) |
| `components/registry-credentials` | mounts the `doorstep-registry` Secret for private images |
| `components/job-gate` | `get` on Jobs, for the [`job` gate](gates.md#job) |
| `components/backup-gate` | a role that starts backups from a CronJob or CloudNativePG cluster, for the [`backup` gate](gates.md#backup); bind it per namespace |
| `components/pod-diagnostics` | a pod-reading role and `DOORSTEP_KUBE_POD_DIAGNOSTICS=true`; bind it per namespace |
| `components/pod-diagnostics-cluster-wide` | the same binding in every namespace |
| `components/staging-safety` | the [safety profile](staging.md#safety-profile) for a staging overlay: default-deny NetworkPolicies, no service account tokens, CronJobs suspended, `ClusterIP` Services |
| `components/staging-cnpg` | a staging `Cluster` recovered from the production backups with `barmanObjectStore`, and its NetworkPolicy; see [staging](staging.md#cloning-the-database) |
| `components/staging-cnpg-plugin` | the same with the Barman Cloud plugin |
| `components/staged-doorstep` | a staged copy of doorstep: `DOORSTEP_STAGED=true`, a staging database, no Secrets, cluster RBAC or service account token; see [self-hosting](self-hosting.md#staging-doorsteps-own-deploys) |
| `examples/homelab` | namespace, config, registry credentials, pod diagnostics |
| `examples/staging` | a staging overlay with the safety profile, and the staging AppProject ([staging.md](staging.md#safety-profile)) |
| `examples/self-hosted` | doorstep deploying itself ([self-hosting.md](self-hosting.md)) |
| `examples/self-hosted-staging` | the staging overlay and ApplicationSet for those self-deploys |

The base creates no Namespace, Secret, Postgres, Ingress or ServiceMonitor, and must be used from an overlay that sets `namespace:`.

## 1. Your apps' images

doorstep deploys `image.repository:<full commit sha>`. Have CI push that tag for every commit on the followed branch, for example with `docker/build-push-action` and `tags: ghcr.io/example-org/blog:${{ github.sha }}`. The deploy waits in `resolving` up to 15 minutes for the image, then fails.

## 2. GitHub App

Create one App (account or organization **Settings → Developer settings → GitHub Apps**); it serves every repository and account. To serve repositories in other accounts, see [github-app.md](github-app.md).

- **Webhook:** active, URL `https://<doorstep host>/webhooks/github`, secret from `openssl rand -hex 32`. Leave it inactive if GitHub cannot reach doorstep; the poller then finds new commits within `intake.poll_interval`.
- **Events:** Push, Check suite, Check run, Status.
- **Permissions:**

  | Permission | Access | Why |
  | --- | --- | --- |
  | Contents | Read and write | write pins to the GitOps repo; for [promoted apps](promoted-apps.md), create `deploy/<app>` branches and write commits to them; read branches and compare commits |
  | Pull requests | Read and write | `pull_request` deploy mode; [delegated merges](promoted-apps.md#merge-through-an-approver); read labels for `migrations.labels`; list open pull requests in the GitOps repo for [promoted apps](promoted-apps.md#pull-requests-and-blocks) |
  | Checks | Read | CI results |
  | Commit statuses | Read and write | CI results; gate statuses `doorstep/<app>/<phase>/<gate>`; `doorstep/<app>/blocked` on GitOps pull requests for promoted apps |
  | Deployments | Read and write | GitHub deployments per app |

- **Install** it on each account with **Only select repositories**, selecting just the GitOps and app repositories. Permissions apply to every selected repository, so keep the selection tight. doorstep narrows each token it mints to one repository and to the permissions the call needs ([github-app.md](github-app.md#permissions-are-the-same-everywhere)).
- **Generate a private key** and note the App ID or Client ID.

On a protected GitOps branch, add the App to the bypass list, or use `deploy.mode: pull_request` with **Allow squash merging** enabled. For GitHub Enterprise Server set `github.api_url` to `https://<host>/api/v3`.

## 3. Secrets

Create the `doorstep` Secret; the base mounts each key at `/etc/doorstep/secrets/<key>`:

```sh
kubectl create namespace doorstep
kubectl -n doorstep create secret generic doorstep \
  --from-literal=database-url='postgres://doorstep:CHANGE_ME@postgres.example.svc:5432/doorstep?sslmode=verify-full' \
  --from-file=github-app-private-key.pem=./doorstep.private-key.pem \
  --from-literal=github-webhook-secret='<the App webhook secret>' \
  --from-literal=slack-webhook-url='https://hooks.slack.com/services/T000/B000/XXXX'
```

`database-url` is required; the others are referenced from `config.yaml`. The database role needs `CONNECT`, and `USAGE` and `CREATE` on its schema; doorstep creates and migrates its own tables on start. If Postgres is not accepting connections yet, `doorstep serve` and `doorstep migrate` wait up to 60 seconds for it, logging `waiting for database` at `info` with the attempt and error before each retry, then exit. A wrong password or database name fails at once; a wrong host name takes the full 60 seconds to report, since it may be a Service that does not exist yet. Notification secrets and registry credentials are re-read on use; the database URL, App key and webhook secret are read at startup, so restart after changing them.

To take the URL from an operator-generated Secret instead, such as CloudNativePG's `pg-app`, patch the Deployment in your overlay:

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

For private images, also create `doorstep-registry` and add `components/registry-credentials`:

```sh
kubectl -n doorstep create secret docker-registry doorstep-registry \
  --docker-server=ghcr.io --docker-username=robot --docker-password="$GHCR_TOKEN"
```

## 4. Overlay

Copy `deploy/kustomize/examples/homelab` into your GitOps repository, then:

1. Edit `config.yaml`: `github.app_id`, your apps and notification targets ([configuration.md](configuration.md)). Check it with `doorstep config validate --config config.yaml`.
2. Point `resources` and `components` at a release, same tag everywhere: `github.com/sharpintelligence/doorstep//deploy/kustomize/base?ref=vX.Y.Z`.
3. Pin the doorstep image to that release's digest (from the release notes):

   ```yaml kubernetes
   images:
     - name: ghcr.io/sharpintelligence/doorstep
       digest: sha256:<digest>
   ```

4. `kubectl apply -k .`, or let Argo CD sync it.

`config.yaml` is generated into a hashed ConfigMap, so editing it rolls the Deployment. Check Argo CD access afterwards:

```sh
kubectl -n doorstep exec deploy/doorstep -- doorstep argocd status <app>
```

## Argo CD access

The base grants `get`, `list` and `watch` on `applications.argoproj.io` cluster-wide, because apps can name any Argo CD namespace. To restrict it to one namespace, delete the `doorstep-applications-reader` ClusterRoleBinding in your overlay and bind the ClusterRole with a RoleBinding in that namespace. Configure Argo CD's GitHub webhook too; otherwise it notices pins only when it polls (about every 3 minutes).

Outside a cluster, doorstep uses a kubeconfig only when named (`--kubeconfig`). Exec and auth-provider plugins are not supported; run `kubectl proxy` and point a kubeconfig at it.

The `job` gate needs `components/job-gate`. Retry diagnostics, and failing a deploy within a minute or two when its new pods crash-loop, need `components/pod-diagnostics` plus a RoleBinding to `doorstep-pods-reader` in each namespace your workloads run in; pod lists include container args and literal env values, so bind only what you need and keep secrets in Secrets. A binding for one namespace:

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

A `backup` gate with `cronjob` or `cnpg` needs `components/backup-gate` plus a RoleBinding to `doorstep-backup-runner` in the namespace of each CronJob or cluster it names. The role can read CronJobs and CloudNativePG clusters, create Jobs and Backups, and list and delete Backups there, which doorstep uses only to [prune its own older Backups](gates.md#backup). Creating a Job is as powerful as running a pod with that namespace's ServiceAccounts and Secrets, so bind it only where a backup lives:

```yaml kubernetes
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: doorstep-backup-runner
  namespace: blog
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: doorstep-backup-runner
subjects:
  - kind: ServiceAccount
    name: doorstep
    namespace: doorstep
```

## Exposing it

Route only the `http` port. GitHub needs just `POST /webhooks/github`, which authenticates every delivery by signature; the UI, API and `/auth/` can stay on an internal ingress. Never expose the `metrics` port.

## Sign-in and tokens

The web UI needs `server.public_url` and one identity provider in `auth` ([configuration.md](configuration.md#auth)); register `<public_url>/auth/callback` as the redirect URI. `public_url` must be the origin people type into the browser: form posts from any other origin, such as a port-forward or a second hostname, are refused.

- **OIDC** (Authentik, Authelia, Keycloak, Dex, Pocket ID): a confidential client, authorization code flow. doorstep uses PKCE, `state` and `nonce`. Authentik has no `groups` scope: set `scopes: [openid, profile, email]`. Keycloak needs a *Group Membership* mapper with claim name `groups`.
- **GitHub**: an OAuth App (simplest when roles use teams; doorstep asks for `read:org`), or doorstep's own App with a callback URL and client secret, which needs the App installed on the org and *Members: read* for org and team rules to match. Users are matched by numeric ID (`id:583231`, from `gh api users/<login> --jq .id`), never by login.

Roles, each including the ones above it:

| Role | May |
| --- | --- |
| `viewer` | read the UI and API |
| `reporter` | post `external` gate results (for CI jobs) |
| `deployer` | deploy, cancel, roll back, block, lock |
| `admin` | manage API tokens in the UI |

A merge is the approval: deploys from merges need no role, and no role can deploy or merge an unmerged commit. Only a token you list as an [approver](promoted-apps.md#merge-through-an-approver) can have doorstep merge a pull request.

API tokens for CI and the CLI are created against the database, so there is no bootstrap password:

```sh
kubectl -n doorstep exec deploy/doorstep -- doorstep token create --name ci-e2e --role reporter --expires-in 720h --actor alice
kubectl -n doorstep exec deploy/doorstep -- doorstep token revoke ci-e2e --actor alice
kubectl -n doorstep exec deploy/doorstep -- doorstep session revoke --user github:583231 --actor alice
```

The token is printed once. Give each CI job its own token, and list it in the `reporters` of the external gates it may pass.

A token that should never be seen, or that rotates, can instead be declared in [`api_tokens`](configuration.md#api_tokens) with only its SHA-256 in a mounted file.

## Check it works

Merge a pull request in one of your apps. Its deploy should appear on the app's page in the UI and in `doorstep deployments <app>`, go through `resolving`, `pinning`, `syncing` and `verifying`, and leave a pin commit in the GitOps repository. Then `doorstep rollback <app>` should re-pin the previous digest and list a block in `doorstep blocks <app>`.

## Rotating secrets

- **App private key:** generate a new key on the App, update the Secret, restart, then delete the old key. No downtime.
- **Webhook secret:** update the Secret, set the new value on the App and restart at once; redeliver any `401`s or let the poller catch up.
- **New App permissions** take effect only after each installation owner accepts them (account **Settings → GitHub Apps**).

## Upgrading

Bump the base and component `?ref=` and the image digest together, in one commit. Migrations run on start and the previous release keeps working on the migrated schema, so a rolling update and reverting the digest by one release are safe. Going back further needs a database backup. To let doorstep upgrade itself instead, see [self-hosting.md](self-hosting.md): with `gitops.pin_source_ref` it writes the `?ref=` and the digest for you on every deploy. An install that already self-hosts without it can switch by adding `pin_source_ref: true` to its app and checking that every doorstep `resources` and `components` URL has a `?ref=`; the next deploy pins them to its commit.

The startup probe allows 300 seconds for connecting and migrating; raise its `failureThreshold` in your overlay if a migration needs longer.

More than one replica is safe (they coordinate in Postgres); add a PodDisruptionBudget if you raise `replicas`.

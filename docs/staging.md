# Staging

An app with `staging.enabled: true` runs every deploy in a temporary namespace before production is pinned. After the merge and the before gates, doorstep resolves the candidate (the image digest, or for a [promoted app](#promoted-apps) the merged `main` commit), asks Argo CD for a staging environment, runs the app's staging gates against it, tears it down, and only then pins or promotes production. A candidate that fails to start, fails a migration or fails its staging gates never reaches production. Settings are in [configuration.md](configuration.md#apps); the design is [ADR 0027](decisions/0027-ephemeral-staging-before-the-prod-pin.md).

```text
queued → resolving → staging → pinning → syncing → verifying → succeeded
```

Rollbacks never stage. Manual and urgent deploys stage like any deploy. Turn staging on only once every replica runs a release that knows the `staging` state: an older release cannot read a deployment that is staging. Staging is opt-in per app. It works for image apps and [promoted apps](#promoted-apps), but not for cluster-scoped components (Argo CD, CRDs, ingress controllers, operators), which cannot run twice in one cluster: leave it off for those.

## How it works

doorstep creates nothing in the cluster for staging. For each run it commits one parameter file to a branch of the app's GitOps repository, and an ApplicationSet you own turns that file into an Argo CD Application:

1. On entering `staging`, doorstep records the run's repository and branch and commits `staging/<app>/<environment>.json` to `staging.branch` (default `doorstep-staging`, or `doorstep-staging-promoted` for a [promoted app](#promoted-apps)). It creates the branch on first use as an orphan with no files, so it never contains your production manifests. Staging commits go straight to this branch, also for apps with `deploy.mode: pull_request`. doorstep writes the file only while the run's Application does not exist; once it does, doorstep only reads it.
2. Your ApplicationSet's git files generator sees the file and creates an Application named after the environment, which deploys `staging.path` at the recorded commit, with the candidate image, into a namespace of the same name; for a promoted app the recorded commit is the candidate itself. For an app with `gitops.pin_source_ref`, it also renders the app's manifests from `source.repo` at the deployed commit.
3. doorstep waits until that Application exists, is synced and has no operation running, then evaluates `gates.staging` (default: `staging-health`, a [`health`](gates.md#health) gate on the staging Application).
4. When the gates pass, doorstep moves the deployment to `pinning` and deletes the file. The ApplicationSet deletes the Application and Argo CD prunes everything in it, the namespace included. When they fail or time out, doorstep fails the deployment and deletes the file the same way.

The environment name is `<app>-stage-<deployment id>-<nonce>`, for example `blog-stage-42-a1b2c3`, where `42` is the deployment's id, unique across apps, rather than its number in the app ([api.md](api.md#deployment-numbers)), and the nonce is six random hex characters picked when the deployment enters `staging`. Every run gets a fresh namespace, so several apps can stage at once and a run never collides with an earlier one whose namespace is still terminating. App names are limited to 37 characters so the name fits in 63.

Time in `staging` is limited by `staging.timeout` (default `30m`). It covers the ApplicationSet noticing the file, any database recovery, the sync and the staging gates. A staging gate without its own `timeout` runs until that limit.

## The parameter file

The file is data for your template, nothing else. Its fields:

| Field | Example | Meaning |
| --- | --- | --- |
| `app` | `blog` | App name. |
| `deployment` | `42` | Deployment id. |
| `environment` | `blog-stage-42-a1b2c3` | Name for the Application and the namespace. |
| `nonce` | `a1b2c3` | Random part of the name. |
| `namespace` | `blog-stage-42-a1b2c3` | Namespace to deploy into. |
| `image.repository` | `ghcr.io/example-user/blog` | `image.repository` of the app. |
| `image.digest` | `sha256:…` | Candidate digest. |
| `image.reference` | `ghcr.io/example-user/blog@sha256:…` | Both together. |
| `overlay.repository` | `example-user/homelab` | `gitops.repo` of the app. |
| `overlay.path` | `apps/blog-staging` | `staging.path` of the app. |
| `overlay.revision` | `0123…` | Commit of `gitops.branch` when the run started. |
| `source.repository` | `example-user/blog` | Repository of the deployed commit, `source.repo` of the app. |
| `source.commit` | `89ab…` | Full SHA of the app commit being deployed. |
| `source.pin_ref` | `false` | `gitops.pin_source_ref` of the app. When `true`, render the manifests from `source.repository` at `source.commit` ([below](#apps-that-pin-the-source-ref)). |
| `source.paths` | `["kubernetes/apps/ntfy"]` | `promote.paths` of a promoted app; absent for image apps. |
| `images` | `[{"repository": "registry.example.com/private/worker", "digest": "sha256:…", "reference": "…@sha256:…"}]` | All images of an app with [`images`](configuration.md#several-images-from-one-commit), or a promoted app's `promote.images`, with the digests that will be pinned; absent otherwise. |

For an [app with several images](#apps-with-several-images) the file has no `image`. For a [promoted app](#promoted-apps) it has none either; `source.repository` is the GitOps repository, `source.commit` is the merged `main` commit the promotion will carry, and `overlay.revision` is that same commit.

`overlay.repository` and `source.repository` are `owner/name`, not clone URLs: the template supplies the host and scheme (`https://github.com/{{.overlay.repository}}.git`, or your GitHub Enterprise host). `namespace` always equals `environment`; both stay in the file so templates can use either.

Fields are only ever added to the file. `source` is the newest: a file written by an earlier release has none, and a template that reads it fails on that file under `missingkey=error`. Change the template once doorstep is upgraded and no deployment is in `staging`.

Commits on the staging branch have subjects like `stage(blog): ghcr.io/example-user/blog@sha256:2222…` and `unstage(blog): …`, with `Doorstep-App`, `Doorstep-Deployment`, `Doorstep-Image` and `Doorstep-Digest` trailers. For a promoted app they read `stage(ntfy): example-user/homelab@89abcdef0123` and carry `Doorstep-App-Commit` instead of the image trailers. They are never pins.

## Setting it up

You need Argo CD's ApplicationSet controller, an AppProject that bounds what staging may create, one ApplicationSet per GitOps repository, and a staging overlay per app.

### AppProject

List the GitOps repository in `sourceRepos`, and also the repository of each app that sets `gitops.pin_source_ref` ([below](#apps-that-pin-the-source-ref)), here doorstep's own; Argo CD refuses an Application with any source its project does not permit. Allow only `*-stage-*` namespaces and no cluster-scoped resource except `Namespace`. Whitelist the namespaced kinds an app needs, so `Secret`, `ExternalSecret`, `Role` and `RoleBinding` are refused unless you add them, and also blacklist the resources that would publish hostnames, request certificates or write backups, so an overlay that forgets to remove one still cannot create it. The whitelist below is a starting point; add the kinds your overlays use. The read-only backup key of a database recovery is a `Secret` or `ExternalSecret` the project refuses by default: add exactly that kind, and give the project to no app that does not need it:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata:
  name: staging
  namespace: argocd
spec:
  sourceRepos:
    - https://github.com/example-user/homelab.git
    - https://github.com/sharpintelligence/doorstep.git
  destinations:
    - server: https://kubernetes.default.svc
      namespace: "*-stage-*"
  clusterResourceWhitelist:
    - group: ""
      kind: Namespace
  namespaceResourceWhitelist:
    - {group: apps, kind: Deployment}
    - {group: apps, kind: StatefulSet}
    - {group: apps, kind: DaemonSet}
    - {group: batch, kind: Job}
    - {group: batch, kind: CronJob}
    - {group: autoscaling, kind: HorizontalPodAutoscaler}
    - {group: policy, kind: PodDisruptionBudget}
    - {group: networking.k8s.io, kind: NetworkPolicy}
    - {group: "", kind: Service}
    - {group: "", kind: ConfigMap}
    - {group: "", kind: PersistentVolumeClaim}
    - {group: "", kind: ServiceAccount}
    - {group: postgresql.cnpg.io, kind: Cluster}
    - {group: postgresql.cnpg.io, kind: Pooler}
    - {group: barmancloud.cnpg.io, kind: ObjectStore}
  namespaceResourceBlacklist:
    - {group: networking.k8s.io, kind: Ingress}
    - {group: gateway.networking.k8s.io, kind: HTTPRoute}
    - {group: gateway.networking.k8s.io, kind: GRPCRoute}
    - {group: gateway.networking.k8s.io, kind: TLSRoute}
    - {group: gateway.networking.k8s.io, kind: TCPRoute}
    - {group: traefik.io, kind: IngressRoute}
    - {group: cert-manager.io, kind: Certificate}
    - {group: externaldns.k8s.io, kind: DNSEndpoint}
    - {group: postgresql.cnpg.io, kind: Backup}
    - {group: postgresql.cnpg.io, kind: ScheduledBackup}
```

### ApplicationSet

One ApplicationSet serves every staged image app in the repository. It reads only `staging/*/*.json` on the staging branch:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: ApplicationSet
metadata:
  name: doorstep-staging
  namespace: argocd
spec:
  goTemplate: true
  goTemplateOptions: ["missingkey=error"]
  generators:
    - git:
        repoURL: https://github.com/example-user/homelab.git
        revision: doorstep-staging
        files:
          - path: "staging/*/*.json"
          - path: "staging/doorstep/*.json"
            exclude: true
  template:
    metadata:
      name: "{{.environment}}"
      labels:
        doorstep-app: "{{.app}}"
      finalizers:
        - resources-finalizer.argocd.argoproj.io
    spec:
      project: staging
      source:
        repoURL: https://github.com/example-user/homelab.git
        targetRevision: "{{.overlay.revision}}"
        path: "{{.overlay.path}}"
        kustomize:
          namespace: "{{.namespace}}"
          images:
            - "{{.image.repository}}@{{.image.digest}}"
      destination:
        server: https://kubernetes.default.svc
        namespace: "{{.namespace}}"
      syncPolicy:
        automated:
          prune: true
          selfHeal: true
        syncOptions:
          - FailOnSharedResource=true
```

- Create it in the namespace of `argocd.namespace` of your apps; doorstep looks for the staging Application there.
- The resources finalizer makes deleting the Application delete what it deployed. Without it, environments leak.
- `FailOnSharedResource=true` makes a sync fail instead of adopting a resource another Application already manages, such as your production `Namespace`.
- Do not use `CreateNamespace=true`: Argo CD never deletes namespaces it creates that way. The overlay renders the `Namespace` itself.
- For a Helm overlay, pass `{{.image.reference}}` or `{{.image.digest}}` as a Helm parameter and set the release namespace to `{{.namespace}}` instead of the `kustomize` block.
- The `exclude` entry leaves the files of an app with its own ApplicationSet ([below](#apps-that-pin-the-source-ref)) to that one; it must come after the path it narrows. Without it, both ApplicationSets render an Application of the same name from the same file and fight over it. Drop it if no app has its own.
- The generator polls git every three minutes by default. Point the GitOps repository's webhook at the ApplicationSet controller too, or every staged deploy waits up to that long before the Application appears.

### Apps with several images

The file of an app with [`images`](configuration.md#several-images-from-one-commit) lists them all under `images` and has no `image`. The template above cannot render it, and one file it cannot render stops the controller from creating or deleting any Application of that ApplicationSet. These apps therefore default to a staging branch of their own, `doorstep-staging-images`. An app that names a `staging.branch` keeps it, so change it when you move the app to `images`. Copy the ApplicationSet under another name, set its `revision` to that branch, drop the `exclude` entry and the `images` under `kustomize`, and add the images with a patch:

```yaml
  templatePatch: |
    spec:
      source:
        kustomize:
          images:
          {{- range .images }}
            - "{{ .reference }}"
          {{- end }}
```

For an app that also sets `gitops.pin_source_ref`, put the same `range` in each source of [its template](#apps-that-pin-the-source-ref).

### The staging overlay

`staging.path` is a directory you own that composes the app's manifests for staging. It must not be `gitops.path`, which carries production credentials and hostnames. For a promoted app it must not be or lie under one of its `promote.paths`, which are copied to `deploy/<app>` and can be rendered by the prod Application. A kustomize overlay:

```yaml
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - namespace.yaml
  - ../blog/base
  - network-policy.yaml
patches:
  - path: no-ingress.yaml
```

- Render exactly one `Namespace`; the `kustomize.namespace` override in the ApplicationSet renames it to the run's namespace.
- Keep the staged copy inert with the [safety profile](#safety-profile): a default-deny NetworkPolicy, no production Secrets, no Ingress or routes, `ClusterIP` Services only, CronJobs suspended, and mail, webhooks and other outbound integrations off.
- For an app with a CloudNativePG database, declare a `Cluster` that recovers from the production backups with a read-only object store key, so the candidate's migrations run against real data. The Application, and so the staging gates, wait until the `Cluster` is ready. For a migration release, a [`backup` gate](gates.md#backup) runs in the before phase, so staging recovers from that fresh backup when it writes to the same object store. [Cloning the database](#cloning-the-database) has components for it, which compose with the safety profile.
- A `job` gate in `gates.staging` without `job.namespace` reads its Job in the staging namespace. Render a RoleBinding there that gives doorstep's ServiceAccount `get` on Jobs, or install `components/job-gate` ([install.md](install.md#argo-cd-access)).

### Safety profile

A staged copy must never act on real systems. `deploy/kustomize/components/staging-safety` in this repository covers the part a kustomize overlay can enforce; the AppProject above covers the rest of the scope. Add the component to the staging overlay, next to the app's manifests:

```yaml
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - namespace.yaml
  - ../blog/base
components:
  - https://github.com/sharpintelligence/doorstep//deploy/kustomize/components/staging-safety?ref=<commit>
```

`deploy/kustomize/examples/staging` renders it end to end, and `examples/staging/appproject.yaml` is the AppProject. The component:

- Renders `staging-default-deny`, which denies all ingress and egress for every pod in the namespace, and `staging-app-pods`, which lets pods without a `cnpg.io/cluster` label talk to pods in their own namespace and to DNS in `kube-system`. Nothing else leaves the namespace.
- Sets `automountServiceAccountToken: false` on every Deployment, StatefulSet, DaemonSet, Job and CronJob pod template and on every ServiceAccount the overlay renders, so a staged pod has no API credentials.
- Suspends every CronJob.
- Sets every Service to `type: ClusterIP`.

The patches select by kind, so they cover only what the overlay renders. Argo CD's `Rollout` and other custom workload kinds need the same patch added to your overlay. A Service that was a `NodePort` or `LoadBalancer` keeps `nodePort`, `loadBalancerIP` and similar fields, which a `ClusterIP` Service rejects: remove them in the overlay. An `ExternalName` Service keeps `externalName`, which a `ClusterIP` Service also rejects, and would point at an external host: delete such Services in the overlay.

The component does not allow the pods of a CloudNativePG database. `staging-default-deny` blocks them completely, so the database overlay must add a policy for what CloudNativePG needs in a default-deny namespace; the `staging-cnpg` and `staging-cnpg-plugin` components in [Cloning the database](#cloning-the-database) include one (`staging-cnpg-network`). Those needs are: ingress from the operator's namespace on TCP 8000, ingress from the app's pods on TCP 5432, and egress to the API server and the backup object store ([ADR 0027](decisions/0027-ephemeral-staging-before-the-prod-pin.md), decision 8).

Things the component cannot enforce, to check for each app:

- [ ] The CNI enforces NetworkPolicy. A cluster that runs k3s with `--disable-network-policy`, or a CNI that ignores policies, gives no isolation and no error.
- [ ] No pod uses `hostNetwork: true`, which bypasses NetworkPolicy.
- [ ] DNS is the one egress path left open: a staged pod can still resolve names, so a hostile or buggy workload can leak data through DNS queries.
- [ ] The overlay renders no bare `Pod` or `ReplicaSet`, and no custom workload kind the patches skip. Pods an operator creates, such as CloudNativePG instances, are not touched by the token setting.
- [ ] The Namespace the overlay renders is the run's. Argo CD checks `destinations` against namespaced resources, not against the name of a cluster-scoped `Namespace`, so rely on the ApplicationSet's `kustomize.namespace` override and `FailOnSharedResource`, and review overlays that render a `Namespace` of their own.
- [ ] The example overlay deletes the base's `ClusterRole` and `ClusterRoleBinding`; an overlay must not render cluster-scoped RBAC, which the AppProject refuses.

- [ ] Mail, webhook, chat and other outbound integrations are off or point at nothing in the staging configuration. The component blocks the traffic, but an app that fails when a send fails will never go healthy.
- [ ] Notification targets, payment, analytics and OAuth callbacks use test credentials or are disabled.
- [ ] No Secret copied from production is in the overlay. The only credential taken from production is the read-only key of the backup object store.
- [ ] The app does not start schedulers of its own, such as in-process cron, that act on external systems.
- [ ] The overlay removes `Ingress`, route, `Certificate` and `DNSEndpoint` resources from the composed manifests where it can; the AppProject blacklist refuses them regardless.
- [ ] The database is the recovered `Cluster` and no connection string points at the production instance.
- [ ] For doorstep itself, nothing makes it write to GitHub, Argo CD or the GitOps repository, or claim work from the production database.

### Cloning the database

For an app on CloudNativePG, the staging `Cluster` bootstraps from the production backups, so the candidate's migrations run against real data. doorstep does not create the `Cluster`: your staging overlay does, and doorstep only observes it through the Application's health. Two components in `deploy/kustomize/components` are a starting point; copy them into your overlay repository and replace the placeholders.

| Component | Recovery source |
| --- | --- |
| `staging-cnpg` | `barmanObjectStore` in `externalClusters`, the in-tree Barman integration |
| `staging-cnpg-plugin` | the Barman Cloud plugin: an `ObjectStore` plus `plugin` in `externalClusters` |

Each adds a `Cluster` named `app-db` with `bootstrap.recovery` and no source of writes, and the NetworkPolicy `staging-cnpg` (from `staging-cnpg-network`, which both include). Add one to the overlay's `components` and patch the `Cluster` to match your production one:

```yaml
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - namespace.yaml
  - ../blog/base
  - network-policy.yaml
  - backup-reader-secret.yaml
components:
  - ../components/staging-cnpg
patches:
  - target: {kind: Cluster, name: app-db}
    patch: |-
      - op: replace
        path: /spec/externalClusters/0/barmanObjectStore/destinationPath
        value: s3://homelab-backups/
      - op: replace
        path: /spec/externalClusters/0/barmanObjectStore/serverName
        value: blog-db
```

What to replace:

- `destinationPath`, `endpointURL` and `serverName` name the production backup location and the production `Cluster`'s name in it. Rename the staging `Cluster`, and set `instances` and `storage`, to what the app's database settings expect.
- `staging-backup-reader` is the `Secret` holding `ACCESS_KEY_ID` and `ACCESS_SECRET_KEY`. It must hold a read-only key for the backup bucket. Each run has a new namespace, so it cannot be created ahead: render it from a source that is not bound to one namespace, such as an ExternalSecret against a ClusterSecretStore or a cluster-wide sealed secret.
- The NetworkPolicy `staging-cnpg` selects the pods labelled `cnpg.io/cluster`, which includes the recovery Job's pod. It admits the operator (namespace `cnpg-system`, pods `app.kubernetes.io/name: cloudnative-pg`) on TCP 8000 and 5432, admits and reaches the cluster's own pods on 8000 and 5432 so that `instances` above 1 replicate, admits the namespace's pods on 5432, and lets the cluster pods out to DNS, the Kubernetes API server and the object store. Replace the placeholder `192.0.2.10/32` (API server, port 6443) and `192.0.2.20/32` (object store, port 9000) with the real addresses. The API server rule is an `ipBlock` because on k3s the `kubernetes` Service address is translated before the policy is checked, so a namespace selector does not match it. For an object store inside the cluster, such as MinIO, replace the `ipBlock` with a `namespaceSelector` and `podSelector` for its pods and the pod port.
- The second NetworkPolicy, `staging-cnpg-clients`, lets every pod in the namespace reach the database pods on 5432. Egress to DNS is not in it: it comes from the [safety profile](#safety-profile)'s `staging-default-deny` and `staging-app-pods`, which allow DNS and the namespace's own pods. Policies add up, so the profile and these two compose, with `staging-app-pods` skipping the pods labelled `cnpg.io/cluster` that `staging-cnpg` covers; the staged app can then reach its database and nothing else.
- `serverName` under `externalClusters` is the production `Cluster`'s name in the object store: recovery must read that path, so it stays the production name. A `Cluster` archives to a path named after its own `metadata.name` unless an archiving stanza sets `serverName`, so if one is added by mistake, give it a staging-specific `serverName` such as `app-db-staging` to keep it off the production path. The read-only key remains the guarantee.

What the clone does:

- Recovery replays the latest base backup and every archived WAL segment to the end, with no `recoveryTarget`. The `Cluster` has no `backup` stanza, no plugin with `isWALArchiver` and no `ScheduledBackup`, so it archives nothing; with the read-only key, one added by mistake fails instead of writing to the production location.
- The Application stays `Progressing` until the `Cluster` is ready, and `staging-health` stays pending until then. That time counts against `staging.timeout` (default `30m`), so raise it when recovering a large database or a long WAL tail takes longer. It also proves your backups restore.
- Recovery that fails, because no backup exists, the key is refused or the object store is unreachable, usually leaves the `Cluster` `Progressing` rather than `Degraded`, so the deploy fails when `staging.timeout` runs out. The failure reason then says what was last seen, for example `staging blog-stage-42-a1b2c3 did not pass its staging gates within 30m0s; last seen: staging-health: waiting for Argo CD Application argocd/blog-stage-42-a1b2c3: sync Synced, health Progressing: Cluster Is Not Ready`. The cause is in the logs of the recovery Job's pod in the staging namespace, which `kubectl -n <environment> logs -l cnpg.io/cluster=<name>` shows while the namespace exists.
- When the release carries migrations, the `backup` gate runs before staging, so staging recovers from that fresh backup if the receiver writes to the same object store.

Caveats:

- The environment holds a copy of production data for the length of the run. Keep the namespace isolated as above, and keep real credentials, outbound integrations and mail out of the staged app.
- Recovery time grows with the size of the database and the WAL since the last base backup.
- For backups that are volume snapshots, recover from a snapshot instead; the recovery source is the overlay's choice.
- The AppProject refuses `Backup` and `ScheduledBackup`. `ObjectStore` stays allowed because the plugin variant needs one; its credentials must be the read-only key.

### Apps that pin the source ref

With [`gitops.pin_source_ref`](configuration.md#pinning-the-source-ref), production takes the app's manifests from `source.repo` through a remote `?ref=` that every pin sets to the deployed commit. A staging run starts before the pin, so at `overlay.revision` that `?ref=` still names the previous deploy's commit, and Argo CD cannot change a remote ref inside an overlay. A staging overlay that composed the manifests through the same remote URL would stage the new image against the old manifests. For these apps the file sets `source.pin_ref`, and the template renders the manifests itself, from `source.repository` at `source.commit`, as a second source of the Application.

Give such an app its own ApplicationSet, exclude its files from the shared one as shown [above](#applicationset), and add its repository to the AppProject's `sourceRepos`. If that repository is private, register credentials for it in Argo CD as for the GitOps repository. For doorstep's own install, whose overlay takes `deploy/kustomize/base` from `sharpintelligence/doorstep`:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: ApplicationSet
metadata:
  name: doorstep-staging-doorstep
  namespace: argocd
spec:
  goTemplate: true
  goTemplateOptions: ["missingkey=error"]
  generators:
    - git:
        repoURL: https://github.com/example-user/homelab.git
        revision: doorstep-staging
        files:
          - path: "staging/doorstep/*.json"
  template:
    metadata:
      name: "{{.environment}}"
      labels:
        doorstep-app: "{{.app}}"
      finalizers:
        - resources-finalizer.argocd.argoproj.io
    spec:
      project: staging
      destination:
        server: https://kubernetes.default.svc
        namespace: "{{.namespace}}"
      syncPolicy:
        automated:
          prune: true
          selfHeal: true
        syncOptions:
          - FailOnSharedResource=true
  templatePatch: |
    spec:
      sources:
        {{- if .source.pin_ref }}
        - repoURL: https://github.com/{{.source.repository}}.git
          targetRevision: "{{.source.commit}}"
          path: deploy/kustomize/base
          kustomize:
            namespace: "{{.namespace}}"
            images:
              - "{{.image.repository}}@{{.image.digest}}"
            patches:
              - target: {kind: Deployment, name: doorstep}
                patch: |-
                  - op: add
                    path: /spec/template/spec/containers/0/env/-
                    value: {name: EXAMPLE_STAGING_SETTING, value: "true"}
        {{- end }}
        - repoURL: https://github.com/{{.overlay.repository}}.git
          targetRevision: "{{.overlay.revision}}"
          path: "{{.overlay.path}}"
          kustomize:
            namespace: "{{.namespace}}"
            images:
              - "{{.image.repository}}@{{.image.digest}}"
```

- `targetRevision` of the manifests is the commit being deployed, the same one the pin will write into `?ref=`, so staging runs exactly what production will.
- The staging overlay then holds only what staging adds: the `Namespace`, the NetworkPolicy, the recovered database `Cluster`, the staging configuration and the RoleBinding for a `job` gate. It must not take the manifests from `source.repo` itself.
- The patch shown is a placeholder: replace it with the app's own staging changes. For doorstep, start the staged pod with `serve --staged` (or `DOORSTEP_STAGED=true`; [configuration.md](configuration.md), [ADR 0027](decisions/0027-ephemeral-staging-before-the-prod-pin.md), decision 11); `components/staged-doorstep` does that and more, and [Staging doorstep's own deploys](self-hosting.md#staging-doorsteps-own-deploys) is the complete setup. Staged mode runs no worker, intake, poller, staging sweep, mirrors or notifier, so it never deletes the parameter file of the run that stages it, and it refuses writes with `403`. It opens no connection to a sign-in provider, so interactive sign-in is off in the staged copy and only API tokens recovered with the database work. A GitHub webhook secret set without the GitHub App is ignored.
- A patch in the overlay cannot reach resources of the other source. Changes to what the manifests render, such as arguments, configuration and Secret references, go in that source's `kustomize.patches`, which belong to this app's ApplicationSet.
- When both sources render the same resource, Argo CD keeps the one from the last source, the overlay, and reports a `RepeatedResourceWarning`. Prefer patches, because kustomize appends a hash to generated ConfigMap and Secret names, so a whole replacement from the overlay does not match them.
- `templatePatch` needs Argo CD 2.10 or later. With `source.pin_ref` false the patch renders the overlay as the only source, so turning `gitops.pin_source_ref` off needs no template change.

### Promoted apps

For a [promoted app](promoted-apps.md) the candidate is the merged `main` commit, not a digest. When the deployment enters `staging`, doorstep has already read that commit's content and checked blocks; the parameter file names the commit in `source.commit` and `overlay.revision` and the app's paths in `source.paths`. Your template renders the staging overlay from the GitOps repository at that commit, so the staged manifests are exactly the ones the promotion commit will carry to `deploy/<app>`. That commit is written only after the staging gates pass. Rollbacks never stage.

The overlay lives in the GitOps repository and composes the app's paths with relative references:

```yaml
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - namespace.yaml
  - ../../apps/ntfy
components:
  - https://github.com/sharpintelligence/doorstep//deploy/kustomize/components/staging-safety?ref=<commit>
patches:
  - path: no-ingress.yaml
```

The file has no `image`, so the image apps' template above fails on it under `missingkey=error`, and one file the ApplicationSet controller cannot render stops it from creating or deleting any Application of that ApplicationSet: every image app's staging run on the branch would time out, and torn-down runs would keep their namespaces. Promoted apps therefore default to their own staging branch, `doorstep-staging-promoted`, watched by an ApplicationSet of their own:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: ApplicationSet
metadata:
  name: doorstep-staging-promoted
  namespace: argocd
spec:
  goTemplate: true
  goTemplateOptions: ["missingkey=error"]
  generators:
    - git:
        repoURL: https://github.com/example-user/homelab.git
        revision: doorstep-staging-promoted
        files:
          - path: "staging/*/*.json"
  template:
    metadata:
      name: "{{.environment}}"
      labels:
        doorstep-app: "{{.app}}"
      finalizers:
        - resources-finalizer.argocd.argoproj.io
    spec:
      project: staging
      source:
        repoURL: https://github.com/{{.source.repository}}.git
        targetRevision: "{{.source.commit}}"
        path: "{{.overlay.path}}"
        kustomize:
          namespace: "{{.namespace}}"
      destination:
        server: https://kubernetes.default.svc
        namespace: "{{.namespace}}"
      syncPolicy:
        automated:
          prune: true
          selfHeal: true
        syncOptions:
          - FailOnSharedResource=true
```

- `targetRevision` is a commit of `main`, never `deploy/<app>`: staging runs the change before it is promoted.
- An app with [`promote.images`](configuration.md#images-built-in-the-gitops-repository) has `images` in its file: the digests the promotion will write, which `main`'s manifests at that commit don't carry yet. Apply them as kustomize image overrides; `hasKey` keeps files without images rendering under `missingkey=error`:

  ```yaml
  templatePatch: |
    {{- if hasKey . "images" }}
    spec:
      source:
        kustomize:
          images:
          {{- range .images }}
            - "{{ .reference }}"
          {{- end }}
    {{- end }}
  ```

  An override reaches only images the overlay renders through kustomize; an image pinned in Helm values needs the template to pass the reference as a Helm parameter instead.
- To put a promoted app's files on the image apps' branch instead, by setting its `staging.branch` to `doorstep-staging`, first add an `exclude: true` entry for `staging/<app>/*.json` after the shared ApplicationSet's `staging/*/*.json` and give this ApplicationSet a second git generator on `doorstep-staging` for the same path, and only then enable staging for the app. Keep the two lists in step for every promoted app.
- For a chart vendored in the repository, render the overlay with kustomize's `helmCharts` from a path relative to it, or replace `source` with a `templatePatch` whose sources are the chart path and a `ref:` source for value files, both at `{{.source.commit}}`, with the release namespace set to `{{.namespace}}`. `source.paths` lists the app's paths for such templates (`{{index .source.paths 0}}`).
- Charts often render cluster-scoped RBAC, CRDs or webhooks. Remove them in the overlay: the AppProject refuses them, and a second copy would collide with production's. An app that cannot run without its cluster-scoped resources, such as an operator, a CRD bundle, Argo CD or an ingress controller, cannot stage; leave `staging.enabled` off for it.
- The staging Application reads `main` directly. That does not bypass doorstep: nothing in the staging namespace serves production, and the namespace is deleted when the run ends.

### GitHub

The GitHub App already has contents write on the GitOps repository, which covers creating the staging branch and its files. If a ruleset covers every branch of that repository, exempt the staging branch.

`staging.branch` must belong to one doorstep installation. The sweep deletes every file on it that this installation's database does not know as a live run, so two installations sharing a GitOps repository need different staging branches. Configuration validation refuses a staging branch that is another app's `gitops.branch`, or a promoted app's `source.branch`, in the same repository, or that is under `deploy/` or `doorstep/`.

## Freezes

A freeze does not stop a staging run, but it stops the pin after it. Once the staging gates have passed, doorstep evaluates `staging-lock`, a `lock` gate it adds to every staged app. While a freeze covers the app, it is pending: the environment is torn down, the deployment stays in `staging` holding its place in the queue, and `staging.timeout` no longer applies. When the freeze is lifted, the deployment pins without staging again. If it shares its Argo CD Application with other apps, a held deployment does not stop their deploys, and once the freeze is lifted it pins only when none of them is in flight; until then `staging-lock` stays pending and names the deployment it waits for ([configuration.md](configuration.md#apps-that-share-an-application)). The check and the move to `pinning` happen together, so once `doorstep lock` succeeds no deployment it covers is pinned from staging. A rollback can still take over from a held deployment.

## When staging fails

A failure in `staging` fails the deployment before anything is pinned: production is untouched, nothing is rolled back and no block is created. The next merge or a [manual deploy](operating.md#deploys) tries again with a fresh run. The failure reason names the gate or the limit that ran out, and for a timeout what was still pending, and the staging gates' results stay on the deployment page and as `doorstep/<app>/staging/<gate>` commit statuses; a staging gate still pending when another one failed ends as `not_evaluated` and its status is set to `error` with `Not evaluated: deployment failed` ([gates.md](gates.md#how-gates-behave)).

## Cleanup

Every way out of `staging` deletes the run's file, on the branch recorded when the run started: passing, failing, timing out, a freeze hold, `doorstep cancel`, and a rollback taking over. A sweep is the backstop: on startup and every five minutes, one replica lists the files on every configured staging branch and on every branch a run used in the last day, and deletes each one whose deployment is not still staging with that nonce, for example after a crash, a database restore, an app removed from the configuration or staging turned off. While doorstep is down, environments stay up; delete a file from the staging branch by hand to tear one down without doorstep. While doorstep runs, a deleted file of a live run makes its Application disappear, and doorstep commits the file again; cancel the deployment to stop the run instead.

## Troubleshooting

| Symptom | Likely cause |
| --- | --- |
| Deploy waits in `staging`, then fails after `staging.timeout` with no gate results | The Application never appeared or never synced: check the ApplicationSet's status and generator (branch name, `staging/*/*.json`), the AppProject destinations, and generator latency. |
| The staging Application shows `FailOnSharedResource` errors | The overlay renders something another Application manages, often the production `Namespace`. Render a separate one. |
| `staging-health` stays pending on `Progressing` | Something in the namespace never becomes healthy, often a database recovery that keeps failing or a `LoadBalancer` Service. |
| The staged environment runs the new image with the previous manifests | The app sets `gitops.pin_source_ref` and its staging overlay takes the manifests through a remote `?ref=`, which still names the previous deploy. Render them from `source.commit` instead ([Apps that pin the source ref](#apps-that-pin-the-source-ref)). |
| Namespaces named `<app>-stage-…` linger | The Application lost its resources finalizer, or a finalizer inside the namespace is stuck. Delete the file if it is still on the staging branch, then the namespace. |

# Installing the connector

This guide walks a customer administrator through deploying the mkonnect connector inside their
network and confirming it has connected to the Memento platform. Once it is running, follow the
[Setup guide](setup.md) to make your internal tools reachable.

For a conceptual overview and the full environment-variable reference, see the [README](../README.md).

## Before you start

### System requirements

The connector is deliberately lightweight. A single instance needs:

- **A runtime:** Docker Engine, or a Kubernetes cluster with Helm 3.8+ (OCI support). The image is
  distroless and runs as a non-root user (uid 65532).
- **CPU architecture `linux/amd64`.** The published image is amd64-only. On an arm64 host (for
  example Apple Silicon) it runs under emulation — Docker Desktop's Rosetta/qemu — which works for
  evaluation but is not recommended for production; run it on an amd64 host there. In a Kubernetes
  cluster that also has nodes of another architecture, keep the connector on amd64 nodes with the
  chart value `nodeSelector` (`kubernetes.io/arch: amd64`); on the Helm command line, add
  `--set 'nodeSelector.kubernetes\.io/arch=amd64'`. The option is available in chart versions
  released after `0.3.9`. If you set it on a connector that already runs on another node, the new pod
  can wait forever for the volume, which can be attached to one node at a time. To avoid that, set
  `strategy.type` to `Recreate` in the same upgrade (see the volume requirement below). If an upgrade
  is already waiting, stop the old pod and start the new one: run
  `kubectl scale deployment/mkonnect --namespace "$NAMESPACE" --replicas=0`, then the same command
  with `--replicas=1`. If your storage ties a volume to one zone, that zone needs an amd64 node.
- **Modest CPU and memory.** The Helm chart defaults to a `100m` CPU / `64Mi` memory request and a
  `500m` CPU / `128Mi` memory limit — enough for its handful of concurrent in-flight requests.
  Tune these in [`charts/mkonnect/values.yaml`](../charts/mkonnect/values.yaml).
- **A small persistent volume** for the connector's private key and local credential store (a
  Docker volume, or a `PersistentVolumeClaim`; the chart default is `1Gi`, though it uses far
  less). The connector makes the key at registration and uses it on every reconnect; losing it means
  re-registering. The volume must support file locks
  (`flock`) and flushing a directory to disk (`fsync`), which local disks and the usual block-storage
  classes do. The chart's volume is `ReadWriteOnce`, so it can be attached to one node at a time.
  If an updated pod can start on another node, set the chart value `strategy.type` to `Recreate`
  (`--set strategy.type=Recreate`), which stops the old pod before the new one starts; otherwise the
  update can wait forever for the volume. The connector is disconnected for that short time. The
  option is available in chart versions released after `0.3.9`. If Kubernetes rejects the change on an
  existing Deployment because `rollingUpdate` may not be specified (possible with server-side apply),
  run this once, then upgrade again:
  `kubectl patch deployment/mkonnect --namespace "$NAMESPACE" --type=merge -p '{"spec":{"strategy":{"type":"Recreate","rollingUpdate":null}}}'`.
- **Outbound HTTPS (443) only.** The connector dials *out* to the Memento Bridge Gateway (`wss://`)
  and to Memento's container registry. It never accepts inbound connections, so no inbound firewall
  rules or port-forwarding are required. It also needs outbound access to whichever internal tools
  you want to bridge (e.g. Jenkins, Prometheus) on their own ports. Allow these destinations by
  **host name**, not by IP address: the addresses behind them can change without notice. The
  gateway is the host of your Gateway URL. The registry is `public.ecr.aws`, which redirects each
  image layer download to a CloudFront host (a `*.cloudfront.net` name that can also change), so
  allow that too. If your allow-list cannot include it, copy the image and the chart into a
  registry you run and point `image.repository` at your copy.

**Running several tools through one connector.** A single connector can bridge many tools at once —
each is just another plugin name in its registry and credential store — and its footprint is driven
by concurrent request volume and payload size, not by how many tools are configured. **Prefer one
connector for all of your tools** rather than one per tool; run separate connectors only when your
tools sit in different network zones (each connector must be able to reach its tools' base URLs) or
you want their credentials kept isolated. Two limits apply to a connector regardless of how many
tools it serves:

- **Concurrency.** A connector serves up to four in-flight requests at a time (the `128Mi` memory
  limit is sized for this); heavier parallel load queues behind them rather than using more memory.
- **Response size.** Each request and response body is capped at 32 MiB. A tool that can return
  large payloads — a broad log or search query, for instance — may exceed this and receive a `502`;
  scope or paginate such queries to stay under the cap.

### What you'll collect from the Memento portal

Open the Memento portal, go to **Integrations → On-Prem Connector**, and note the values below.
The tab is shown to users with the **Account owner** or **Security admin** role, or the **Project
owner** role on that project, once the project has an integration that can run on-prem; they can
issue the registration token and see the install values. If you do not see it, first check that the
project has such an integration; otherwise ask someone with one of those roles to issue the token,
or ask Memento to give you one of those roles. If the tab shows an **Install with a values file**
section, it gives these values as a ready values file, with the token taken from an existing Secret;
see [Taking the token from an existing Secret (GitOps)](#taking-the-token-from-an-existing-secret-gitops).

| Value | Used as | Notes |
|---|---|---|
| Gateway URL | `GATEWAY_URL` | Copy it **exactly** from the portal; do not construct it from an example URL. |
| Connector ID | `CONNECTOR_ID` | a UUID identifying this connector |
| Registration token | `REGISTRATION_TOKEN` (or `REGISTRATION_TOKEN_FILE`, a path to a file holding it) | **one-time**, expires in 24h — used only on first start |
| Release ID / chart version | `RELEASE_ID` (Docker) / `CHART_VERSION` (Helm), both optional | **Not needed:** without one, you get the newest release. Set one only to pin a release; see [Choosing a release](#choosing-a-release). |

The registration token is a one-time secret. It is consumed on first startup; after that the
connector authenticates with its private key and the token is no longer needed.
Memento gets only the public key; see [The connector's key](setup.md#the-connectors-key).

`REGISTRATION_TOKEN_FILE` is an alternative to `REGISTRATION_TOKEN`: an absolute path to an
owner-only file (group read allowed, no "other" access) that holds the token. When it is set, the
file is used and `REGISTRATION_TOKEN` is ignored. If the file is missing or unreadable, startup fails
rather than falling back, so once the connector has registered, keep the file in place or unset
`REGISTRATION_TOKEN_FILE` before deleting it. On Kubernetes, mount the `Secret` with `defaultMode`
`0440` or `0400` and set the pod `fsGroup`; the default `0644` is rejected. The Helm chart does
this for you when you point it at an existing Secret; see
[Taking the token from an existing Secret (GitOps)](#taking-the-token-from-an-existing-secret-gitops).

> **Security note:** `GATEWAY_URL` must be `wss://` (TLS). The connector refuses a plaintext
> `ws://` gateway unless you explicitly set `ALLOW_INSECURE_GATEWAY=true` *and* the host is
> loopback — an escape hatch intended only for local development.

### Set your values once

The commands in this guide read your values from shell variables, so you can copy them as
written: a value you have to type into a command itself, such as `<gateway-url>`, would be read by
the shell as input redirection and the command would fail. Set the variables first, in the Bash or
Zsh session you will run the commands from. (If you use Zsh, run `setopt interactivecomments` once
first, so that the `#` comments in the commands are ignored as they are in Bash.)

```bash
# The Gateway URL from the portal, copied exactly. It starts with wss://
GATEWAY_URL=''
# The Connector ID from the portal.
CONNECTOR_ID=''
# Kubernetes only: the namespace for the connector. Any name you choose.
NAMESPACE=mkonnect
```

A command that needs `GATEWAY_URL` or `CONNECTOR_ID` stops with a message while the variable is
empty, instead of running with a missing value. Read that message and fix it before you continue: in
Bash, the rest of a pasted block still runs after a failed guard. The variables last only for the current shell session: if you open a new
one for a later step (verifying, removing the token, upgrading), set `NAMESPACE` again first,
because a `helm` or `kubectl` command with an empty namespace silently uses your current context's
namespace.

### Choosing a release

You do not need to choose one. Without a pin, the commands below install the newest published
release:

- **Docker** uses the image tag `latest`, which is the newest published release (see
  [Moving the latest tag](../RELEASING.md#moving-the-latest-tag) for how it is kept current and
  how to check it).
- **Helm** installs the newest chart, whose default image tag is its own `appVersion` (the release
  ID), so the chart version selects the matching image.

Pin a release only if you want a specific one. Releases are listed on the
[GitHub Releases page](https://github.com/memento-knowledge/mkonnect/releases), and each has a
`release-metadata.json` file that gives its release ID (`YYYYMMDD.n`) and its Helm chart version.
To pin, uncomment and fill in the variable you need before running a command. The Docker commands
use `RELEASE_ID` as the image tag; for Helm, add `--version "${CHART_VERSION:?set CHART_VERSION}"`
to the command:

```bash
# Docker: the release ID.
# RELEASE_ID=YYYYMMDD.n
# Helm: the chart version of that release.
# CHART_VERSION=X.Y.Z
```

**For production, pin by digest.** `latest` moves with every release, so the same command run on
two days can start different versions. Each release's `release-metadata.json` records the digest
of its images. Fetch the file of the newest release, or of the release you set in `RELEASE_ID`, and
read the connector image's digest:

```bash
curl -fsSL -o release-metadata.json \
  https://github.com/memento-knowledge/mkonnect/releases/latest/download/release-metadata.json
# or, for the release in RELEASE_ID instead of the newest:
# curl -fsSL -o release-metadata.json "https://github.com/memento-knowledge/mkonnect/releases/download/${RELEASE_ID:?set RELEASE_ID}/release-metadata.json"
IMAGE_DIGEST=$(jq -r '.connector_image_digest // empty' release-metadata.json)
printf '%s\n' "$IMAGE_DIGEST"
```

Then use `public.ecr.aws/h2a8k0r3/memento-connector@$IMAGE_DIGEST` as the image in the Docker
commands instead of the tag form. The Helm chart selects the connector image by release ID (the
chart's `appVersion`, or `image.tag`) and has no digest setting for it, so with Helm the pin is the
chart version, `CHART_VERSION`.

To see which release is running: with Docker, the `docker logs mkonnect` start line shows
`version=…`; with Helm, `helm list --namespace "$NAMESPACE"` shows the chart version and the
release ID (`APP VERSION`). Helm commands that only change a value (removing the token, adding a
tool) read the installed chart version from `helm list` themselves, so that they do not move the
release to a newer chart by accident; do not rely on an old `CHART_VERSION` from earlier in a shell
session, which is only for the release you want to install or move to.
## Option A — Docker

Create a named volume for the key, then start the connector. Without `RELEASE_ID` it uses the
newest release (see [Choosing a release](#choosing-a-release)). Keep the one-time registration
token in a temporary, owner-only environment file rather than putting it in your shell history. Run
this snippet from Bash or Zsh, after [setting your values](#set-your-values-once):

```bash
umask 077
mkonnect_config_dir="${XDG_CONFIG_HOME:-$HOME/.config}/mkonnect"
mkdir -p "$mkonnect_config_dir"
chmod 700 "$mkonnect_config_dir"
mkonnect_image=public.ecr.aws/h2a8k0r3/memento-connector:${RELEASE_ID:-latest}
# To pin by digest instead (IMAGE_DIGEST from "Choosing a release"):
# mkonnect_image=public.ecr.aws/h2a8k0r3/memento-connector@${IMAGE_DIGEST:?set IMAGE_DIGEST}

# The guard comes first: if a value is empty, the env file is not written at all.
: "${GATEWAY_URL:?set GATEWAY_URL from the portal}" "${CONNECTOR_ID:?set CONNECTOR_ID from the portal}" &&
cat > "$mkonnect_config_dir/mkonnect.env" <<EOF
GATEWAY_URL=$GATEWAY_URL
CONNECTOR_ID=$CONNECTOR_ID
KEY_FILE=/data/key
# Optional unauthenticated internal tools belong here so upgrades and restarts keep them:
# PLUGIN_PROMETHEUS=http://prometheus.internal:9090
EOF

: > "$mkonnect_config_dir/registration.env"
chmod 600 "$mkonnect_config_dir/registration.env"
printf 'Paste registration token: ' >&2
IFS= read -r -s REGISTRATION_TOKEN
```

Enter the token at the prompt, then run the rest (a separate block, so that pasting cannot feed it to the prompt):

```bash
printf '\n' >&2
printf 'REGISTRATION_TOKEN=%s\n' "$REGISTRATION_TOKEN" > "$mkonnect_config_dir/registration.env"
unset REGISTRATION_TOKEN

docker volume create mkonnect-data

docker run -d --name mkonnect --restart unless-stopped --pull always \
  -v mkonnect-data:/data \
  --env-file "$mkonnect_config_dir/mkonnect.env" \
  --env-file "$mkonnect_config_dir/registration.env" \
  "$mkonnect_image"
```

If mkonnect must reach a service running on the Docker host, see [Reaching a tool from
Docker](setup.md#reaching-a-tool-from-docker) before starting it; Linux Docker requires an
additional `--add-host` flag on both `docker run` commands.

The image is a distroless, non-root, statically linked binary. The `-v mkonnect-data:/data`
volume is where the private key (`/data/key`) and the local credential store
(`/data/credentials.json`) live, so both survive container restarts and upgrades. Encrypt the disk
that holds the volume, and limit who can read it and its backups.

Put unauthenticated `PLUGIN_<NAME>` entries in `mkonnect.env` as shown above; authenticated tools
are configured after startup — see the [Setup guide](setup.md). This retained owner-only file keeps
the gateway settings and every persistent plugin setting together for restarts and upgrades.

## Option B — Kubernetes (Helm)

The chart is published as an OCI artifact, and Helm installs the newest one when you give no
`--version` (see [Choosing a release](#choosing-a-release) to pin one instead). The registration
token is a secret, so read it without echoing and pass it by file rather than `--set` (which would
land in your shell history and the process list). Run this snippet from Bash or Zsh, after
[setting your values](#set-your-values-once):

```bash
umask 077
mkonnect_config_dir="${XDG_CONFIG_HOME:-$HOME/.config}/mkonnect"
mkdir -p "$mkonnect_config_dir"
chmod 700 "$mkonnect_config_dir"
: > "$mkonnect_config_dir/registration.token"
chmod 600 "$mkonnect_config_dir/registration.token"
printf 'Paste registration token: ' >&2
IFS= read -r -s REGISTRATION_TOKEN
```

Enter the token at the prompt, then run the rest (a separate block, so that pasting cannot feed it to the prompt):

```bash
printf '\n' >&2
printf %s "$REGISTRATION_TOKEN" > "$mkonnect_config_dir/registration.token"
unset REGISTRATION_TOKEN

helm upgrade --install mkonnect oci://public.ecr.aws/h2a8k0r3/mkonnect \
  --namespace "${NAMESPACE:?set NAMESPACE}" --create-namespace \
  --set-file config.registrationToken="$mkonnect_config_dir/registration.token" \
  --set image.repository=public.ecr.aws/h2a8k0r3/memento-connector \
  --set config.gatewayUrl="${GATEWAY_URL:?set GATEWAY_URL from the portal}" \
  --set config.connectorId="${CONNECTOR_ID:?set CONNECTOR_ID from the portal}"
```

To install a specific release instead, add `--version "${CHART_VERSION:?set CHART_VERSION}"` to this command, for
example after the `--namespace` line. The image tag then follows that chart's `appVersion`; do not
also set `image.tag`.

The chart writes `registrationToken`, `gatewayUrl`, and `connectorId` into a Kubernetes `Secret`
(the token only when it does not come from
[an existing Secret](#taking-the-token-from-an-existing-secret-gitops)), and provisions a `PersistentVolumeClaim` so the private key survives pod restarts. See
[`charts/mkonnect/values.yaml`](../charts/mkonnect/values.yaml) for all options (resources,
storage class, update strategy, node selector, plugins, service account).

Keep the owner-only token file until [the portal confirms the connector is connected](#verify-the-connection).
If installation fails, it remains outside your checkout so you can retry without re-entering it;
the `upgrade --install` command is safe to rerun after correcting the failure, as long as you rerun
it with the same `--namespace`.

> **Warning: a release with git-sync.** Once you have enabled the [git-sync add-on](git-sync.md) in
> this release, do not rerun the command above as written: without `--reset-then-reuse-values` it
> resets `gitSync.enabled` to `false`, and Helm deletes the git-sync Deployment and its volume,
> which holds that connector's signing key and all mirrors. Upgrade such a release as described in
> the [git-sync Helm notes](git-sync.md#option-b-kubernetes-helm).

### Use one namespace for every command

Every `helm` and `kubectl` command for Kubernetes in this guide and the [Setup guide](setup.md)
carries `--namespace "$NAMESPACE"` (or `-n "$NAMESPACE"`). `NAMESPACE` is the variable you set in
[Set your values once](#set-your-values-once): use the same namespace every time, and set the
variable again in any new shell. `--create-namespace` creates the namespace if it does not exist
and needs permission to create namespaces; leave it out if the namespace already exists.

Without the flag, a command acts on whatever namespace your current kubeconfig context points at.
Helm tracks each release inside a namespace, so `helm upgrade --install` run from a different
namespace can create a second release instead of upgrading the existing one, and `kubectl` run from
a different namespace does not find the connector's Deployment, volume claim or Secrets. A Secret
you create for the connector (such as the [credential Secret](setup.md#mounting-a-secret-as-the-credential-file-kubernetes))
must be in the release's namespace, because a pod can mount only Secrets from its own namespace.

The chart sets no namespace on its objects, so everything it creates lands in the release's
namespace, and it creates no `Role` or `ClusterRole`. Installing needs permission to create the
chart's objects (a `ServiceAccount`, `Secret`, `PersistentVolumeClaim` and `Deployment`, plus
git-sync's objects if you enable it) in that namespace, and Helm by default stores its release
records there as Secrets. The commands in these guides assume a release named `mkonnect`, which gives a
Deployment named `mkonnect` and a volume claim named `mkonnect-data`. A release name that does not
contain `mkonnect` gives `RELEASE-mkonnect` and `RELEASE-mkonnect-data` instead (where `RELEASE`
stands for your release name), so adjust those names in the commands.

### Taking the token from an existing Secret (GitOps)

With a GitOps tool such as Argo CD or Flux, values live in Git, so the registration token must not
be one of them, and `--set-file` is not available. Instead, keep the token in a Kubernetes `Secret`
that you (or a secret manager) create, and point the chart at it:

```yaml
config:
  registrationTokenSecret:
    name: mkonnect-registration-token
    key: registration-token
```

With `config.registrationTokenSecret.name` set, the chart does not write the token into its own
Secret and ignores `config.registrationToken`. It mounts the key read-only (mode `0440`, readable
through the pod's `fsGroup`) under `/etc/mkonnect-registration-token/` and sets
`REGISTRATION_TOKEN_FILE` to that file, so the token is never an environment variable and, as long
as `config.registrationToken` is empty, never appears in the Helm release history. Helm stores every
value you pass, including one the chart ignores, so if you move an existing release to this mode,
also clear the old value with `--set config.registrationToken=""`. The option is available in chart
versions released after `0.3.5`.

Things to know:

- **Namespace.** The chart hard-codes no namespace: every object it creates goes into the release's
  namespace (with Argo CD, the Application's `spec.destination.namespace`). The token Secret must
  be in that same namespace, because a pod can mount only Secrets from its own namespace.
- **Order.** The connector pod stays in `ContainerCreating` until the Secret exists, then starts on
  its own. You can create the Secret before or after the chart is synced.
- **Lifetime.** The token expires 24 hours after the portal issues it and is consumed on first
  start, so put it in your secret store shortly before the first sync.
- **Rendering.** The chart has no `lookup` calls and no Helm hooks, so it renders the same under
  `helm template` (which Argo CD uses) as under `helm install`.

**Creating the Secret by hand.** Use an owner-only file, as in the Helm snippet above, and create
the Secret in the release's namespace:

```bash
kubectl create secret generic mkonnect-registration-token --namespace "${NAMESPACE:?set NAMESPACE}" \
  --from-file=registration-token="$mkonnect_config_dir/registration.token"
```

**Creating the Secret from a secret manager.** With the
[External Secrets Operator](https://external-secrets.io/), an `ExternalSecret` such as this one
copies the token from your store into the Secret. `example-secret-store` and the remote key are
placeholders for your own `SecretStore` and the entry that holds the token:

```yaml
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: mkonnect-registration-token
  namespace: mkonnect              # the release's namespace
spec:
  refreshInterval: 1h
  secretStoreRef:
    kind: SecretStore
    name: example-secret-store
  target:
    name: mkonnect-registration-token
  data:
    - secretKey: registration-token
      remoteRef:
        key: example/mkonnect/registration-token
```

Use the `apiVersion` your installed operator serves (older releases serve
`external-secrets.io/v1beta1`).

**An Argo CD Application.** The chart is an OCI artifact in `public.ecr.aws/h2a8k0r3`; register that
registry in Argo CD as a Helm repository with OCI enabled, as Argo CD's documentation describes for
your version. Pin `targetRevision` to a chart version (see [Choosing a release](#choosing-a-release)):

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: mkonnect
  namespace: argocd
spec:
  project: default
  source:
    repoURL: public.ecr.aws/h2a8k0r3
    chart: mkonnect
    targetRevision: "X.Y.Z"        # the chart version to run
    helm:
      releaseName: mkonnect
      valuesObject:
        image:
          repository: public.ecr.aws/h2a8k0r3/memento-connector
        config:
          gatewayUrl: REPLACE_WITH_GATEWAY_URL   # the whole wss:// URL, path included, copied exactly from the portal
          connectorId: REPLACE_WITH_CONNECTOR_ID
          registrationTokenSecret:
            name: mkonnect-registration-token
            key: registration-token
  destination:
    server: https://kubernetes.default.svc
    namespace: mkonnect
  syncPolicy:
    syncOptions:
      - CreateNamespace=true
```

The Gateway URL and Connector ID are not secrets, so they can live in Git. If your policy keeps
them out of Git as well, put them in the same Secret store and pass them through your own values
mechanism; the chart reads only the registration token from an existing Secret.

After the portal shows the connector as **connected**, remove the token in this order (see
[Remove the registration token after verification](#remove-the-registration-token-after-verification)):
first remove `registrationTokenSecret` from the values in Git and sync, then delete the Secret
(and its `ExternalSecret` and the entry in your store). While `registrationTokenSecret.name` is
set, the file must exist: a pod that restarts without it does not start.

## Verify the connection

The connector should register and connect within a few seconds.

- **Portal:** the On-Prem Connector tab shows **bridge status: connected**, along with the
  connector version and a recent heartbeat.
- **Docker logs:**

  ```bash
  docker logs mkonnect
  ```

  A healthy start logs `mkonnect starting — connector=… gateway=… protocol=… version=…` and then
  no repeating `gateway connection failed` warnings.
- **Inside the container:**

  With Docker:

  ```bash
  docker exec -i mkonnect /mkonnect connector status
  ```

  With Kubernetes:

  ```bash
  kubectl exec -i --namespace "$NAMESPACE" deploy/mkonnect -- /mkonnect connector status
  ```

  If your cluster does not allow `pods/exec`, skip this check: use the portal status above, or read
  the pod's logs with `kubectl logs deployment/mkonnect --namespace "$NAMESPACE"` (which needs
  `pods/log`). To configure tools without `exec`, see
  [Configuring tools without `kubectl exec`](setup.md#configuring-tools-without-kubectl-exec).

If the status stays **degraded**, see [Troubleshooting](#troubleshooting).

Next: [set up your internal tools](setup.md).

## Remove the registration token after verification

Only remove the registration token after the portal has shown **connected**. Until then, retain the
owner-only file so a failed start can be retried without requesting another token.

**Docker:** Docker stores environment variables in the container configuration, so recreate the
container without the one-time token. All persistent settings, including `PLUGIN_<NAME>` entries,
remain in `mkonnect.env` and are loaded again:

```bash
mkonnect_config_dir="${XDG_CONFIG_HOME:-$HOME/.config}/mkonnect"
mkonnect_image=$(docker inspect --format '{{.Config.Image}}' mkonnect)
: "${mkonnect_image:?could not read the image of the mkonnect container}" &&
rm "$mkonnect_config_dir/registration.env"
docker rm -f mkonnect
docker run -d --name mkonnect --restart unless-stopped \
  -v mkonnect-data:/data \
  --env-file "$mkonnect_config_dir/mkonnect.env" \
  "$mkonnect_image"
```

The command reads the image reference from the running container before removing it, so the
replacement runs the same image reference, with no need to remember a `RELEASE_ID` from an earlier
shell. (A container started from `latest` is recreated from the copy of `latest` on the host,
which does not change until you pull.) The persisted key in `mkonnect-data` lets the replacement container reconnect without registering
again. Include the same Linux Docker networking option, if any, that you used for the first run.
If you attached mkonnect to a user-defined network for a sibling tool, reattach it after each
recreation, with `TOOL_NETWORK` set to that network's name:

```bash
docker network connect "${TOOL_NETWORK:?set TOOL_NETWORK to the network name}" mkonnect
```

**Kubernetes:** remove the local token file, then clear the active Helm value. This command only
changes a value, so it first reads the chart version you run from `helm list` into `CHART_VERSION`
and passes it with `--version`; without `--version`, Helm would move the release to the newest chart
as well (needs `jq`; if you do not have it, set `CHART_VERSION` by hand from the **CHART** column of
`helm list`, where `mkonnect-0.3.3` means `0.3.3`). If the release has [git-sync](git-sync.md) enabled, use
`--reset-then-reuse-values` instead of `--reuse-values` (see the
[git-sync Helm notes](git-sync.md#option-b-kubernetes-helm)):

```bash
mkonnect_config_dir="${XDG_CONFIG_HOME:-$HOME/.config}/mkonnect"
rm "$mkonnect_config_dir/registration.token"
CHART_VERSION=$(helm list --namespace "${NAMESPACE:?set NAMESPACE}" --filter '^mkonnect$' --output json | jq -r '.[0].chart // empty | sub("^mkonnect-"; "")')
helm upgrade mkonnect oci://public.ecr.aws/h2a8k0r3/mkonnect \
  --namespace "$NAMESPACE" --version "${CHART_VERSION:?could not read the installed chart version; check NAMESPACE}" \
  --reuse-values \
  --set config.registrationToken=""
```

This clears the token from the active release value but does **not** redact earlier Helm release
revisions, which can remain accessible to users with permission to read Helm release metadata.
The token is one-time and consumed, but restrict access to the cluster Secret and every Helm
revision. If policy requires the token to be absent from all retained release metadata, involve the
cluster administrator in the release-history retention procedure before deployment.

**Kubernetes, token from an existing Secret:** stop referencing the Secret first, then delete it.
The order matters: while `config.registrationTokenSecret.name` is set, the connector requires the
file, so a pod that restarts after the Secret is gone does not start. With GitOps, remove
`registrationTokenSecret` from the values in Git and sync. With Helm, clear the value; there is no
local token file to remove in this mode:

```bash
CHART_VERSION=$(helm list --namespace "${NAMESPACE:?set NAMESPACE}" --filter '^mkonnect$' --output json | jq -r '.[0].chart // empty | sub("^mkonnect-"; "")')
helm upgrade mkonnect oci://public.ecr.aws/h2a8k0r3/mkonnect \
  --namespace "$NAMESPACE" --version "${CHART_VERSION:?could not read the installed chart version; check NAMESPACE}" \
  --reuse-values \
  --set config.registrationTokenSecret.name=""
```

Then delete the Secret (with the External Secrets Operator, delete the `ExternalSecret`, which by
default deletes the Secret it created, and remove the entry from your store):

```bash
kubectl delete secret mkonnect-registration-token --namespace "${NAMESPACE:?set NAMESPACE}"
```

In this mode the token does not enter the Helm release history, unless `config.registrationToken`
was also set.

## Upgrading

Releases use calendar identifiers (`YYYYMMDD.n`). To move to the newest release, run the commands
below without a pin. To move to, or stay on, a specific release, set `RELEASE_ID` (Docker) or
`CHART_VERSION` (Helm); for production, pin by digest as described in
[Choosing a release](#choosing-a-release), because `latest` moves with every release. Each Helm
chart version's default image tag is its `appVersion`, so the chart version selects the matching
image.

**Docker:** pull the image and recreate the container with the same volume. The `docker pull` is
what moves `latest` to the newest release: `docker run` alone reuses the image already on the host.

```bash
mkonnect_config_dir="${XDG_CONFIG_HOME:-$HOME/.config}/mkonnect"
mkonnect_image=public.ecr.aws/h2a8k0r3/memento-connector:${RELEASE_ID:-latest}
# To pin by digest instead (IMAGE_DIGEST from "Choosing a release"):
# mkonnect_image=public.ecr.aws/h2a8k0r3/memento-connector@${IMAGE_DIGEST:?set IMAGE_DIGEST}
docker pull "$mkonnect_image" &&
docker rm -f mkonnect &&
docker run -d --name mkonnect --restart unless-stopped \
  -v mkonnect-data:/data \
  --env-file "$mkonnect_config_dir/mkonnect.env" \
  "$mkonnect_image"
```

If the pull fails (for example without network access), nothing else runs and the container keeps
running the version it has.

Because the key and credential store live on the `mkonnect-data` volume, the connector reconnects
with its existing key — no re-registration and no credential re-entry. Include the same Linux
Docker networking option used at installation, and reattach any user-defined sibling-tool network
with `docker network connect "$TOOL_NETWORK" mkonnect` (the network's name in `TOOL_NETWORK`).

**Helm:** to move to the newest release, give no `--version`:

```bash
helm upgrade mkonnect oci://public.ecr.aws/h2a8k0r3/mkonnect \
  --namespace "$NAMESPACE" --reuse-values
```

To move to, or stay on, a specific release, add its chart version (see
[Choosing a release](#choosing-a-release)):

```bash
helm upgrade mkonnect oci://public.ecr.aws/h2a8k0r3/mkonnect \
  --namespace "$NAMESPACE" --version "${CHART_VERSION:?set CHART_VERSION}" --reuse-values
```

If the release has [git-sync](git-sync.md) enabled, use `--reset-then-reuse-values` instead of
`--reuse-values`, as the [git-sync upgrade steps](git-sync.md#upgrading) explain.

An upgrade may replace the connector's key, which needs no action. Before you go back to an older
version, read [what that means for the key](setup.md#going-back-to-an-older-version).

To roll back a bad upgrade, find the revision to return to, then roll back to it:

```bash
helm history mkonnect --namespace "$NAMESPACE"
helm rollback mkonnect "${REVISION:?set REVISION to a revision number from the history}" --namespace "$NAMESPACE"
```

Each GitHub Release also carries the chart `.tgz` and a `.sha256` checksum; if you install from the
downloaded archive instead of OCI, verify it first with `sha256sum -c` on the downloaded `.sha256`
file, run from the directory that holds both files.

## Uninstalling

**Docker:**

```bash
docker rm -f mkonnect
# Also removes the private key and local credentials
docker volume rm mkonnect-data
```

**Helm:**

```bash
helm uninstall mkonnect --namespace "$NAMESPACE"
# the PersistentVolumeClaim may be retained by your storage class; delete it explicitly
# if you want to discard the key:
kubectl delete pvc mkonnect-data --namespace "${NAMESPACE:?set NAMESPACE}"
```

Because credentials for your internal tools are stored on the connector's local volume
(see the [Setup guide](setup.md)), removing the connector and its volume removes them from your
network entirely — there is nothing to revoke on Memento's side. (If you instead mount a
Kubernetes Secret as the credential store, delete that Secret too — it is managed outside the
connector's volume and is not removed by `helm uninstall`.)

## Troubleshooting

| Symptom | Likely cause and fix |
|---|---|
| Container exits immediately with a config error | A required variable is missing or malformed. `GATEWAY_URL` must be an absolute `wss://` URL and `CONNECTOR_ID` must be set. Check `docker logs mkonnect`. |
| `GATEWAY_URL must use wss://` | The gateway URL is plaintext `ws://`. Use `wss://`. For local development only, a loopback `ws://` URL is allowed with `ALLOW_INSECURE_GATEWAY=true`. |
| Repeating `gateway connection failed` warnings | The connector can't reach the gateway. Confirm outbound HTTPS (443) to the host in the Gateway URL from the portal is allowed by your firewall/proxy. The connector retries with backoff (1s → 60s), so transient failures self-heal. |
| Portal shows **degraded** after it was connected | The connector lost its heartbeat (stopped, or lost outbound access). Verify the container/pod is running and can still reach the gateway. |
| First start fails with a registration error | The registration token is expired (24h) or already consumed. Generate a fresh token in the portal and restart; keep the data volume, so the connector can finish with the key it already made. If an earlier attempt failed with `permission denied` while saving the key (below), the token was consumed then — you'll need a fresh one. |
| `cannot register: key directory … is not writable` | The connector refuses to register when it can't persist the key, so it doesn't waste the one-time token. This means the `/data` volume isn't writable by the container's non-root user (uid 65532). An **empty** named volume with a current image is writable automatically; if you reuse a **non-empty** volume created by an older image (or a bind mount, which Docker never initializes from the image), fix its ownership once: `docker run --rm -v mkonnect-data:/data alpine chown -R 65532:65532 /data`, then restart. |
| `helm` or `docker pull` fails with `403 … authorization token has expired` (or another authorization error) for `public.ecr.aws` | A stale login to `public.ecr.aws` (for example from an earlier `helm registry login` or `docker login`) is sent with the request and rejected. The chart and images are public and need no login: run `helm registry logout public.ecr.aws` and `docker logout public.ecr.aws`, then try again. |
| `cannot register: … does not support file locks`, or `lock the key files: …` | The file system of the data volume does not support file locks (`flock`), which protect the key when two connector processes share the volume. Use another volume or storage class. |
| `cannot register: … cannot flush directory to disk` | The connector does not register until its key is sure to survive a power loss. It must be able to flush the key's directory and, unless that is a volume of its own, every directory above it on the same file system. Let the connector's user read the directory that the message names, or mount a volume for the key. Otherwise check the volume for errors, or use another storage class. |
| `an earlier registration was not confirmed` | The connector made a key and offered it, but got no confirmation, and it has no registration token now. If the gateway did store the key, the next attempt succeeds by itself. If the message repeats, generate a fresh token in the portal, set it and restart; keep the data volume. |
| `gateway rejected handshake (4001)` on a connector that was registered before | The gateway does not know the key on the volume. Typical causes: the volume was restored from a backup made before the key was replaced, or the connector was [moved back to an older version](setup.md#going-back-to-an-older-version) in the middle of a replacement. While a new key waits beside the current one, a few of these in a row are normal: the connector tries each key in turn. |
| `key file has unsafe permissions` | The persisted key file is group/world-accessible. The connector requires owner-only (`0600`) access. On Kubernetes this shows after a pod restart when the volume's permissions are re-applied with the pod's `fsGroup` at each mount. Chart versions released after `0.3.9` set `fsGroupChangePolicy: OnRootMismatch` to avoid this; if it recurs after the fix below, your storage driver ignores that setting. Upgrade the chart, then restore the mode as described in [Restoring the key file mode](#restoring-the-key-file-mode): the upgrade alone does not repair a key that is already loosened. The key itself is unchanged, so no re-registration is needed. |

### Restoring the key file mode

On Kubernetes, first upgrade to a chart version released after `0.3.9`, so that the next mount does
not loosen the key again. Then run the one-off pod below with the connector stopped (the volume can
be attached to one node at a time). The connector image has no shell, so the pod uses another image:
set `SHELL_IMAGE` to any image with a shell that your cluster can pull. If your release is not named
`mkonnect`, adjust the Deployment name, the claim name and the `instance` label:

```bash
SHELL_IMAGE=alpine
kubectl --namespace "${NAMESPACE:?set NAMESPACE}" scale deployment/mkonnect --replicas=0
kubectl --namespace "${NAMESPACE:?set NAMESPACE}" wait --for=delete pod --timeout=2m \
  --selector app.kubernetes.io/name=mkonnect,app.kubernetes.io/instance=mkonnect
kubectl --namespace "${NAMESPACE:?set NAMESPACE}" run mkonnect-fixperms --rm -i --restart=Never \
  --image="$SHELL_IMAGE" --pod-running-timeout=5m \
  --overrides='{"spec":{"securityContext":{"runAsUser":65532,"runAsGroup":65532},"containers":[{"name":"mkonnect-fixperms","image":"'"$SHELL_IMAGE"'","command":["sh","-c","ls -ln /data/key* && chmod 600 /data/key* && ls -ln /data/key*"],"volumeMounts":[{"name":"data","mountPath":"/data"}]}],"volumes":[{"name":"data","persistentVolumeClaim":{"claimName":"mkonnect-data"}}]}}'
```

`/data/key*` also covers a new key that [waits for confirmation](setup.md#the-connectors-key)
(`/data/key.next`), if there is one. The first `ls` shows the current mode and the second confirms `-rw-------`. Then start the connector
again:

```bash
kubectl --namespace "${NAMESPACE:?set NAMESPACE}" scale deployment/mkonnect --replicas=1
```

The one-off pod sets no `fsGroup`, so nothing re-applies group permissions while it runs. If a GitOps
tool manages the release, pause its automatic sync first, or it may start the connector again too
early.

For issues configuring the tools the connector proxies (auth failures, unreachable services), see
the [Setup guide's troubleshooting](setup.md#troubleshooting).

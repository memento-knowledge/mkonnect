# Installing git-sync

git-sync is an optional add-on to mkonnect. It keeps a read-only copy of selected internal git
repositories in Memento by mirroring their branches and tags from your git server to a Memento
replica. Like the API connector, it runs inside your network and only dials **out**; nothing
needs to be exposed to the internet.

This guide covers installing, configuring, verifying, upgrading, and removing git-sync, with
Docker or Kubernetes (Helm). For a review of what it connects to, what it stores, and how it is
hardened, see [git-sync security and data handling](git-sync-security.md).

git-sync is a **separate connector** from the API connector described in the
[Installation guide](installation.md). It has its own image, its own connector ID, its own
registration token, its own signing key, and its own volume. You can run both on the same host or
cluster; they share no connector ID, key or volume. (On Kubernetes, git-sync is part of the same
Helm release; see [Option B](#option-b-kubernetes-helm).)

## Order of work

Install git-sync **after** the API connector is installed and connected, and after Memento has
issued the values git-sync needs. In order:

1. **Prerequisites.** Install the API connector and confirm that it is connected (see the
   [Installation guide](installation.md)). Check [Requirements](#requirements) and
   [Sizing](#sizing) against the host or cluster you will use.
2. **Collect the values from Memento.** The git-sync connector ID, the one-time registration token,
   the replica host and the gateway URL are issued to you and must exist before you install (see
   [What you'll collect](#what-youll-collect)). Memento allows the public source address(es) that your
   outbound traffic leaves from before git-sync's first push, so send them to Memento first (see
   [Requirements](#requirements)).
3. **Check the release and verify the image.** Confirm that the release has a git-sync image, and
   verify its signature (see [Check that the release has a git-sync image](#check-that-the-release-has-a-git-sync-image)
   and [Verify the image signature](#verify-the-image-signature)).
4. **Install** with [Docker](#option-a-docker) or [Kubernetes (Helm)](#option-b-kubernetes-helm),
   adding [a proxy](#using-an-http-proxy) or [an internal CA](#trusting-an-internal-ca-for-git) if
   your network needs one. With Docker, run preflight (below) before you start the container: the
   first start uses the one-time registration token. On Kubernetes the pod starts at install, so
   run it right after.
5. **Configure your git server credential**, a read-only service account's token (see
   [Configure your git server credential](#configure-your-git-server-credential)).
6. **Run preflight**, or run it again now that the credential is configured (see
   [Check the host before the first start (preflight)](#check-the-host-before-the-first-start-preflight)).
7. **[Verify](#verify)** that git-sync is connected and that each repository syncs.
8. **[Remove the registration token](#remove-the-registration-token)** once the connector is
   connected.

## How it works

For each repository that you configure in the Memento portal, git-sync:

1. **Fetches** the repository's branches and tags from your git server into a bare mirror on its
   local volume. It only ever *reads* from your git server.
2. **Pushes** those branches and tags from the mirror to the Memento replica over HTTPS. A branch
   or tag deleted on your git server is deleted on the replica at the next sync.

git-sync syncs a repository:

- when the platform sends or refreshes the repository configuration (every repository in it that
  can be synced is synced, which excludes repositories whose host you have not configured);
- when the platform asks for an immediate sync; and
- **periodically**, on its own timer. By default each repository is synced again 15 minutes after
  its previous sync finished, and failures are retried with a growing delay. See
  [Sync schedule and retries](#sync-schedule-and-retries).

The first sync of a repository downloads all of its history; later syncs transfer only what
changed.

git-sync replicates branches and tags only (see [What is copied, and what is not](#what-is-copied-and-what-is-not)),
so the contents of **Git LFS** objects are not copied:
the replica receives the small pointer files, not the large files they name. A repository that
appears to use LFS still syncs and stays `ok`, but its status carries the warning
`lfs_not_replicated`. The check is a cheap local heuristic: it looks for a `filter=lfs` rule in the
`.gitattributes` at the root of the default branch's latest commit, so it can miss a repository
whose rules live elsewhere and can flag one that has a rule but no LFS files. It contacts nothing
and never fails a sync. The warning is dropped by the first sync that finds no such rule. It is not kept across a
restart, so it is absent until the first sync after one, and a repository in `error` does not show it.

git-sync does not decide which repositories to sync: the platform sends the full list, and
git-sync syncs nothing until it has received one. When a repository disappears from that list, git-sync
removes its local mirror after a grace period (see [Mirror cleanup](#mirror-cleanup)).

Your git server's credential stays on your side: it is stored in git-sync's local configuration
and used only for requests to your git server. It is never sent to Memento.

### What is copied, and what is not

git-sync copies **branches and tags**, and the history and objects reachable from them. The mirror
and the push use only the refs `refs/heads/*` and `refs/tags/*`, so these are **not** copied:

- Other refs your git server keeps in the repository, for example merge-request or pull-request
  refs, notes (`refs/notes/*`) and hidden refs. git-sync never fetches them.
- The contents of Git LFS objects: the replica gets the pointer files only (see the
  `lfs_not_replicated` warning above).
- Submodule contents. A submodule is a link to another repository: the link is part of the commit
  and is replicated, but git-sync does not follow it, so the repository it points to is not
  copied.
- `HEAD` and the default branch. git-sync reads the origin's default branch and reports its name
  as information; it does not push `HEAD`. Other refs outside branches and tags, such as
  `refs/stash`, are not copied either.
- Anything your git server stores outside the repository's branches and tags: hooks, repository
  settings and permissions, issues, merge-request discussions and wikis.

Two behaviours follow from "mirror the branches and tags as they are":

- **A force-push or history rewrite on your git server is replicated.** The fetch and the push
  are both forced, so when a branch is force-pushed, amended, rebased or reset to an older commit,
  or a tag is moved, the next sync moves the same branch or tag on the replica to the new commit. It
  does not need a fast-forward. A branch or tag you delete is deleted on the replica. git-sync's
  tests cover an amended branch, a branch reset to an older commit, moved lightweight and annotated
  tags, and deleted branches and tags, against a stand-in for the replica. git-sync only moves refs: it cannot
  delete objects on the replica, and what the replica keeps of commits that no branch or tag
  reaches any more is not decided by git-sync. Nor does it purge the old commits from its own
  mirror: git-sync runs no `git gc` or prune of its own, so they stay on the data volume until git's automatic
  maintenance removes them, which can take a while. If you rewrite history to remove a secret and
  need it gone from the mirror, stop git-sync and delete the mirror (see [Mirror layout](#mirror-layout));
  the next sync downloads the repository again.
- **An origin with no branch and no tag stops with an error and never touches the replica.** If,
  after the fetch, the mirror holds no branch and no tag (the repository is empty, it holds only
  refs outside branches and tags, or the server advertised none), the sync fails and git-sync does
  not contact the replica at all, so nothing already replicated is removed. This prevents an origin
  that advertises no branches or tags from wiping the replica. The guard applies only when there are no
  branches and no tags at all: individual deleted branches and tags are still deleted on the
  replica, and an origin URL that points at a different, non-empty repository would overwrite it. The
  repository's state is `error`, the error type is `origin_empty`, and the detail is the fixed text
  `no branches or tags were found on the origin; the replica was left unchanged`. git-sync cannot tell
  an empty repository from a server that advertised no branch or tag, so the detail says only that none
  was found. A repository that synced before keeps its earlier `last_success_at`; one that never
  synced has none. The type and detail appear in the `sync failed` log line (`error_type` and
  `detail`) and in the repository's status in Memento; `connector status` cannot show why an attempt
  failed. To fix it, push a branch or tag to the origin, or, if the origin should be empty or the
  repository should not be synced, remove the repository from the configuration in Memento. If the
  origin used to have branches or tags, check the git server first. The next attempt after the origin
  has a branch or tag succeeds (the error is retried with the usual [backoff](#failures-and-backoff),
  which can be an hour or more; an immediate sync from Memento or a restart retries sooner); the
  earlier replica contents stay until then.

## Before you start

### Requirements

- **A runtime:** Docker Engine, or a Kubernetes cluster with **Helm 3.14 or newer** (the Helm
  commands below use `--reset-then-reuse-values`, which was added in 3.14). The API connector's
  own guide still supports Helm 3.8+.
- **The API connector, installed and connected first.** git-sync is an add-on to it, not a
  replacement: install it only after the API connector works (see the
  [Installation guide](installation.md)). On Kubernetes, git-sync is added to the API connector's
  Helm release and takes its gateway URL from it by default.
- **A git-sync connector** registered for your tenant, following the installation instructions you
  were given. It has its own connector ID, which is **not** the API connector's. Memento issues its
  connector ID, registration token and replica host before you install.
- **A git server reachable over HTTP or HTTPS** from the host that runs git-sync. SSH remotes are
  not supported. A credential (bearer token, or username and token for HTTP Basic) can only be used
  with an `https://` server.
- **A service account on your git server** with read access to the repositories you want to
  replicate, and nothing else. See [Use a least-privilege git account](git-sync-security.md#use-a-least-privilege-git-account).
- **Outbound HTTPS (443)** to the Memento Bridge Gateway, to the Memento replica host, and to your
  git server(s), plus the container registry when you install or upgrade. No inbound ports are
  needed or opened. See [Network destinations](git-sync-security.md#network-destinations).
  Unauthenticated pulls from a public registry are rate-limited by its provider: pull the image
  by digest from one place, or authenticate to the registry, rather than pulling it from many
  nodes at once.
- **A data volume that supports file locks (`flock`) and flushing a directory to disk (`fsync`).**
  Local disks and the usual block-storage classes do. The connector needs both to keep its signing
  key safe. The
  [preflight check](#check-the-host-before-the-first-start-preflight) tests this.
- **CPU architecture `linux/amd64`.** The release workflow builds the git-sync image on an amd64
  runner with a single-platform `docker build` (see [`Dockerfile.gitsync`](../Dockerfile.gitsync)),
  as it does the API connector's image, which the [Installation guide](installation.md) describes
  as amd64-only. Run it on an amd64 host; on arm64 it runs only under emulation.
- **Repositories in the SHA-1 object format.** git-sync creates its local mirror with git's
  default object format, SHA-1, so an origin repository that uses the SHA-256 object format
  (`git init --object-format=sha256`) cannot be mirrored. git-sync does not check for it: git
  reports `fatal: mismatched algorithms: client sha1; server sha256` on the fetch (observed with a
  local transport and git 2.50), which git-sync reports as `unclassified` with that detail. It is
  unsupported.
- **TLS 1.3 to the replica.** The replica is reached over HTTPS with TLS 1.3 only. The host that
  runs git-sync, and any proxy or firewall that terminates or inspects TLS between it and the
  replica, must be able to negotiate TLS 1.3 with it. git-sync sets no TLS version of its own and
  does not check for this (git negotiates the connection), so a mismatch shows up as a failed
  connection. See [Troubleshooting](#troubleshooting).
- **A public source address that Memento has allowed.** The replica accepts connections only from
  public addresses that Memento has allowed for you. That is the address the replica sees: behind
  NAT, a cloud NAT gateway or an egress proxy, it is that gateway's or proxy's public address, not
  the host's private one. Send Memento **every** public address your git-sync traffic can leave
  from, **before the first sync**, and again before any of them changes. On Kubernetes, unless you
  route egress through a fixed NAT gateway or proxy, the address depends on the node the pod runs
  on and can change when it is rescheduled; if your egress is dual-stack, it may be an IPv6
  address. A connection from an address that has not been allowed is not accepted. git-sync does not know which addresses Memento allowed, and a preflight run from
  another machine tests that machine's address, so a passing preflight does not show that yours is
  allowed. See [Troubleshooting](#troubleshooting).
- **Disk.** A persistent volume holding a mirror of every replicated repository, and separate
  scratch space for git (see [Sizing](#sizing)).
- **Memory and CPU.** The Helm chart defaults to a `250m` CPU / `512Mi` memory request and a `1`
  CPU / `2Gi` memory limit. Very large repositories may need more memory.

### What you'll collect

| Value | Used as | Notes |
|---|---|---|
| Gateway URL | `GATEWAY_URL` | Copy it **exactly** as given; it must be `wss://`. |
| Connector ID | `CONNECTOR_ID` in the container; `GIT_SYNC_CONNECTOR_ID` in the commands below | The ID of the **git-sync** connector, not the API connector's. |
| Replica host | `GIT_SYNC_REPLICA_HOST` | A host name or `host:port`; no `https://`, no path. The port defaults to 443. git-sync pushes only to this host and port. |
| Public source address(es) | (you send them to Memento) | The public addresses your outbound traffic leaves from. Memento allows them before the first push; send them first (see [Requirements](#requirements)). |
| Registration token | read from a file | **One-time**, used only on first start. |
| Release ID / chart version | `RELEASE_ID` / `CHART_VERSION`, both optional | **Not needed:** without one you get the newest release. Pin one only to stay on a specific release; for production, pin the image by digest (see [Check that the release has a git-sync image](#check-that-the-release-has-a-git-sync-image)). |

The registration token is a one-time secret: it is consumed on first startup, after which the
connector authenticates with the signing key it made for itself. git-sync reads the token **from a
file** (`REGISTRATION_TOKEN_FILE`), not from an environment variable, so it does not show up in
`docker inspect` or in the pod specification. The file must be a regular file of at most 4 KiB that
is not accessible by others and not writable by its group.

### Set your values once

The commands in this guide read your values from shell variables, so you can copy them as written:
a value typed into a command itself, such as `<replica-host>`, would be read by the shell as input
redirection and the command would fail. Set the variables first, in the Bash or Zsh session you
will run the commands from. (If you use Zsh, run `setopt interactivecomments` once first, so that
the `#` comments in the commands are ignored as they are in Bash.)

```bash
# The Gateway URL you were given. It starts with wss://
GATEWAY_URL=''
# The ID of the git-sync connector, not the API connector's.
GIT_SYNC_CONNECTOR_ID=''
# The replica host: a host name or host:port, with no https:// and no path.
GIT_SYNC_REPLICA_HOST=''
# Kubernetes only: the namespace of the API connector's release.
NAMESPACE=mkonnect
```

A command that needs one of the first three stops with a message while the variable is empty,
instead of running with a missing value. Read that message and fix it before you continue: in Bash,
the rest of a pasted block still runs after a failed guard. On Kubernetes, git-sync takes its gateway URL from the API connector's release unless
you override it, so `GATEWAY_URL` is only needed with Docker. The variables last only for the
current shell session: set them again in a new one, and always set `NAMESPACE` again, because a
`helm` or `kubectl` command with an empty namespace silently uses your current context's
namespace. The commands that only change a Helm value (such as adding the provider Secret or
removing the token) read the chart version you run from `helm list` themselves (they need `jq`), so
that they do not move the release to a newer chart as a side effect.

### Check that the release has a git-sync image

The git-sync image is built and published separately from the API connector image and the Helm
chart, and a release can exist without one. Before you install or upgrade, check the release. You
do not need to choose one: the newest release is the default, and this check tells you whether it
has a git-sync image:

```bash
curl -fsSL -o release-metadata.json \
  https://github.com/memento-knowledge/mkonnect/releases/latest/download/release-metadata.json
# or, for a specific release in RELEASE_ID instead of the newest:
# curl -fsSL -o release-metadata.json "https://github.com/memento-knowledge/mkonnect/releases/download/${RELEASE_ID:?set RELEASE_ID}/release-metadata.json"
jq '{release_id, chart_version, git_sync_release_id, git_sync_image_digest}' release-metadata.json
```

(or open `release-metadata.json` from the GitHub Release page). If `git_sync_release_id` is
`null`, no git-sync image was published for that release: do not install it from that release. Use
the newest release that does have one instead (open the earlier releases on the
[Releases page](https://github.com/memento-knowledge/mkonnect/releases), set `RELEASE_ID` to it, and
fetch its file as shown above), and use that release's `chart_version` and `git_sync_image_digest`
in the commands below, so the chart and the image come from the same release. Do not choose a
release older than the chart you already run (`helm list`): wait for a later release instead.

Without a pin, the Docker image tag `latest` is the newest published git-sync image (it stays at an
earlier release when a release has none; see
[Moving the latest tag](../RELEASING.md#moving-the-latest-tag)), and the
chart's default image tag (its `appVersion`) is the newest chart's release ID, which has a git-sync
image only if this check says so. **For production, pin the image by
digest**, because a tag such as `latest` moves with every release. The pin is optional. Read the
digest from the file you just fetched, together with that release's chart version, so the two
always belong to the same release (the file of the newest published release can lag behind the
newest chart while a release is being published):

```bash
GIT_SYNC_IMAGE_DIGEST=$(jq -r '.git_sync_image_digest // empty' release-metadata.json)
printf '%s\n' "$GIT_SYNC_IMAGE_DIGEST"
jq -r .chart_version release-metadata.json
```

With Docker, use the digest (`@$GIT_SYNC_IMAGE_DIGEST`) as the image. With Helm, only if you pin,
set `CHART_VERSION` to the chart version printed above and add both to the install command as shown
in [Option B](#option-b-kubernetes-helm). Set it only to pin: `CHART_VERSION` is the release you
want to install or move to, and an old value left over in a shell session must not be reused.

If a pod or container fails to start with an "image not found" error, the release most likely has
no git-sync image.

### Verify the image signature

A release carries a [Sigstore](https://docs.sigstore.dev/cosign/signing/overview/)
signature on the image digest, made by this repository's release workflow, and a build provenance
attestation only if it was built after signing was added (releases up to and including
20261022.0 are not signed) and its best-effort signing step succeeded: verification tells you which. With [cosign](https://docs.sigstore.dev/cosign/system_config/installation/) 3.1 or
newer:

```bash
digest=$(jq -r .git_sync_image_digest release-metadata.json)
release_id=$(jq -r .release_id release-metadata.json)
cosign verify "public.ecr.aws/h2a8k0r3/memento-gitsync@$digest" \
  --certificate-identity-regexp '^https://github\.com/memento-knowledge/mkonnect/\.github/workflows/release\.yml@refs/tags/[0-9]{8}\.[0-9]+$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-github-workflow-repository memento-knowledge/mkonnect \
  --certificate-github-workflow-trigger push
```

or, for the provenance, with the GitHub CLI 2.49 or newer (it does not need the registry to hold a signature):

```bash
gh attestation verify "oci://public.ecr.aws/h2a8k0r3/memento-gitsync@$digest" \
  --repo memento-knowledge/mkonnect \
  --signer-workflow memento-knowledge/mkonnect/.github/workflows/release.yml \
  --source-ref "refs/tags/$release_id"
```

Always verify the digest you will run, which is why the install commands recommend pinning it. See
[Image signatures and provenance](../RELEASING.md#image-signatures-and-provenance) for what is
signed and how.

### Sizing

- **Data volume** (`/data`): the sum of the mirrored repositories' sizes, multiplied by about 1.2,
  plus headroom for growth. A mirror holds the full history of every branch and tag, so it is about
  the size of a bare clone. Git writes the objects it fetches into the mirror, and repacks them
  there, so this is the volume that needs headroom. The Helm chart default is `20Gi`. The mirror of
  a repository that leaves the configuration is kept for at least seven days before it is removed
  (see [Mirror cleanup](#mirror-cleanup)), so leave room for those as well.
- **Scratch space** (`/tmp`): holds each sync's empty home directory and git's own temporary
  files, not the mirrors, so it is much smaller than the data volume. It must be backed by disk,
  not memory. It is `/tmp` unless `GIT_SYNC_TMP_DIR` (or, failing that, `TMPDIR`) names another
  directory, which must be an absolute path: git-sync does not start with a relative one. The Helm chart default is a `5Gi` disk-backed `emptyDir`; raise
  `gitSync.tmp.sizeLimit` if you see `local_disk_exhausted` for `/tmp`.
- **Concurrency and memory:** by default up to four repositories sync at once; the others wait their turn
  (see [Concurrency](#concurrency)). A very large repository, or a large first sync, can exceed the
  default memory limit; the repository is then reported as `job_out_of_memory` (see
  [Troubleshooting](#troubleshooting)).

## Option A: Docker

Run git-sync as a second container, with its **own** volumes. Do not reuse the API connector's
volume. The container is started read-only with no Linux capabilities, and with a separate
disk-backed volume for scratch space at `/tmp`.

The one-time registration token is kept in a small Docker volume, `gitsync-secrets`, instead of on
the host file system or in an environment variable. git-sync refuses a token file that others can
access, so the file must be owned by the container user (uid 65532) with owner-only permissions.
The steps below create it that way without needing root on the host: a one-off container, run
from the git-sync image as its own user, writes the token from standard input, so it never appears
on a command line or in your shell history. (The image ships `/data` owned by that user, and Docker
initialises a new, empty named volume from it, which is why no `chown` is needed. Use a new volume,
not a reused one.) Run this snippet from Bash or Zsh, after
[setting your values](#set-your-values-once). Without `RELEASE_ID` it uses the newest release (see
[Check that the release has a git-sync image](#check-that-the-release-has-a-git-sync-image)); to pin
by digest, which is recommended for production, use the digest form shown in the comment:

```bash
gitsync_dir="${XDG_CONFIG_HOME:-$HOME/.config}/mkonnect-gitsync"
gitsync_image=public.ecr.aws/h2a8k0r3/memento-gitsync:${RELEASE_ID:-latest}
# To pin by digest instead (GIT_SYNC_IMAGE_DIGEST from the release check above):
# gitsync_image=public.ecr.aws/h2a8k0r3/memento-gitsync@${GIT_SYNC_IMAGE_DIGEST:?set GIT_SYNC_IMAGE_DIGEST}
# The token-writing container and preflight below run this image, so fetch it now.
docker pull "$gitsync_image"

# The guard comes first: if a value is empty, the env file is not written at all.
: "${GATEWAY_URL:?set GATEWAY_URL}" "${GIT_SYNC_CONNECTOR_ID:?set GIT_SYNC_CONNECTOR_ID}" "${GIT_SYNC_REPLICA_HOST:?set GIT_SYNC_REPLICA_HOST}" &&
(
  umask 077
  mkdir -p "$gitsync_dir"
  cat > "$gitsync_dir/gitsync.env" <<EOF
GATEWAY_URL=$GATEWAY_URL
CONNECTOR_ID=$GIT_SYNC_CONNECTOR_ID
GIT_SYNC_REPLICA_HOST=$GIT_SYNC_REPLICA_HOST
KEY_FILE=/data/gitsync-key
EOF
  # Used only for the first start; removed once the connector shows as connected.
  printf 'REGISTRATION_TOKEN_FILE=/run/secrets/registration-token\n' > "$gitsync_dir/registration.env"
)

# Store the token in a volume as a 0600 file owned by uid 65532.
docker volume create gitsync-secrets
printf 'Paste registration token: ' >&2
IFS= read -r -s GITSYNC_TOKEN
```

Enter the token at the prompt, then run the rest (a separate block, so that pasting cannot feed it to the prompt):

```bash
printf '\n' >&2
printf %s "$GITSYNC_TOKEN" | docker run --rm -i --entrypoint sh -v gitsync-secrets:/data "$gitsync_image" \
  -c 'umask 077; cat > /data/registration-token'
unset GITSYNC_TOKEN

docker volume create gitsync-data
docker volume create gitsync-tmp
```

Before you start the container, [run preflight](#check-the-host-before-the-first-start-preflight)
with the same volumes and environment files: the first start spends the one-time registration
token, and preflight checks the things that would make that start fail. Then start it:

```bash
docker run -d --name mkonnect-gitsync --restart unless-stopped --pull always \
  --read-only --cap-drop ALL --security-opt no-new-privileges \
  -v gitsync-data:/data \
  -v gitsync-tmp:/tmp \
  -v gitsync-secrets:/run/secrets:ro \
  --env-file "$gitsync_dir/gitsync.env" \
  --env-file "$gitsync_dir/registration.env" \
  "$gitsync_image"
```

Notes:

- `gitsync-data` is where the signing key (`/data/gitsync-key`), the provider configuration
  (`/data/git-sync.json`), the mirrors (`/data/mirrors`), and the run state
  (`/data/mirrors/run-state.json`, see [Data on the volume](#data-on-the-volume)) live. Removing it
  deletes all of them.
- To turn off the automatic removal of old mirrors, add `GIT_SYNC_MIRROR_GC=off` to `gitsync.env`
  and recreate the container (see [Mirror cleanup](#mirror-cleanup)).
- `gitsync-tmp` is scratch space only and can be recreated at any time. Docker does not cap the
  size of a volume, so make sure the host has room for it.
- Keep `gitsync-data`, `gitsync-tmp`, and `gitsync-secrets` separate from the API connector's
  `mkonnect-data` volume.
- `gitsync-secrets` is mounted read-only (`:ro`).
- If your git server is on the Docker host or a sibling container, the same networking rules as for
  the API connector apply; see [Reaching a tool from Docker](setup.md#reaching-a-tool-from-docker).
- To go through an HTTP proxy, see [Using an HTTP proxy](#using-an-http-proxy).
- `--read-only` makes the root file system read-only. Docker still provides a small in-memory
  `/dev/shm`, which these options do not manage.

Next, [configure your git server credential](#configure-your-git-server-credential) and run
preflight again, then [verify the connection](#verify) and [remove the registration token](#remove-the-registration-token).

## Option B: Kubernetes (Helm)

git-sync is part of the `mkonnect` chart and is **off by default**. Enabling it adds a separate
Deployment, its own `PersistentVolumeClaim`, and a `NetworkPolicy`; it does not change the API
connector's resources. The commands below add git-sync to an existing release created as in the
[Installation guide](installation.md#option-b--kubernetes-helm). For a new release, also pass the
API connector's `--set` options from that guide.

Every `helm` and `kubectl` command in this guide carries `--namespace "$NAMESPACE"`, the namespace
of the API connector's release (set `NAMESPACE` as in [Set your values once](#set-your-values-once)):
the Secrets you create here must be in the release's namespace for the pod to mount them, and
`helm upgrade` and `kubectl exec` act on the release and Deployment there. The commands assume a
release named `mkonnect`, which gives a Deployment named `mkonnect-gitsync`; a release name that does
not contain `mkonnect` gives `RELEASE-mkonnect-gitsync` (where `RELEASE` stands for your release
name), so adjust the names then.

`--reset-then-reuse-values` (Helm 3.14+) takes the new chart's defaults and then re-applies the
values you set on earlier installs and upgrades. The connector guide uses `--reuse-values`, which
is fine for the connector alone. For a release that has git-sync, use
`--reset-then-reuse-values` for every upgrade instead: on Helm 3, `--reuse-values` replaces the
chart's defaults with the previous release's values, so settings added by a newer chart (such as
the defaults for git-sync) would be missing.

> **Warning: always keep the git-sync values on an upgrade.** `helm upgrade` without
> `--reset-then-reuse-values` or a `-f` values file that repeats your `gitSync.*` settings resets
> `gitSync.enabled` to `false`. Helm then **deletes the git-sync Deployment and its
> `PersistentVolumeClaim`, which holds the connector's signing key and all mirrors**, and the
> connector would have to be registered again with a new one-time token. The chart deliberately
> does not mark the claim to be kept, so that uninstalling really removes the key and the
> mirrors.

Quote values that look like numbers (for example `tag: "20261022.0"` or
`sizeLimit: "21474836480"`) in values files: an unquoted number is read as a floating-point number
and can come out in exponent form, and Helm also stores `--set` integers as floats in the release
history.

Create the registration token as a Secret from an owner-only file. Run this snippet from Bash or
Zsh:

```bash
gitsync_dir="${XDG_CONFIG_HOME:-$HOME/.config}/mkonnect-gitsync"
(
  umask 077
  mkdir -p "$gitsync_dir"
  : > "$gitsync_dir/registration.token"
)
printf 'Paste registration token: ' >&2
IFS= read -r -s GITSYNC_TOKEN
```

Enter the token at the prompt, then run the rest (a separate block, so that pasting cannot feed it to the prompt):

```bash
printf '\n' >&2
printf %s "$GITSYNC_TOKEN" > "$gitsync_dir/registration.token"
unset GITSYNC_TOKEN

kubectl create secret generic gitsync-registration-token --namespace "${NAMESPACE:?set NAMESPACE}" \
  --from-file=registration-token="$gitsync_dir/registration.token"

helm upgrade --install mkonnect oci://public.ecr.aws/h2a8k0r3/mkonnect \
  --namespace "$NAMESPACE" --reset-then-reuse-values \
  --set gitSync.enabled=true \
  --set gitSync.image.repository=public.ecr.aws/h2a8k0r3/memento-gitsync \
  --set gitSync.config.connectorId="${GIT_SYNC_CONNECTOR_ID:?set GIT_SYNC_CONNECTOR_ID}" \
  --set gitSync.config.replicaHost="${GIT_SYNC_REPLICA_HOST:?set GIT_SYNC_REPLICA_HOST}" \
  --set gitSync.config.registrationTokenSecret.name=gitsync-registration-token
```

With no `--version`, this installs the newest chart and so also moves the API connector in the same
release to that chart. The git-sync image tag defaults to the chart's `appVersion`, which is only
valid if that release has a git-sync image (see
[Check that the release has a git-sync image](#check-that-the-release-has-a-git-sync-image)).

**To pin (recommended for production),** set `CHART_VERSION` and `GIT_SYNC_IMAGE_DIGEST` from the
same release's metadata as shown in that section, and add these two lines to the command, for
example after the `--reset-then-reuse-values` line (an empty value stops the command instead of
falling back to the newest chart or to the tag). With a digest set, the image is `repository@digest`
and the tag is ignored:

```text
  --version "${CHART_VERSION:?set CHART_VERSION}" \
  --set gitSync.image.digest="${GIT_SYNC_IMAGE_DIGEST:?set GIT_SYNC_IMAGE_DIGEST}" \
```

The chart mounts the token read-only at `/etc/mkonnect-gitsync/registration-token/` (mode `0440`,
readable through the pod's `fsGroup`) and points `REGISTRATION_TOKEN_FILE` at it. Instead of a
Secret you manage, you can let the chart create one (named `FULLNAME-gitsync-registration`, where `FULLNAME` is the API connector's Deployment name, `mkonnect` for a release named `mkonnect`) with
`--set-file gitSync.config.registrationToken="$gitsync_dir/registration.token"`. Either way the
token is delivered as a file; it is never an environment variable.

What the chart sets up:

| Value | Default | Meaning |
|---|---|---|
| `gitSync.enabled` | `false` | Turns the add-on on. When `false` nothing git-sync-related is rendered. |
| `gitSync.image.repository` | (required) | The git-sync image, e.g. `public.ecr.aws/h2a8k0r3/memento-gitsync`. |
| `gitSync.image.tag` | chart `appVersion` | The release ID. The chart does not guarantee that image exists; see above. |
| `gitSync.image.digest` | empty | Recommended. `sha256:` digest; when set, the image is `repository@digest` and the tag is ignored. |
| `gitSync.config.connectorId` | (required) | The git-sync connector's own ID. Must differ from `config.connectorId`. |
| `gitSync.config.replicaHost` | (required) | The replica host; host name, IP, or `[IPv6]`, optionally with `:port`. The chart rejects a scheme or a path. |
| `gitSync.config.gatewayUrl` | `config.gatewayUrl` | Override only if you were given a different gateway URL for git-sync. |
| `gitSync.config.registrationTokenSecret.name` / `.key` | empty / `registration-token` | An existing Secret holding the one-time token (preferred). |
| `gitSync.config.registrationToken` | empty | Alternative: the chart creates the Secret from this value (use `--set-file`). |
| `gitSync.providerConfig.secretName` / `.key` | empty / `git-sync.json` | An existing Secret holding the git server credentials; see below. |
| `gitSync.caBundle.secretName` / `.key` / `.mountPath` | empty / `ca-bundle.pem` / `/etc/mkonnect-gitsync-ca` | A PEM bundle for git to trust; see below. |
| `gitSync.persistence.size` / `.storageClass` | `20Gi` / cluster default | The git-sync volume. |
| `gitSync.tmp.sizeLimit` | `5Gi` | Size limit of the disk-backed `/tmp` scratch volume. |
| `gitSync.resources` | 250m / 512Mi requests, 1 / 2Gi limits | CPU and memory. |
| `gitSync.proxy.https` / `.http` / `.noProxy` | empty | Optional proxy; see [Using an HTTP proxy](#using-an-http-proxy). |
| `gitSync.networkPolicy.enabled` | `true` | Deny all ingress to git-sync pods; see the [security guide](git-sync-security.md#network-policy). |
| `gitSync.networkPolicy.egress.cidrs` / `.ports` | empty / `[443]` | Optional egress allow-list; empty leaves egress unrestricted. |

See [`charts/mkonnect/values.yaml`](../charts/mkonnect/values.yaml) for every option.

To remove a default rather than change it, such as the CPU limit, set it to `null`
(`--set gitSync.resources.limits.cpu=null`): Helm drops the key before the chart renders. Setting it
to an empty value does not remove it.

The pod runs as uid/gid `65532` with a read-only root filesystem, no capabilities, no privilege
escalation, the runtime-default seccomp profile, and no mounted ServiceAccount token. It exposes
no port and there is no Service. The Deployment has one replica and uses the `Recreate` strategy,
so an upgrade stops the old pod before the new one starts.

### Trusting an internal CA for git

If your git server's certificate is signed by an internal CA, put a PEM bundle in a Secret and
point the chart at it:

Set `CA_BUNDLE_FILE` to the path of your PEM file, then create the Secret:

```bash
kubectl create secret generic mkonnect-gitsync-ca --namespace "${NAMESPACE:?set NAMESPACE}" \
  --from-file=ca-bundle.pem="${CA_BUNDLE_FILE:?set CA_BUNDLE_FILE to the path of your PEM bundle}"
```

```yaml
gitSync:
  caBundle:
    secretName: mkonnect-gitsync-ca
```

git then trusts **only** this bundle (`GIT_SSL_CAINFO`) for all of its connections, including the
push to the Memento replica. The bundle must therefore contain your internal CA **and** the public
root certificate(s) that sign the replica's certificate. With Docker, mount the bundle read-only
and set `GIT_SSL_CAINFO` to its path in `gitsync.env`. The CA bundle applies to git only, not to
the connector's own connection to the gateway.

### Using an HTTP proxy

git-sync reads the standard proxy variables in two places:

- **git** (every fetch, push, and reachability check). git-sync passes `HTTPS_PROXY`,
  `HTTP_PROXY`, `NO_PROXY` and their lower-case forms, and, apart from `PATH` and the CA settings
  (`SSL_CERT_FILE`, `SSL_CERT_DIR`, `GIT_SSL_CAINFO`), nothing else from its environment, on to
  git. git's HTTP library reads **only the lower-case `http_proxy`** for plain `http://` URLs and
  ignores upper-case `HTTP_PROXY` on purpose, so set both cases.
- **the connection to the gateway**, which uses Go's default HTTP transport. It reads
  `HTTPS_PROXY` (or `https_proxy`) for its `wss://` connection, and `NO_PROXY` (or `no_proxy`).

With Docker, add both cases of each variable to `gitsync.env`. With Helm, set
`gitSync.proxy.https`, `gitSync.proxy.http`, and `gitSync.proxy.noProxy`; the chart exports each
one in both upper and lower case. Do not put credentials in a proxy URL: values are visible in the
Deployment specification. The proxy must allow `CONNECT` tunnelling to the gateway, the replica,
and your git servers, and must pass the gateway's WebSocket upgrade. Add your cluster's internal
addresses to `NO_PROXY` if git servers are reached directly. This is based on reading the code and
the behaviour of git and Go; it has not been tested through every kind of proxy.

## Check the host before the first start (preflight)

`connector preflight` tests the things that most often keep a new installation from working, before
you depend on the portal to tell you. It reports `PASS`, `WARN` or `FAIL` for each check with how to
fix a problem, and exits non-zero if any check `FAIL`s. It never prints a credential.

| Check | What it tests |
|---|---|
| `git` | `git` is on `PATH` and is version 2.31 or newer. Distribution suffixes such as `(Apple Git-154)` or `-1ubuntu1` are ignored. |
| `tmpdir` | The temporary directory (`GIT_SYNC_TMP_DIR`, else `TMPDIR`) exists and the connector's user can create a directory and a file in it; the probe is removed. The check never creates the directory. If it does not exist yet but the connector could create it at startup, the check warns (and the origins are not checked until you create it and run preflight again); if the connector could not create it, for example under a read-only root file system, it fails: mount a writable volume there. |
| `replica-host` | `GIT_SYNC_REPLICA_HOST` is set and well formed, judged by the same rules as at startup. Without a valid value the connector connects but rejects every configuration and never syncs. A value that is not valid is not echoed back. |
| `connector-id` | `CONNECTOR_ID` is set; the connector does not start without it. Only its presence is checked, and its value is not printed: the gateway judges it at registration. |
| `key-file` | The signing key is where the connector keeps it (`KEY_FILE`, else `~/.mkonnect/gitsync-key`, the same rule the connector uses). If a key file exists, the connector is already enrolled, and the file must be owner-only (the connector refuses any other mode, and so does preflight, which never changes it). If there is none yet, the key's directory must be writable with room for the key: preflight writes and removes a file of the key's size there, as the connector does before it registers, and checks that the file system supports file locks (`flock`) and flushing the directory to disk. A key that waits beside it (the same path with `.next` appended) and no key file means that a registration was started and the gateway has not confirmed it yet: the connector finishes it at its next start. An enrolled connector whose key directory is not writable gets a warning: it works, but it cannot replace its key when the gateway asks it to. A directory that does not exist yet is a warning if the connector could create it, and a failure if it could not (a read-only root file system, for example); preflight never creates it. |
| `registration-token` | A registration token is configured and usable, before the connector has enrolled: `REGISTRATION_TOKEN_FILE` names an absolute path to a regular, non-empty file of at most 4096 bytes whose mode allows no access to others and no write to its group (`0600`, `0640` or `0440`). A token in the `REGISTRATION_TOKEN` environment variable is accepted with a warning, because environment values show in `docker inspect` and in the pod specification. Preflight checks presence, readability and mode only: it never sends the token anywhere, never asks the platform whether it is valid, and never prints it or the path it came from. While a registration is not confirmed yet, a missing token is only a warning, because the gateway may already know the key. A connector that is already enrolled legitimately has no token, so that is a pass; a token still configured then is a warning, because it is no longer needed. A `REGISTRATION_TOKEN_FILE` that is set must be usable even when enrolled, since the connector refuses to start with an unusable one. |
| `gateway-url`, `gateway-dns`, `gateway-tls` | `GATEWAY_URL` is valid, its name resolves, and a TLS connection to the gateway succeeds with a trusted certificate. |
| `replica-dns`, `replica-https` | The pinned replica host (`GIT_SYNC_REPLICA_HOST`) can be reached: its name resolves, and an unauthenticated HTTPS request to it is answered over a TLS connection that git trusts. The request is made by git, as the push is, with the same proxy settings and the same CA bundle (`GIT_SSL_CAINFO` replaces git's trust store, for the replica too). Like the origin check, any HTTP answer, including `401`, `403` and `404`, counts as reachable; `FAIL` means a connection, proxy or TLS problem. No credential of any kind is sent, and the push itself, which needs a token the platform issues once the connector is enrolled, is not tested. With an HTTPS proxy configured, the name is not looked up from here, because whether git uses the proxy for the host depends on `NO_PROXY`. |
| `provider-config` | The provider configuration is one the connector accepts (the same rules as `connector config check`, except that preflight never changes the file; `config check` tightens a loose file mode to 0600, as the connector does at startup). A file whose mode is wider than the connector accepts (anything beyond owner access plus group read) is a failure: the connector tightens such a file to 0600 at startup where it can and refuses it where it cannot, and preflight cannot tell which without changing the file, which it never does. Run `chmod 600` on it (or let `connector config check` tighten it), then run preflight again.
| `origin:<name>` | Each configured git server answers a `git ls-remote` against its base URL, with that provider's credential, using the same code and the same locked-down git environment as the connector's own reachability check before a configuration has been accepted. Once the platform has sent repositories, the running connector checks a repository it lists instead (see [Verify](#verify)); preflight runs before there is one, so it can only check the base URL. |

**The gateway check** makes one `HEAD` request to the gateway's address, with no body, no
credential and no WebSocket upgrade, and any user information, query or fragment in `GATEWAY_URL`
is left out. Any HTTP answer shows the path works; the gateway is expected to refuse a request that
is not a WebSocket upgrade. It goes through `HTTPS_PROXY` and `NO_PROXY` and trusts the system
certificate store (plus `SSL_CERT_FILE` and `SSL_CERT_DIR` on Linux), as the connector's own
connection does. `GIT_SSL_CAINFO` does not apply to it, just as it does not for the connector. When
a proxy applies, the proxy resolves the gateway's name, so `gateway-dns` has nothing to test.

**An origin result is about reachability.** `PASS` means the git server answered. The check runs
`git ls-remote <base URL> HEAD`, and any answer other than 401, 403 or 407 counts as reachable,
including a 404, a server error, or a redirect (git is told not to follow redirects): a forge whose
base address redirects to a sign-in page passes whatever the credential is. Many servers also
answer a request to their base URL without asking for a credential. So a `PASS` does not prove that
the credential is accepted or that it can read any repository. Preflight cannot do better, because
it runs before the platform has told git-sync which repositories exist. Once it has, the running
connector checks one of them instead, which does exercise the credential (see [Verify](#verify));
until then, the first sync is where a rejected credential shows. A
`FAIL` for `origin:<name>` means the server was unreachable (DNS, firewall, proxy, or a certificate
git does not trust: see [Trusting an internal CA for git](#trusting-an-internal-ca-for-git)), or it
asked for a credential and rejected the one configured. Each credential is sent only to its own
provider's server, and git is told not to follow redirects, so it cannot be passed on to another
host.

**A replica result is about reachability too.** A `PASS` for `replica-https` means git got an HTTP
answer, of any status, from whatever answers at that host and port over TLS that git trusts (behind
a TLS-inspecting proxy, the handshake is with the proxy). A `FAIL` ("connection, proxy or TLS") is
what a failed TLS 1.3 negotiation looks like, as is any other connection failure; preflight cannot
tell these apart (its remedy text mentions only the firewall, proxy and certificates), and it does
not look at the TLS version it negotiated (see [Requirements](#requirements)). It does not know
which source addresses Memento allowed: any HTTP answer counts as reachable, so a `PASS` does not
show that your address is allowed, and it tests the address of the machine it runs on. If this
check fails and the network path is open, test TLS 1.3 to the replica as described under
`replica_unreachable` in [Troubleshooting](#troubleshooting), and check the source addresses with
Memento.

A check that cannot run because an earlier one failed is shown as `SKIP`, with the reason; a
skipped check is not a pass. The origin checks are skipped while `git`, `tmpdir` or
`provider-config` fails, because the probe needs all three; `replica-https` needs `git` and `tmpdir`
and a valid pin, and is skipped while the replica's name does not resolve. When the key file
cannot be judged, `registration-token` still reports an unusable token file, but is otherwise
skipped, because whether a token is needed is then not known. The replica checks are skipped
while the pin or the proxy settings are not valid.

**What it does not do.** It does not enrol, register, authenticate to the gateway or send connector
data, and it is not a dry-run sync. Its only request to the platform
is the body-less `HEAD` described above, and the unauthenticated request to the replica host
described in the table. It does not check with the platform that the connector ID or the
registration token is valid. Whether the connector can push to the replica is reported by
`connector status` and in the portal once it is enrolled.

**Where to run it.** Run it where the connector runs, as the same user and with the same
environment, because the answer depends on the network, DNS, proxy settings and user it sees. A
throwaway container can differ from the deployed one (for example, it is not subject to the
Kubernetes network policy), so on Kubernetes prefer the running pod.

Docker, before the first start (run it from the shell that defined `gitsync_dir` and `gitsync_image`
in [Option A](#option-a-docker)). Use the same mounts and environment files as your run command: the
data volume read-write, because the `key-file` check writes and removes a small probe file there,
and the `gitsync-secrets` volume and `registration.env`, or the `registration-token` check fails.
Add any other extra `-v` mounts your run command has, for example a volume holding a `token_file`
credential, or the `provider-config` check cannot read them:

```bash
docker run --rm --read-only --cap-drop ALL --security-opt no-new-privileges \
  -v gitsync-data:/data -v gitsync-tmp:/tmp -v gitsync-secrets:/run/secrets:ro \
  --env-file "$gitsync_dir/gitsync.env" --env-file "$gitsync_dir/registration.env" \
  "$gitsync_image" connector preflight
```

After the connector has registered and you have removed the registration token, leave
`registration.env` and the `gitsync-secrets` volume out of the command. Until you remove the token,
a preflight run after the first successful connection shows `WARN` for `registration-token`: the
connector is enrolled, so the token is no longer needed. That warning is expected, and removing the
token clears it.

Docker, against the running container:

```bash
docker exec mkonnect-gitsync /mkonnect-gitsync connector preflight
```

Kubernetes (the chart's pod runs from the moment it is installed, before it is enrolled):

```bash
kubectl exec --namespace "$NAMESPACE" deploy/mkonnect-gitsync -- /mkonnect-gitsync connector preflight
```

Add `--json` for a machine-readable result. It is one object with `version` (currently `1`), `ok`
(`false` if any check failed), a `summary` of counts, and a `checks` array of `id`, `status`
(`pass`, `warn`, `fail` or `skip`), `detail` and `remedy` (null when there is nothing to fix). Fields
are only ever added within a version.

Configure your git server credentials (next section) and run it again: with no provider configured,
the origin checks have nothing to test and report a warning.

## Configure your git server credential

git-sync only uses a credential against a repository whose origin URL has the same scheme, host,
and port as a **provider** you have configured. Each provider has a name you choose, a base URL
(the scheme and host of your git server, such as `https://git.example.com`), and optionally a
credential. Each host may be configured once. A repository whose host is not configured is
reported as `origin_access_denied` and never contacted with a credential.

Token rules: at least 16 characters; given only on standard input (`--token`, which would be
visible in the process list and shell history, is rejected); an authentication mode requires an
`https://` base URL. A provider name is 1 to 64 letters, digits, `.`, `_`, or `-`.

**Bearer or basic.** With `bearer`, git-sync sends the token as `Authorization: Bearer <token>`. With
`basic`, it sends `Authorization: Basic` with the username and the token (or password), which
`--username` supplies; `basic` requires `--username` and `bearer` rejects it. Use the mode that
your git server documents for authenticating `git fetch` over HTTPS with an access token. Some
servers' HTTP git endpoint accepts only HTTP Basic. GitLab, as an example, documents cloning with
an access token as the Basic password together with a non-blank username: for such a server use
`--auth basic` with `--username` set to a non-blank name, and use `bearer` only for a server that accepts it.
(This is the vendor's documented behaviour; it has not been tested here against a live instance
with a valid token.) The mismatch is easy to miss: with `bearer` against a server that does not
accept it, a private repository fails as `origin_access_denied`,
and a **public** repository syncs without using the credential at all. With neither mode,
requests carry no credential. Use a dedicated service account with read-only access (see
[Use a least-privilege git account](git-sync-security.md#use-a-least-privilege-git-account)).

**Docker.** Read the token without echoing it and pipe it in. Run from Bash or Zsh:

```bash
printf 'Paste git access token: ' >&2
IFS= read -r -s GIT_TOKEN
```

Enter the token at the prompt, then run the rest (a separate block, so that pasting cannot feed it to the prompt):

```bash
printf '\n' >&2
```

Then run **one** of the next two commands. For a bearer token:

```bash
printf %s "$GIT_TOKEN" | docker exec -i mkonnect-gitsync /mkonnect-gitsync \
  connector config set internal-git --base-url https://git.example.com --auth bearer --token-stdin
```

Or, for HTTP Basic (username and token/password), set `GIT_SERVICE_ACCOUNT` to the service
account's user name and run this instead:

```bash
printf %s "$GIT_TOKEN" | docker exec -i mkonnect-gitsync /mkonnect-gitsync \
  connector config set internal-git --base-url https://git.example.com \
  --auth basic --username "${GIT_SERVICE_ACCOUNT:?set GIT_SERVICE_ACCOUNT}" --token-stdin
```

Then clear the token from the shell and check the result (the credentials are shown masked):

```bash
unset GIT_TOKEN
docker exec -i mkonnect-gitsync /mkonnect-gitsync connector config list
docker exec -i mkonnect-gitsync /mkonnect-gitsync connector status
```

The running connector picks the change up within a few seconds (see
[Reloading the provider configuration](#reloading-the-provider-configuration)); it needs no restart.

**Kubernetes.** The same commands work with `kubectl exec -i --namespace "$NAMESPACE"
deploy/mkonnect-gitsync -- /mkonnect-gitsync connector ...` when you let git-sync manage the file in its volume
(`/data/git-sync.json`, owner-only). The recommended approach is to keep the credential in a Secret
you control (which can itself come from Vault or the External Secrets Operator) and mount it. The
creation step uses a short-lived local file, so create it with restrictive permissions outside your
checkout and remove it afterwards:

```bash
secret_dir="$(umask 077 && mktemp -d)"
providers_file="$secret_dir/git-sync.json"
(umask 077 && cat > "$providers_file" <<'EOF'
{
  "internal-git": {
    "base_url": "https://git.example.com",
    "auth": "bearer",
    "token": "REPLACE_WITH_ACCESS_TOKEN"
  }
}
EOF
)
# Replace the placeholder in a local editor; do not paste a real token into this shell block.
${EDITOR:-vi} "$providers_file"
kubectl create secret generic mkonnect-gitsync-providers --namespace "${NAMESPACE:?set NAMESPACE}" \
  --from-file=git-sync.json="$providers_file" && rm -r "$secret_dir"
```

Then point the chart at the Secret. This command only changes a value, so it first reads the chart
version you run into `CHART_VERSION` and keeps the release on it; without `--version`, Helm would
also move the release to the newest chart:

```bash
CHART_VERSION=$(helm list --namespace "${NAMESPACE:?set NAMESPACE}" --filter '^mkonnect$' --output json | jq -r '.[0].chart // empty | sub("^mkonnect-"; "")')
helm upgrade mkonnect oci://public.ecr.aws/h2a8k0r3/mkonnect \
  --namespace "$NAMESPACE" --version "${CHART_VERSION:?could not read the installed chart version; check NAMESPACE}" \
  --reset-then-reuse-values \
  --set gitSync.providerConfig.secretName=mkonnect-gitsync-providers
```

Each entry has `base_url` (required), `auth` (`bearer`, `basic`, or omitted for none), `username`
(basic only), and the credential: either `token` or `token_file` (see
[Reading the credential from a file](#reading-the-credential-from-a-file-token_file)). Unknown
fields are rejected. The Secret is mounted read-only at
`/etc/mkonnect-gitsync-providers/` (mode `0440`, group-readable through the pod's `fsGroup`),
outside the data volume, so `connector config set` cannot modify it: change it by updating the
Secret. The mirrors stay on the data volume under `/data/mirrors`.

### Reading the credential from a file (`token_file`)

Instead of an inline `token`, a provider can name a file that holds the credential. Use it where
the credential is delivered as a file (a Docker volume or secret, a mounted Kubernetes Secret, a
secrets-manager agent) so it never has to be copied into the provider configuration:

```json
{
  "internal-git": {
    "base_url": "https://git.example.test",
    "auth": "bearer",
    "token_file": "/run/secrets/git/git-token"
  }
}
```

- A provider with an authentication mode has **exactly one** of `token` and `token_file`. Setting
  both, or neither, is an error, as is `token_file` without `auth`. The path must be absolute. A
  key counts as set even when its value is empty: `"token_file": ""` is an error, not a missing
  credential (only an absent key, or `null`, counts as not set).
- The file holds the credential and nothing else. **One trailing newline (`\n`) is removed; nothing
  else is trimmed.** An empty file, a Windows line ending (`\r\n`), a second line or blank line,
  leading or trailing spaces, control or invisible characters (including a byte-order mark), and
  text that is not valid UTF-8 are all refused, rather than quietly changing the credential that is
  sent. The size limit is 4096 bytes, and the usual token rules (at least 16 characters) apply.
- The file is read when the provider configuration is loaded: at startup, and again on every
  [reload](#reloading-the-provider-configuration), which a change to the token file (or to the
  provider configuration) triggers. Rotating the credential means overwriting the file; git-sync
  stops syncs still using the old one and syncs again with the new. A symbolic link is followed (a Kubernetes Secret volume uses one);
  the checks below apply to the file it leads to.
- `connector config list` shows such a provider as `bearer *** (token_file)`, without the path.
  `connector config set` cannot create one: write the file. Running `config set` for a *different*
  provider keeps the `token_file` entry as it is. Running it for the same provider replaces the
  entry with an inline token.
- No message or log line contains the credential or any of the file's content; errors name the
  provider and what is wrong with the file.

What git-sync checks on each file before using it:

| Condition | Token file (`token_file`) | Provider configuration file |
|---|---|---|
| Not a regular file, or too large | Refused | Refused |
| Writable by its group or by others | **Refused** | Tightened to `0600`. If that is not possible (a read-only mount, or a file another user owns, which git-sync never changes), refused unless the mode already denies all access to others and any write by the group |
| Readable by its group or by others | **Warning, once per file**: the file is never changed. Docker secrets default to `0444`, and a read-only Kubernetes Secret mount cannot be tightened, so refusing would make `token_file` unusable there | Tightened to `0600`; on a read-only mount accepted when only the group can read |
| Owner is neither the user running git-sync nor `root` | **Refused** | Refused if the file names a `token_file`. Otherwise only a **warning in this release**; a later release will refuse to start. Make the user running git-sync (uid 65532 in the image) or `root` the owner now |
| Directory lets other users rename files in it | Warning, once per file. Someone who can write there can swap the file, or a symbolic link to it, for another file. Only the directory of the path as configured is checked, not where a symbolic link leads | Warning, once per file |

The provider configuration gets the stricter owner check when it uses `token_file` because it then
decides which local file is sent to which git server: someone who could edit it could point a
provider at any file the connector can read.

Where this matters:

- **Docker.** Keep the credential in a volume, as for the registration token, so that the file is
  owned by uid 65532 and `0600`. A file bind-mounted from the host, including a Compose file-based
  secret, keeps the host file's owner and is refused unless that owner is `root` or uid 65532.
  Swarm secrets are `root`-owned and `0444`, so they work and log the read warning.
- **Kubernetes.** Secret files are `root`-owned and readable by the pod user through `fsGroup`,
  so the read warning on every start is expected and harmless there. The Helm chart does not yet
  mount an extra Secret for this, so the ready-made setup is the provider configuration Secret
  above; use `token_file` with a volume you add to the Deployment yourself.

An example for Docker. It stores the credential in its own volume (not `gitsync-secrets`, which
you delete after registration), writes a provider configuration that points at it, and mounts the
volume read-only. Run it from Bash or Zsh, with `$gitsync_image` set as in
[Option A](#option-a-docker):

```bash
docker volume create gitsync-git-credential
printf 'Paste git access token: ' >&2
IFS= read -r -s GIT_TOKEN
```

Enter the token at the prompt, then run the rest (a separate block, so that pasting cannot feed it to the prompt):

```bash
printf '\n' >&2
printf %s "$GIT_TOKEN" | docker run --rm -i --entrypoint sh -v gitsync-git-credential:/data "$gitsync_image" \
  -c 'umask 077; cat > /data/git-token'
unset GIT_TOKEN

# This replaces the whole file: if /data/git-sync.json already holds providers, include them here.
docker run --rm -i --entrypoint sh -v gitsync-data:/data "$gitsync_image" \
  -c 'umask 077; cat > /data/git-sync.json' <<'JSON'
{
  "internal-git": {
    "base_url": "https://git.example.test",
    "auth": "bearer",
    "token_file": "/run/secrets/git/git-token"
  }
}
JSON
```

Then add `-v gitsync-git-credential:/run/secrets/git:ro` to the `docker run` command that starts
git-sync and restart it. To rotate, overwrite `/data/git-token` in the volume the same way;
git-sync picks it up within seconds, without a restart.

**Check the file before you rely on it.** `connector config check` loads the provider configuration
the way git-sync does at startup and reports every problem with the providers at once, instead of
the first one the connector would stop at. (A problem with the file as a whole, such as unreadable,
not JSON, or an unknown field, stops the check just as it stops the connector, so it is reported
alone.) It contacts no server and never prints a credential, or any value from
the file: for each valid provider it shows the name, the canonical host key a repository's origin
URL must resolve to, the authentication mode, and where the credential comes from (`inline
token`, stored in the file, or `token_file`).

```bash
docker exec -i mkonnect-gitsync /mkonnect-gitsync connector config check
```

```text
=== Providers ===
  NAME      HOST KEY                      AUTH    CREDENTIAL
  internal  https://git.example.com:443   bearer  inline token

=== Errors ===
  [credentials] provider "other" (field token): token must be at least 16 characters
```

The check also reads every `token_file` and applies the
[checks above](#reading-the-credential-from-a-file-token_file) to it, so it reports a file that is
missing, unreadable, or has the wrong owner or mode, and a malformed token, as problems of the
provider under `credentials` (field `token_file`). A configuration that has any other problem opens
no token file, so those are reported once the rest is fixed. A token file that group or others can
read is not an error and is logged as a warning, as at startup. Because the check reads these files
as the user running it, run it as the user git-sync runs as (for example with `docker exec`, without
`-u 0`, which would see files owned by uid 65532 as foreign).

Each error starts with a class: `file` (cannot be read, is not a regular file, is too large, or has
unsafe permissions), `syntax` (not one JSON value), `schema` (an unknown field, or a setting that is
not a string), `provider_name`, `base_url`, `credentials`, or `duplicate_host`, followed by the
provider and the field at fault. A provider name or field that is not valid is described by its
position or length, never repeated. The command exits non-zero if the connector would refuse the
file. It checks the file named by `GIT_SYNC_CONFIG_FILE`, else `/data/git-sync.json` (there is no
path option, so it cannot read a different file from the one git-sync reads); a missing file at the
default path (`/data/git-sync.json`) is only reported, since git-sync then starts with no providers,
but a missing file at any other path is an error. Run it as the user git-sync runs as and with the same
environment: like git-sync, it tightens the file to owner-only (`0600`) where it is allowed to, and
it warns when the file was wider than that.

### Reloading the provider configuration

git-sync watches the provider configuration while it runs, so adding a provider, rotating a
credential, or revoking one takes effect without a restart, within a few seconds of the file
changing.

- **How it notices.** Every 5 seconds git-sync reads the provider file, and each token file it
  names, and compares them with what it loaded. A change is applied only after it has been seen twice, one second apart, so a file that is
  still being written, or that is saved in several steps, is not applied half-way, and a file that
  changes and changes back is not applied at all. On Kubernetes this covers a Secret mounted as a
  volume, which the kubelet updates in place; the kubelet delivers an updated Secret to the pod
  only after a delay (often a minute or more), and nothing git-sync does can shorten it.
- **Apply it now.** Send `SIGHUP` to the process to skip git-sync's own wait (it re-reads the file
  at once; it cannot make the file arrive sooner):

  ```bash
  docker kill --signal=HUP mkonnect-gitsync
  ```

  or, on Kubernetes:

  ```bash
  kubectl exec --namespace "$NAMESPACE" deploy/mkonnect-gitsync -- kill -HUP 1
  ```

  `SIGHUP` used to end the process; it now means "reload". The log says what happened either way.
- **A provider is removed, or its credential changes.** A sync that is using it is stopped at
  once (its git processes are killed) and what it had done is discarded: its result is never
  reported or remembered, and the cancelled sync pushes nothing. (What it had already fetched stays in
  the mirror and is pushed by the next sync.) If the credential changed,
  the repository is synced again straight away with the new one. Syncs that use other providers
  are not touched, and a change that leaves a provider as it was does nothing. A rotation that
  happens more often than your longest sync takes starves that sync, because every rotation
  restarts it.
- **A provider is added.** Repositories that were reported as `origin_access_denied` with
  `host not configured locally` start syncing; you do not need Memento to resend anything.
  Repositories whose provider was removed report `origin_access_denied` with that same detail.
- **The configuration cannot be used** (the provider file is not valid, a value is rejected, it is
  unreadable, its mode is too open and cannot be tightened, or a token file exists but cannot be
  used, for example because it is empty while being rewritten; a mode git-sync can tighten, as at
  startup, is simply tightened). git-sync keeps using the last configuration that worked, for as
  long as it takes you to fix it, and logs one line saying that it cannot be used, with the kind of
  problem (`file`, `syntax`, `schema`, `provider_name`, `base_url`, `credentials` or
  `duplicate_host`), once for each different content (again if the files go back to a working
  state and then to the same bad content). It never logs anything taken from the files. Run
  `connector config check` for the details. This is not reported to Memento; check the log after an
  edit you expect to take effect.
- **The provider file is deleted.** After the same short wait git-sync treats the configuration as
  empty: every provider credential is revoked, running syncs are stopped, and every repository
  reports `origin_access_denied` until the file is back. The log says so as an error. A mount that
  briefly removes the file while it is replaced is covered by the wait.
- **A token file is deleted.** After the wait, the provider that read its credential from it is
  dropped, like a removed provider (its syncs are stopped and its repositories are denied), and the
  other providers carry on. The log says so as an error. If the file comes back, so does the provider.
  A token file that is merely unreadable or unusable does not do this (see above).
- **Only the provider configuration is reloaded.** The replica host pin (`GIT_SYNC_REPLICA_HOST`),
  the registration token file, the path of the signing key and every other setting are read once at
  startup, and changing them needs a restart:

  ```bash
  docker restart mkonnect-gitsync
  ```

  or, on Kubernetes:

  ```bash
  kubectl rollout restart deployment/mkonnect-gitsync --namespace "${NAMESPACE:?set NAMESPACE}"
  ```

While syncing is suspended for a critical update, a rotation still stops the syncs that use the old
credential, but the repository is next synced when the suspension ends and its schedule falls due.

Each reload that changes something re-runs the check that the configured git servers are reachable.
`connector status` shows what a command-line session can see (see [Verify](#verify)); the state of
enrollment and the reason a repository failed are shown in the Memento portal.

## Verify

git-sync should register and connect within a few seconds.

- **Portal:** the git-sync connector shows as connected, with a recent heartbeat. Once a provider
  is configured, the portal also shows a reachability result for your git servers (one combined result,
  the worst across the servers you configured: `reachable`, `access_denied`, or `unreachable`), before
  any repository is added. What it exercises depends on whether the platform has sent repositories
  yet:
  - **Before the first configuration is accepted,** git-sync checks each git server's base URL
    (`git ls-remote` against it), about every 30 seconds. `reachable` then does not prove that the
    credential works: only a 401 or 403 from the base URL reads as `access_denied`, so a server that
    answers its base URL without a credential, or redirects it to a sign-in page, reads `reachable`
    with a wrong token.
  - **After the first configuration is accepted,** git-sync checks a **repository you listed**
    instead, with the credential and the classifier a sync uses, so the check and a sync cannot
    disagree about one failure. For each git server it picks one repository that git-sync can sync
    and that synced successfully (else the one with the lowest repository ID), and keeps to it: it
    changes only when the outcome of a sync does, or when repositories are added or removed. A server
    with no repository git-sync can sync is still checked at its base URL. A server that refuses the
    credential (401) reads `access_denied`: a server that redirects its
    base URL to a sign-in page no longer reads `reachable` with a wrong token. A 403 or 404, or a
    redirect, on a listed repository is about that repository, not about the server: it reads
    `reachable`, and the repository's own status says what is wrong. After a 403, a 404 or a redirect,
    git-sync tries one other repository before reporting, so one deleted or moved repository does
    not colour the result. The check lists the repository's branches (`git ls-remote --heads`) and is
    limited to 15 seconds, so a repository with a very large number of branches, or a very slow link to
    the server, can read `unreachable` while syncs succeed.
    A server that cannot be reached (DNS, firewall, proxy, certificate, a server error or a timeout)
    reads `unreachable`.

  The result is re-checked about every 15 minutes while a server answers cleanly and about every
  5 minutes while it does not, so recovery shows quickly, and it keeps being reported once
  repositories are syncing. A server whose credential was refused is not contacted again until the
  hold described under [A rejected credential holds back every repository that uses it](#a-rejected-credential-holds-back-every-repository-that-uses-it)
  ends: the check reports `access_denied` without a request, and a refusal the check meets starts the
  same hold. The result also carries two optional fields for newer consumers, `scope` (`host` for a
  base URL check, `repository` for a repository check) and `error_type` (the repository error type,
  for example `origin_access_denied` or `origin_url_redirected`); a consumer that ignores them reads
  the same three values as before. The result is absent while no provider is configured, until the
  first check has finished, and when the check cannot run at all (for example git is missing from
  the image; the log says `origin reachability check could not run`). After you add repositories,
  each shows its sync state, when it last succeeded, and the outcome of its last attempt (see
  [Run state](#run-state)).
- **Command line:** `connector status` prints the replica host pin as the process sees it in its
  environment, the configured providers (credentials masked), and, for each repository, when it was
  last attempted and last succeeded, how long that took, how many refs it pushed, the time of the
  newest commit across the branches and tags at your git server, and its default branch. It reads the [run state](#run-state) file, so it works
  while git-sync is stopped, but it cannot show a sync in progress or why an attempt failed:
  `LAST ATTEMPT` later than `LAST SUCCESS` means the latest attempt did not succeed. `--absolute`
  prints timestamps instead of "5m ago", and `--json` prints only the sync state as a JSON object
  with UTC timestamps. Run it as the user git-sync runs as and with the same environment, or it may
  read a different directory (it says so when it finds no state).

  ```bash
  docker exec -i mkonnect-gitsync /mkonnect-gitsync connector status
  ```

- **Docker logs:**

  ```bash
  docker logs mkonnect-gitsync
  ```

  A healthy start logs `mkonnect-gitsync starting` with the connector ID, the gateway, and the
  number of configured providers, and `replica host pinned`. When the platform sends repositories
  you will see `git_sync_config accepted`, then `sync complete` (or `sync failed` with an error
  type) per repository.
- **Kubernetes:** `kubectl logs deploy/mkonnect-gitsync --namespace "$NAMESPACE"` and
  `kubectl get pods --namespace "$NAMESPACE" -l app.kubernetes.io/name=mkonnect-gitsync`.

The Kubernetes startup probe only checks that the binary starts. It says nothing about the
configuration: a pod can be `Running` and `Ready` while git-sync is not syncing (for example
because its configuration was rejected). Always check the logs and the portal.

Each repository is in one of four states in the portal:

| State | Meaning |
|---|---|
| `pending` | Configured, but not synced yet: since git-sync started, or since the repository's origin, replica or credential changed. It stays `pending` while syncing is suspended. An earlier last-success time, if there is one, is still shown. |
| `syncing` | A sync is queued or running. A repository waiting for a free slot is `syncing` too. |
| `ok` | The last sync succeeded. It may carry a warning such as `lfs_not_replicated`. |
| `error` | The last sync failed, or the repository cannot be synced at all (no provider for its host, or an unusable replica configuration), with one of the types in [Troubleshooting](#troubleshooting). |

If a repository shows an error, see [Troubleshooting](#troubleshooting).

## Remove the registration token

Only remove the registration token after the portal shows the connector as **connected**. Until
then keep the token (the `gitsync-secrets` volume, or the Kubernetes Secret) so a failed first
start can be retried.

**Docker:** recreate the container without the token volume and without `registration.env`, then
delete the volume. The two go together: if `REGISTRATION_TOKEN_FILE` is set, the file must exist
and be readable only by its owner and group, so either keep both or remove both. The key is on
`gitsync-data`, so the new container reconnects without registering again:

```bash
gitsync_dir="${XDG_CONFIG_HOME:-$HOME/.config}/mkonnect-gitsync"
gitsync_image=$(docker inspect --format '{{.Config.Image}}' mkonnect-gitsync)
: "${gitsync_image:?could not read the image of the mkonnect-gitsync container}" &&
rm "$gitsync_dir/registration.env"
docker rm -f mkonnect-gitsync
docker run -d --name mkonnect-gitsync --restart unless-stopped \
  --read-only --cap-drop ALL --security-opt no-new-privileges \
  -v gitsync-data:/data \
  -v gitsync-tmp:/tmp \
  --env-file "$gitsync_dir/gitsync.env" \
  "$gitsync_image"
docker volume rm gitsync-secrets
```

The first command reads the image reference from the running container, so the replacement runs the
same image (the same tag or digest), with no need to remember a `RELEASE_ID` from an earlier shell.

**Kubernetes:** stop mounting it and delete the Secret. The `helm upgrade` only changes a value, so
it first reads the chart version you run into `CHART_VERSION`; without `--version`, Helm would also
move the release to the newest chart:

```bash
gitsync_dir="${XDG_CONFIG_HOME:-$HOME/.config}/mkonnect-gitsync"
rm "$gitsync_dir/registration.token"
CHART_VERSION=$(helm list --namespace "${NAMESPACE:?set NAMESPACE}" --filter '^mkonnect$' --output json | jq -r '.[0].chart // empty | sub("^mkonnect-"; "")')
helm upgrade mkonnect oci://public.ecr.aws/h2a8k0r3/mkonnect \
  --namespace "$NAMESPACE" --version "${CHART_VERSION:?could not read the installed chart version; check NAMESPACE}" \
  --reset-then-reuse-values \
  --set gitSync.config.registrationTokenSecret.name="" \
  --set gitSync.config.registrationToken=""
kubectl delete secret gitsync-registration-token --namespace "${NAMESPACE:?set NAMESPACE}"
```

If you passed the token with `--set-file`, earlier Helm release revisions still contain it; see the
note in the [Installation guide](installation.md#remove-the-registration-token-after-verification).
Using an existing Secret, as above, keeps the token out of Helm release history entirely.

## Sync schedule and retries

The platform sends no timer, so git-sync re-syncs every repository on its own schedule.

- **Interval.** A repository is synced again 15 minutes (the default interval) after its previous
  sync *finished*, give or take 10%, so repositories do not all fall due together. The first
  scheduled run of a newly configured repository (or one whose origin or replica changed, and of
  every repository after a restart) is spread out further: the interval plus a random delay of up
  to 2 minutes (at most the interval itself). git-sync looks for due repositories every 5 seconds,
  so a sync can start a few seconds late.
- **No pile-up.** A scheduled run is skipped for a repository that is still syncing (queued or
  running), and it is not made up afterwards. Because the interval is measured from the end of the
  previous sync, a slow repository is never synced back to back.
- **Immediate syncs.** An accepted configuration (the platform may re-send it, for example to renew
  push tokens) and an immediate-sync request from Memento both start a sync at once, whatever the
  schedule or the backoff below says, except that a credential the origin has just refused holds
  back the repositories that use it (see [A rejected credential holds back every repository that
  uses it](#a-rejected-credential-holds-back-every-repository-that-uses-it)). If the repository is
  already syncing, one more sync follows when it ends, however many requests arrived.
- **The platform can change the interval.** The configuration it sends may carry an interval from
  60 seconds to 24 hours; one that omits it gets the 15-minute default. A new interval applies
  without a restart. A value outside the range rejects the whole configuration with
  `limits_out_of_range` (see [Rejected configuration](#rejected-configuration-config_error)).
- **Only repositories that can be synced are scheduled.** A repository whose host has no
  provider on your side (`origin_access_denied` with `host not configured locally`), or whose
  replica configuration is unusable, is reported but not synced at all until that changes (for
  the first, add the provider (git-sync picks it up without a restart); for the second, the platform has to send a
  corrected configuration).

### Concurrency

By default up to four repositories sync at once, and the others wait for a free slot. A repository
that is waiting is reported as `syncing`, so with many repositories one can show `syncing` for a while
before git actually starts on it. Memento can change the number (see
[Limits the platform can send](#limits-the-platform-can-send)); a change takes effect without a
restart and never interrupts a sync that is already running.

### Failures and backoff

A failed sync is retried with a growing delay, so a persistent fault does not hammer your git
server or the replica. After *n* consecutive failures the next scheduled attempt waits
`interval × 2^(n−1)`, but never less than the interval and never more than one hour (or the interval, if that is
longer), plus a random
extra of up to 20% (a retry is never made sooner than that wait). With the default 15-minute
interval:

| Consecutive failures | Next scheduled attempt after |
|---|---|
| 1 | 15 to 18 minutes |
| 2 | 30 to 36 minutes |
| 3 or more | 60 to 72 minutes |

If the interval is longer than one hour, failures are retried at that interval (plus the extra).

Three failure types wait the longest delay straight away, from the **first** failure:
`origin_access_denied`, `credential_rejected`, and `push_token_expired` (at least one hour, or the
interval if that is longer, plus the extra). Retrying sooner cannot succeed until a credential or the
configuration changes, and repeated failed logins can lock a service account out.

The other failures, including `origin_url_redirected`, `replica_rate_limited`,
`replica_repository_not_found` and `origin_empty`, use the delays in the table above: a retry of those
adds no failed login. A corrected repository URL starts that repository over at once.

#### A rejected credential holds back every repository that uses it

Your git server credential belongs to a provider, not to a repository. When the origin refuses the
credential itself (HTTP 401, `Authentication failed`, or a request for a credential that git-sync
had none to give), retrying from every repository only adds failed logins to the service account's
history. So git-sync holds back **all repositories that use that provider's credential**, not just
the one that failed:

- For an hour from the rejection (the interval, if that is longer), nothing that uses the credential
  is started: not a scheduled sync, and not a sync that a configuration or a restart had queued
  behind the one that failed. A held-back repository keeps its last reported state and starts again
  by itself.
- When the hour is over, **one** repository tries, preferring one that has not just failed. If the
  origin accepts the credential, the others resume at once; if it refuses it again, they wait
  another hour from that refusal. The waits do not add up.
- A repository's own failures stay its own. A 403 or a 404 (`origin_access_denied` for a repository
  the credential cannot see), `origin_unreachable`, and the replica-side errors do not hold back
  other repositories, and neither does a provider without a credential. Some git servers answer 401
  for a repository the credential cannot access; if one repository does that, it holds back the
  others on its provider until its access is fixed.
- A **new credential** in the provider configuration lifts the hold straight away (see
  [Reloading the provider configuration](#reloading-the-provider-configuration)), as does any sync
  that succeeds. Rotating a different provider's credential changes nothing here.
- An **immediate sync** from Memento for one repository is still tried once, at most once a minute
  per repository. A request for all repositories at once starts none of the held-back ones.
- The log says `origin rejected the provider credential` when the hold starts, `sync deferred` for a
  sync it stopped, `probing a provider credential the origin refused` for the one retry, and
  `provider credential accepted again` when it ends.

The hold is kept in memory, like the rest of the backoff. After a restart each repository may try
once, but a sync still waiting for a free slot when the first rejection comes back is stopped. The
reachability check shown in the portal (see [Verify](#verify)) uses the same credential every few
minutes, so it is held back too: while a credential is held it reports `access_denied` for that
provider without contacting the server. A 401 that the check itself meets, on the repository it
dials, is the same evidence as one a sync meets: it starts the hold. (A server that is only asked for
its base URL, before the first configuration or because it has no repository to dial, does not.) A
configuration that lists repositories for a server whose credential was just refused can cost one more
failed login before the hold closes: the check and the first syncs start together.

A successful sync clears the backoff. A repository whose origin or replica changes in a new
configuration starts again with a fresh schedule; a configuration that leaves them unchanged (for
example a push-token refresh) keeps its backoff, though it still starts one attempt at once, and
that attempt's result counts as usual. The backoff is held in memory only: restarting git-sync
resets it, and after a restart repositories are synced when the platform next sends the
configuration. A sync cut short by shutdown counts as neither a success nor a failure.

To retry sooner after you fix a cause, ask Memento for an immediate sync or restart git-sync. A
credential you change in the provider configuration needs neither: git-sync syncs the repositories
that use it again as soon as it has loaded the change (see
[Reloading the provider configuration](#reloading-the-provider-configuration)).

### While syncing is suspended

If the gateway reports that a critical security update is required, git-sync starts no new sync,
neither scheduled nor requested (a sync already running is not cancelled), and keeps the results
it already has; repositories that have not synced yet stay `pending`. Its status carries
`suspended: critical_update_required` (how the portal shows it is up to the platform), and the log
says `gateway requires a critical security update`. Mirror cleanup is paused too. Upgrade to the
latest release. git-sync reads the flag again on every connection, so syncing resumes by itself
once the gateway no longer requires an update. When it resumes, repositories that fell due in the
meantime start spread over up to 2 minutes (less if the interval is shorter), not all at once.

### Limits the platform can send

The configuration may also carry resource limits. git-sync checks every value against its accepted
range and rejects the whole configuration if one is outside it (see
[Rejected configuration](#rejected-configuration-config_error)). A limit the configuration leaves out
goes back to its default. These are applied:

| Limit | Default | Accepted | Effect |
|---|---|---|---|
| Interval | 15 minutes | 60 s to 24 h | How often each repository is synced. |
| Concurrency | 4 | 1 to 32 | How many repositories sync at once. Changing it never interrupts a running sync: raising it starts waiting repositories at once, lowering it only holds back new starts until enough syncs finish. |
| Push timeout | 30 minutes | 60 s to 24 h | How long one push to the replica may run before it is reported as `push_timeout`. The fetch from your git server keeps its fixed 30-minute limit. |
| Pack threads, pack window memory | git's own | 0 to 64 threads; 0 or 16 to 65536 MiB | Passed to git as `pack.threads` and `pack.windowMemory`, for the fetch and the push, to bound CPU and memory on a small host. |
| Repository size ceiling | none | 0 (none), or 1 MiB to 10 TiB | After a fetch, a mirror larger than the ceiling is not pushed and the repository is reported as `repository_over_limit`. The check is on the mirror's size on disk, after the fetch: a repository far over the ceiling is still downloaded once, and its mirror is kept so the next fetch is incremental. The error repeats until git has reclaimed enough space or the ceiling is raised. |
| Push batch size | none | 0 (none), or 100 to 100000 refs | A push that would write more refs than this is made in batches of at most that many refs, so a very large repository is not sent in one request (see below). |

When pushes are batched, git-sync first asks the replica what a push would change (a request that
sends no data), writes the changed branches and tags in batches, and only after **every batch has
succeeded** makes one final push that also removes the refs that no longer exist on your git server.
If a batch fails, the token expires, or git-sync is stopped before that final push, nothing is
removed from the replica in that run and the next run continues from where the replica stands. The
batch size bounds the refs written per batch; the final push carries all the removals, and also
writes the few refs that cannot go in a batch (for example a name that git would find ambiguous next
to another ref). A repository whose mirror holds no more refs than one batch is pushed as before,
without the extra request.

## Data on the volume

Everything git-sync keeps lives on the data volume (`/data`). Each configured repository has one
bare mirror, and one small file records what happened to each repository.

| Path | Contents |
|---|---|
| `/data/gitsync-key` | The signing key. git-sync makes it itself and sends Memento only the public key. For the exception, see [The connector's key](setup.md#the-connectors-key). |
| `/data/gitsync-key.next` | A new signing key that the gateway has not confirmed yet, during the first registration and while the key is being replaced. Do not delete it. An empty `/data/gitsync-key.lock` beside it coordinates processes that share the volume. See [The connector's key](setup.md#the-connectors-key), which also covers restoring a backup and going back to an older version. |
| `/data/git-sync.json` | The provider configuration, unless it is mounted from a Secret. |
| `/data/mirrors/<64 hex characters>.git` | The bare mirror of one repository. |
| `/data/mirrors/run-state.json` | The [run state](#run-state). |
| `/data/mirrors/.mkonnect-gc-trash/` | Created the first time a mirror is removed and kept afterwards, normally empty; a mirror sits here only briefly while it is being deleted (see [Mirror cleanup](#mirror-cleanup)). |

The mirrors directory is `GIT_SYNC_MIRRORS_DIR` when that is set (the chart sets it to
`/data/mirrors`), otherwise a `mirrors` directory next to the provider configuration file.

### Mirror layout

A mirror's directory name is the SHA-256 of the repository ID, in lower-case hex, followed by
`.git`; the name never contains the repository ID itself. To find the mirror of a repository ID
(the IDs appear in the portal and in the logs), run:

Set `REPOSITORY_ID` to the repository ID, then run (on macOS, use `shasum -a 256` instead of
`sha256sum`):

```bash
printf %s "${REPOSITORY_ID:?set REPOSITORY_ID}" | sha256sum
```

A sync fetches only branches and tags into the mirror. Do not edit or add files in the mirrors
directory: git-sync treats a directory named like a mirror as its own. If a mirror is damaged (git reports it as
corrupt or not a repository), the next sync deletes and rebuilds it from the origin. Deleting a
mirror yourself while git-sync is stopped is safe for the same reason: the next sync downloads the
repository again in full.

### Run state

`run-state.json` is a small JSON file that remembers, for each repository, the outcome of its last
attempts, so a restart does not make a healthy repository look as if it never synced. For each
repository it holds:

- when the last attempt started, how long it took, and how many refs it created, updated or
  deleted on the replica (zero is normal when nothing changed);
- `last_success_at`, when the last successful sync finished. A sync that found nothing new counts
  as a success. It is carried unchanged through failed attempts, and stays **empty until the first
  success** (absent from the file, and reported as `null` in the status);
- the committer time of the newest commit across the origin's branches and tags, and the origin's
  default branch, as last learned (a failed attempt leaves the previous values);
- a hash that identifies the origin and replica the record was made against.

It holds no credential, URL, host name, path, or error text. The file is owner-only (`0600`),
written atomically, and written within a few seconds of a sync finishing; a clean shutdown writes
it out. After a restart, once the platform has sent the configuration, a repository shows `syncing`
(or `pending` while syncing is suspended) until its first sync since the restart finishes, but it
reports its earlier last-success time, duration and ref count right away.

A repository's record is dropped when its origin or replica changes, because the old success says
nothing about the new replica, and when the repository is no longer in the configuration (unless the
configuration lists no repositories at all, which is treated as a platform mishap, not a decision).

git-sync starts and syncs normally whatever the state of this file. It ignores the whole file, and
logs `ignoring run state file` with a reason, when it is unreadable, not a regular file,
writable by everyone, larger than 8 MiB, not valid JSON, from an unsupported version, or listing
more than 4096 repositories (the reasons are `unreadable`, `not_regular`, `world_writable`,
`oversized`, `corrupt`, `unsupported_version`, and `too_many_entries`). It drops and counts individual invalid entries (`dropped invalid run state
entries`). The effect is only that last-success times start from empty (null) until the next
success. To reset them yourself, stop git-sync and delete the file.

A failure to write it is logged as `run state write failed` with the step that failed, and never
fails a sync. The usual cause is a full or read-only volume.

### Mirror cleanup

When a repository leaves the platform's configuration, its mirror would otherwise stay on the
volume for good. git-sync removes it after a grace period:

1. A mirror counts as orphaned when no repository in the **currently accepted** configuration maps
   to it. A repository the platform still lists keeps its mirror even if its host is not
   configured on your side or it is failing.
2. The first time git-sync sees a mirror orphaned it writes a `.mkonnect-orphaned` file in the
   mirror with the time, and logs `mirror is no longer in the configuration; it will be removed
   after the grace period`. The mark survives restarts. If the repository returns to the
   configuration before the grace period ends, the mark is removed and the grace period starts
   over the next time.
3. Once the mirror has been orphaned for **seven days** it is moved into
   `.mkonnect-gc-trash/` and deleted, and git-sync logs `removed orphaned mirror`. A removal that
   fails or is interrupted is retried at the next sweep.

Sweeps run after every accepted configuration and every 6 hours, so a mirror is removed within about
6 hours of its seven days ending. They are deliberately cautious. Nothing is removed:

- while `GIT_SYNC_MIRROR_GC=off` is set (the value is not case-sensitive; any other value, or none,
  leaves cleanup on). git-sync logs `mirror cleanup is disabled` at start;
- before the platform has sent a configuration since git-sync started, and while the accepted
  configuration lists **no repositories**. Removing the last repository in Memento therefore
  does not free its mirror by itself; delete it yourself with git-sync stopped if you want the
  space back;
- while the latest configuration was rejected (see
  [Rejected configuration](#rejected-configuration-config_error)) or a critical update is required;
- while a sync of that mirror is queued or running;
- while the system clock reads before 1 January 2025, because a mark written with a wrong clock
  would look ancient later (git-sync logs `mirror cleanup skipped`). The grace period relies on a
  correct host clock.

Only directories named exactly like a mirror (64 lower-case hex characters and `.git`) are ever
removed; symbolic links, the run-state file and every other entry are left alone.

With Docker, add `GIT_SYNC_MIRROR_GC=off` to `gitsync.env` and recreate the container. The Helm
chart has no value for it yet. `kubectl set env deployment/mkonnect-gitsync GIT_SYNC_MIRROR_GC=off --namespace "$NAMESPACE"`
sets it on the running Deployment; check that it is still there after each `helm upgrade`, because
Helm manages that Deployment.

## Upgrading

Releases use calendar identifiers (`YYYYMMDD.n`). To move to the newest release, run the commands
below without a pin; to move to, or stay on, a specific release, set `RELEASE_ID` (Docker) or
`CHART_VERSION` (Helm), and for production pin the image by digest. Check first that the release has
a git-sync image (see
[Check that the release has a git-sync image](#check-that-the-release-has-a-git-sync-image)), which
also shows how to read the digest and the chart version from the same release.

**Docker:** pull the new image and recreate the container with the same volumes and env file. The
`docker pull` is what moves `latest` to the newest release. For a digest, use the commented form:

```bash
gitsync_dir="${XDG_CONFIG_HOME:-$HOME/.config}/mkonnect-gitsync"
gitsync_image=public.ecr.aws/h2a8k0r3/memento-gitsync:${RELEASE_ID:-latest}
# To pin by digest instead (GIT_SYNC_IMAGE_DIGEST from the release check):
# gitsync_image=public.ecr.aws/h2a8k0r3/memento-gitsync@${GIT_SYNC_IMAGE_DIGEST:?set GIT_SYNC_IMAGE_DIGEST}
docker pull "$gitsync_image" &&
docker rm -f mkonnect-gitsync &&
docker run -d --name mkonnect-gitsync --restart unless-stopped \
  --read-only --cap-drop ALL --security-opt no-new-privileges \
  -v gitsync-data:/data \
  -v gitsync-tmp:/tmp \
  --env-file "$gitsync_dir/gitsync.env" \
  "$gitsync_image"
```

If the pull fails, nothing else runs and the container keeps running the version it has.

**Helm:** which command to run depends on whether you pinned a digest earlier. A pinned digest stays
set (that is what `--reset-then-reuse-values` keeps), so it must be changed together with the chart
version, or the image would not move while the chart does.

- **No digest pinned**, newest release: no `--version`. The image tag follows the new chart's
  `appVersion`.

  ```bash
  helm upgrade mkonnect oci://public.ecr.aws/h2a8k0r3/mkonnect \
    --namespace "$NAMESPACE" --reset-then-reuse-values
  ```

- **No digest pinned**, a specific release: set `CHART_VERSION` to its chart version first.

  ```bash
  helm upgrade mkonnect oci://public.ecr.aws/h2a8k0r3/mkonnect \
    --namespace "$NAMESPACE" --version "${CHART_VERSION:?set CHART_VERSION}" --reset-then-reuse-values
  ```

- **A digest pinned** (or you want to pin one now): set `CHART_VERSION` and `GIT_SYNC_IMAGE_DIGEST`
  from the same release's metadata (see the release check above).

  ```bash
  helm upgrade mkonnect oci://public.ecr.aws/h2a8k0r3/mkonnect \
    --namespace "$NAMESPACE" --version "${CHART_VERSION:?set CHART_VERSION}" --reset-then-reuse-values \
    --set gitSync.image.digest="${GIT_SYNC_IMAGE_DIGEST:?set GIT_SYNC_IMAGE_DIGEST}"
  ```

Without a pinned digest, the image tag follows the chart's `appVersion`, so the upgrade fails to
pull if that release has no git-sync image. If you pinned `gitSync.image.tag`, update that instead.

> **Warning:** keep `--reset-then-reuse-values` (or repeat all your `gitSync.*` values with `-f`)
> on every upgrade. A plain `helm upgrade` resets `gitSync.enabled` to `false`, which deletes the
> git-sync Deployment **and its volume with the signing key and all mirrors**; you would then have
> to register the connector again with a new token. See [Uninstalling](#uninstalling).

> **Downgrading:** a release older than the one that introduced `token_file` rejects the field as
> unknown and will not start. Before you downgrade, replace each `token_file` entry with an inline
> `token` (for example with `connector config set`) or restore a configuration that has none.

The key, provider configuration, mirrors, and run state are on the volume, so the connector
reconnects with its existing key and syncs incrementally. A sync that is running when the container
stops is cancelled; the repository is synced again once the platform sends its configuration to the
restarted connector. The failure backoff is not kept across a restart (see
[Failures and backoff](#failures-and-backoff)). If the gateway reports that a critical security
update is required, git-sync starts no new sync until you upgrade (see
[While syncing is suspended](#while-syncing-is-suspended)).

## Uninstalling

Removing git-sync means stopping it, deleting what it keeps, revoking the credential it used on your
git server, and removing the connector in the Memento portal. This leaves the API connector
untouched unless noted.

Decide first whether you are removing git-sync for good or only pausing it. **Deleting the data
volume deletes the signing key**, and a connector without its key can only come back by registering
again with a new one-time registration token. To pause, stop the workload and keep the volumes
(see the first step of each section below). On Kubernetes a pause does not last: the chart fixes
the replica count at 1, so the next `helm upgrade` or GitOps sync starts git-sync again.

### What git-sync leaves on your systems

| What | Docker | Kubernetes (Helm) | Holds |
|---|---|---|---|
| Workload | container `mkonnect-gitsync` | Deployment `mkonnect-gitsync` (for a release named `mkonnect`) and its pod | no data of its own |
| Data volume | volume `gitsync-data` | PersistentVolumeClaim `mkonnect-gitsync-data` | signing key, the provider configuration (if you kept it on the volume, for example with `connector config set`), the mirrors (a full copy of the history behind every replicated branch and tag), and the run state |
| Scratch volume | volume `gitsync-tmp` | `emptyDir`, removed with the pod | temporary files of syncs in progress |
| Registration token | volume `gitsync-secrets` and file `registration.env`, if you did not already [remove them](#remove-the-registration-token) | Secret `gitsync-registration-token` (the name you chose) or the Secret the chart created (named `FULLNAME-gitsync-registration`, for example `mkonnect-gitsync-registration`; Helm deletes it with the Deployment), and the file `registration.token` in the git-sync directory on your workstation | the one-time token |
| Provider configuration and git credential | `gitsync-data`, and any volume you mounted for a `token_file` (for example `gitsync-git-credential`) | the Secret you mounted as the provider configuration, and any Secret behind a `token_file` | your git server credential, in cleartext |
| CA bundle for git | the file you mounted | the Secret named by `gitSync.caBundle.secretName` | public certificates only |
| Settings | `gitsync.env` in the git-sync directory on the host | the `gitSync.*` values in the Helm release and its history, and in any values file you keep | the gateway URL, connector ID and replica host; also the registration token, if you passed it with `--set-file` |
| Image | on the host that ran it | on each node that ran it | the git-sync image |

### Docker

1. Note the image it runs (step 3 removes it), then stop the container. Nothing else runs it, and
   it makes no connection once stopped.

   ```bash
   gitsync_image=$(docker inspect --format '{{.Config.Image}}' mkonnect-gitsync)
   docker stop mkonnect-gitsync
   ```

   If you only want to pause git-sync, stop here: `docker start mkonnect-gitsync` resumes it with its
   key and mirrors.

2. Remove the container and delete the volumes. This deletes the signing key, the provider
   configuration, every mirror and the run state. `docker volume ls` shows which of the other
   volumes still exist.

   ```bash
   docker rm mkonnect-gitsync
   docker volume rm gitsync-data gitsync-tmp
   # Only if you have not already removed the registration token
   docker volume rm gitsync-secrets
   # Only if you created it for a token_file
   docker volume rm gitsync-git-credential
   ```

3. Delete the settings kept on the host, and the image if nothing else uses it:

   ```bash
   gitsync_dir="${XDG_CONFIG_HOME:-$HOME/.config}/mkonnect-gitsync"
   rm -r "$gitsync_dir"
   docker image rm "$gitsync_image"
   ```

   If the git server credential also lived in a file or a secret manager you keep outside Docker,
   delete it there.

### Kubernetes (Helm)

1. To pause only, scale the Deployment down. The claim and its data remain, and
   `--replicas=1` resumes it. The chart sets `replicas: 1` and has no value for pausing, so the
   next `helm upgrade` or GitOps sync undoes the scale-down and starts git-sync again; pause it
   only while nothing applies the chart:

   ```bash
   kubectl scale deployment/mkonnect-gitsync --replicas=0 --namespace "${NAMESPACE:?set NAMESPACE}"
   ```

2. To remove git-sync, disable it. Keep `--reset-then-reuse-values`, so the API connector's settings
   are kept:

   ```bash
   CHART_VERSION=$(helm list --namespace "${NAMESPACE:?set NAMESPACE}" --filter '^mkonnect$' --output json | jq -r '.[0].chart // empty | sub("^mkonnect-"; "")')
   helm upgrade mkonnect oci://public.ecr.aws/h2a8k0r3/mkonnect \
     --namespace "$NAMESPACE" --version "${CHART_VERSION:?could not read the installed chart version; check NAMESPACE}" \
     --reset-then-reuse-values --set gitSync.enabled=false
   ```

   > **Warning: this deletes the git-sync data.** Disabling git-sync (and a plain `helm upgrade` that
   > drops the `gitSync.*` values) removes the Deployment, ServiceAccount, NetworkPolicy and the
   > `PersistentVolumeClaim` (`mkonnect-gitsync-data`) with the signing key and every mirror. The
   > chart does not keep the claim, so removing git-sync never leaves a forgotten copy of your source
   > code behind in the cluster. `helm uninstall` does the same, and removes the **whole release**,
   > including the API connector.

3. Check what the cluster kept. Your storage class's reclaim policy decides whether the
   underlying disk is deleted with the claim; check with `kubectl get pv`, and delete a volume
   that is retained. Treat disposal of that disk as disposal of a copy of the replicated
   repositories.

4. Delete the Secrets you created yourself; the chart does not remove them. The names below are the
   ones used in the examples in this guide, so use yours if they differ:

   ```bash
   # If you did not already remove it
   kubectl delete secret gitsync-registration-token --namespace "${NAMESPACE:?set NAMESPACE}"
   # Holds your git server credential
   kubectl delete secret mkonnect-gitsync-providers --namespace "${NAMESPACE:?set NAMESPACE}"
   # If you mounted a CA bundle
   kubectl delete secret mkonnect-gitsync-ca --namespace "${NAMESPACE:?set NAMESPACE}"
   ```

   Then delete the files kept on your workstation (`registration.token`, and any other local copy of
   the credential):

   ```bash
   rm -r "${XDG_CONFIG_HOME:-$HOME/.config}/mkonnect-gitsync"
   ```

   A registration token you passed with `--set-file` is also in earlier Helm release revisions (see
   the note in [Remove the registration token](#remove-the-registration-token)); to purge it,
   remove those revisions according to your Helm and cluster policy.

5. Remove git-sync's values from any values file, pipeline or GitOps repository that sets
   `gitSync.*`, or the next apply enables it again.

### Revoke the git server credential

git-sync only ever reads from your git server, so nothing it wrote needs reverting there. Its
credential stays valid until you revoke it, whether or not git-sync still exists, so revoke it at
the source:

- Revoke or delete the access token you created for git-sync, or disable or delete its service
  account. Do this even if you deleted every volume: copies of the token may remain in
  backups and in snapshots of the data volume.
- Because the credential is held only on your side, there is nothing to revoke on the Memento side
  for it.
- git-sync's own signing key authenticates the connector to the gateway. A copy of it that survives
  in a backup or a snapshot of the data volume could still be used to authenticate as this connector
  until the connector is removed, so also remove the connector in the portal (below) and treat old
  volume backups and snapshots as sensitive.
- If you rotated the credential earlier, make sure the old one is also revoked.

### What remains on the Memento side

- **Remove the git-sync connector, and the repositories that use it, in the Memento portal**, so that
  the platform stops expecting it.
- git-sync pushed branches and tags to the replica; stopping or removing the connector does not
  itself delete what was already replicated. The portal's repository removal controls what is
  kept on the Memento side. This guide does not describe how that is done: use the portal.

## Troubleshooting

Per-repository errors appear in the portal with one of the types below, and the same type is
logged as `error_type` on a `sync failed` line. Details that could identify your infrastructure
(URLs, host names, paths) are deliberately left out of what is reported to the platform; look at
your own logs and network for those.

A failed sync is retried automatically, with a growing delay (see
[Failures and backoff](#failures-and-backoff)); you do not need to restart git-sync to make it try
again. The exceptions are the two kinds of repository that are never scheduled: one whose host is
not configured locally (adding the provider is picked up without a restart and syncs it at once), and
one with an unusable replica configuration. After you fix a cause, an immediate sync from Memento, or a restart (once the platform has
sent the configuration again), retries at once instead of waiting out the delay. A later success
clears the error.

| Symptom or error type | Likely cause and fix |
|---|---|
| `origin_access_denied` | Your git server rejected the credential (401, 403), or the repository was not found (a 404; many servers answer 404 for a repository the credential cannot see). Check the token's permissions and expiry; a credential you change in the provider configuration is picked up without a restart, and the repositories that use it are synced again at once. Scheduled retries wait at least an hour (to avoid piling up failed logins), but a configuration refresh from the platform or an immediate-sync request still makes one attempt at once. When the server refused the credential itself (401), the other repositories of that provider wait too; see [A rejected credential holds back every repository that uses it](#a-rejected-credential-holds-back-every-repository-that-uses-it). It is also reported, with the detail `host not configured locally`, when no provider matches the repository's scheme, host, and port: run `connector config list` and add the provider for that exact host. Such a repository is not retried at all until you add the provider, which git-sync picks up without a restart. |
| `origin_unreachable` | git-sync could not connect to your git server: DNS, firewall, proxy, a TLS certificate it does not trust (see [Trusting an internal CA](#trusting-an-internal-ca-for-git)), a server error (5xx), or a fetch that ran past its 30-minute limit (the repacking git does after a fetch runs inside that limit, so a very large repository can reach it that way). Test from the host that runs git-sync. |
| `origin_url_redirected` | The git server answered the repository URL with a redirect (301, 302, 307 or 308), and git-sync does not follow redirects (git runs with `http.followRedirects=false`, so a credential cannot be carried to another host). The detail is a fixed hint and never names where the server redirected to. The repository URL must be the exact canonical clone URL, character for character: a URL a server redirects (for example one without the `.git` suffix, such as `https://git.example.com/group/repository` instead of `https://git.example.com/group/repository.git`, or the old address of a renamed or moved project) fails this way. Use the URL the server itself shows for cloning, or correct the redirect on the server, and have the repository's URL corrected in Memento. A corrected URL is picked up by the next configuration and synced at once, and the repository's earlier error and retry delay do not carry over; if you fix the redirect on the server instead, the next scheduled retry succeeds (the delay is the ordinary one, see [Failures and backoff](#failures-and-backoff)). A server or proxy that answers an unauthenticated request with a redirect to a sign-in page ends here too; if the URL is already the canonical clone URL, check the credential and the authentication mode instead (see [Configure your git server credential](#configure-your-git-server-credential)). The reachability check shown in the portal reports it as `reachable` with the error type `origin_url_redirected` once the platform has sent repositories, because it is about that repository and not about the server. |
| `origin_empty` | The git server currently shows no branch and no tag for the repository: it is empty (for example it was created but has no first commit yet), it holds only refs outside branches and tags, or the server advertised none for that attempt (for example because the credential cannot see any). git-sync stops, does not contact the replica, and leaves what is already there as it was; the detail is a fixed hint. Push a first commit (a branch or a tag) to the repository, or remove the repository from the configuration in Memento if it should stay empty. If the repository used to have branches or tags, check the git server and the credential's access first. A repository that synced before keeps its earlier last success time. The next attempt after the origin has a branch or tag succeeds; the delay is the ordinary one (see [Failures and backoff](#failures-and-backoff)), and an immediate sync from Memento or a restart retries sooner. See [What is copied, and what is not](#what-is-copied-and-what-is-not). |
| `unclassified` with `mismatched algorithms: client sha1; server sha256` in the detail | The origin repository uses the SHA-256 object format, and git-sync's local mirror uses git's default, SHA-1, so the fetch fails; git-sync does not check for it. It is unsupported; see [Requirements](#requirements). |
| `connector preflight`, or the portal before the first configuration, says `PASS`/`reachable`, yet a repository fails `origin_access_denied`, or a private one does not sync | Those checks only ask the server's base URL, and any answer other than 401, 403 or 407, including a redirect to a sign-in page, counts as reachable, whatever the credential. Once the platform has sent repositories, the portal's check uses one of them and a refused credential reads `access_denied`. Check the credential against the repository itself, and the authentication mode: some servers ignore `bearer` and need `basic` with a username (see [Configure your git server credential](#configure-your-git-server-credential)). |
| The portal says `reachable`, with the error type `origin_access_denied` | The check reached the server, but a repository it asked for answered 403 or 404 (and so did the one other it tried): the credential may lack access to the repositories, or they were deleted or renamed. Each repository's own status says which. This is not a refused credential, so nothing is held back. |
| A **public** repository syncs, but a private one on the same server fails `origin_access_denied` | Likely the credential is not being accepted at all (for example `bearer` against a server that accepts only HTTP Basic): a public repository needs no credential, so it syncs anyway. Try `basic` with a username. |
| `replica_unreachable` | git-sync could not connect to the Memento replica. Allow outbound HTTPS to the replica host (and port) from the installation instructions. If you set a CA bundle for git, it must also contain the public root(s) for the replica. This type also covers a failed TLS negotiation and a connection that was refused, dropped or timed out before it was made (a connection that stalls after it was made runs into the push time limit and is `push_timeout`), so check the two requirements on your side: **TLS 1.3** (a proxy or firewall that inspects TLS and offers the replica only an older version fails here) and a **source address that Memento has allowed** (see [Requirements](#requirements)): if your outbound address changed, for example a new NAT gateway or proxy, send the new one to Memento. The report and the log carry only the type, not git's message, so reproduce the connection from a machine on the same network path (the same egress address and proxy settings; the git-sync image has no `openssl` or `curl`), for example `openssl s_client -connect "$REPLICA_HOST:${REPLICA_PORT:-443}" -servername "$REPLICA_HOST" -tls1_3 </dev/null` with `REPLICA_HOST` and `REPLICA_PORT` set from your `GIT_SYNC_REPLICA_HOST` (its host part and its port, 443 if none) (a working connection prints `New, TLSv1.3`; it does not use `HTTPS_PROXY`), and see what `connector preflight` reports for `replica-https`. |
| `replica_rate_limited` | The replica answered a push with HTTP 429: it is rate limiting pushes. The detail is a fixed hint. Nothing needs fixing on your side; git-sync retries later with the ordinary delay (see [Failures and backoff](#failures-and-backoff)). If it persists, contact Memento with the repository ID. |
| `replica_repository_not_found` | The replica answered a push with HTTP 404 or "repository not found": the repository has not been created on the replica yet (it may still be being provisioned). The detail is a fixed hint. git-sync retries with the ordinary delay (see [Failures and backoff](#failures-and-backoff)) and succeeds once the repository exists. If it persists, contact Memento with the repository ID. |
| `credential_rejected` | The **replica** rejected the push token (not your git credential). Tokens are issued by the platform and refreshed while the connector is connected. If it persists, check that the connector is connected and its host clock is correct, then contact Memento. git-sync reports any HTTP 401 or 403 that git receives from the replica as this type (or as `push_token_expired` when the token was already past its expiry), whatever produced it, so it cannot tell a refused token from another kind of refusal; a 403 can also come from a firewall in front of the replica, which git-sync cannot tell from a refused token. A rate limit is reported as `replica_rate_limited` (HTTP 429), a missing repository as `replica_repository_not_found` (HTTP 404), and an unavailable replica as `replica_unreachable` (HTTP 503). A status with no type of its own (a redirect, for example) appears as `unclassified` with a detail line. If the connector is connected and the clock is right, also confirm with Memento that the source addresses they allowed include the one the replica sees. After Memento has allowed an address, an immediate sync or a restart retries now instead of waiting out the delay. Scheduled retries wait at least an hour; a configuration refresh or an immediate sync still tries once at once. |
| `push_token_expired` | The push token was past its expiry when a push was due. Usually the host clock is wrong, or the connector was disconnected and could not receive a refreshed token. Check NTP and the connection. Scheduled retries wait at least an hour; a configuration refresh or an immediate sync still tries once at once. |
| `replica_rejected` | The replica refused the push: a rejected ref, a policy decision, or a size or quota limit. Contact Memento with the repository ID. |
| `push_timeout` | A push ran past its time limit (30 minutes unless Memento set another), typically a very large first push over a slow link. Check bandwidth to the replica; later syncs push less. |
| `repository_over_limit` | The repository's mirror is larger than the size ceiling Memento configured, so nothing was pushed. Raising the ceiling is a Memento-side setting; contact Memento with the repository ID. The mirror stays on the data volume. |
| `local_disk_exhausted` | The data volume or the `/tmp` scratch space is full. The mirrors are on the data volume: grow `gitSync.persistence.size` (or the Docker volume's backing disk). For `/tmp`, raise `gitSync.tmp.sizeLimit`. See [Sizing](#sizing). |
| `job_out_of_memory` | git was killed for lack of memory. Raise the memory limit (`gitSync.resources.limits.memory`, or `--memory` with Docker). |
| `unclassified` | A failure that does not fit the types above. The report carries a short, scrubbed detail line; `docker logs` / `kubectl logs` have the same. Text a server sent in its own error (git's `remote error:` and `remote:` lines) is replaced by a fixed note, and any credential git-sync held for the sync is removed from git's output before it is read. |
| The status carries a `config_error` (how the portal shows it is up to the platform) | The platform sent a configuration that git-sync rejected as a whole, and the previous configuration stays in effect. See [Rejected configuration](#rejected-configuration-config_error) for each reason, including the two replica-host pin errors, `replica_host_not_pinned` and `replica_host_mismatch`, that you can fix yourself. |
| The status carries `suspended: critical_update_required`, and the log says `gateway requires a critical security update` | git-sync starts no new sync until it is upgraded. Upgrade to the latest release; see [While syncing is suspended](#while-syncing-is-suspended). |
| A repository stays `syncing` for a long time | The first sync of a large repository is slow, or other repositories are ahead of it (four sync at a time by default, and a repository waiting for a slot is also reported as `syncing`). Watch `kubectl logs` / `docker logs` for the outcome. |
| A repository is `error` and was not retried for a long time | Failures back off, up to an hour or more, and the three credential failures wait at least an hour from the first one. See [Failures and backoff](#failures-and-backoff). |
| The last success time is empty (null) for a repository that used to sync | Either it has never succeeded since its origin or replica last changed, or the run state was discarded. Look for `ignoring run state file` in the log; see [Run state](#run-state). It fills in again after the next successful sync. |
| Disk usage does not drop after a repository was removed in Memento | Mirrors are removed seven days after the repository left the configuration, and not at all while cleanup is off, a configuration was rejected, or no repository is configured. See [Mirror cleanup](#mirror-cleanup). |
| Log warns `mirror cleanup skipped: the system clock reads an implausibly early time` | The host clock is before 2025. Fix the clock (NTP); cleanup resumes by itself. |
| Container exits at start with `configuration error: GATEWAY_URL …` or `CONNECTOR_ID is required` | `GATEWAY_URL` must be an absolute `wss://` URL, and `CONNECTOR_ID` must be set. |
| Container exits at start with `configuration error: REGISTRATION_TOKEN_FILE: …` | The registration token file could not be used. The message says which: `must be an absolute path`; `opening <path>: …` (the file is missing or unreadable: the volume or Secret is not mounted, or the Secret or key name is wrong); `<path> is not a regular file`; `<path> has unsafe permissions` (accessible by others or writable by group: use mode `0600`, `0640`, `0440`, or `0400`; in Docker re-create it as described in [Option A](#option-a-docker)); `<path> is larger than 4096 bytes` (you pointed it at the wrong file); `<path> is empty`. After registration, either keep the file or remove `REGISTRATION_TOKEN_FILE` together with it. |
| Start fails with `local config load failed` | Run `connector config check` to see every problem at once. The provider configuration is invalid: not valid JSON, an unknown field, a token shorter than 16 characters, an authentication mode on a non-`https` URL, two providers for one host, or a configuration file with unsafe permissions that git-sync cannot tighten (a read-only mount). The message names the cause and, for a token file, the provider; it never includes a credential. For `token_file` problems see the next row. |
| `local config load failed` mentions a `token_file` | The message names the problem and, except for the owner of the configuration file itself (`uses token_file but is owned by another user`: `chown` it to uid 65532 or `root`), the provider: `set only one of token and token_file`; `an authentication mode requires a token or a token_file`; `token_file must not be empty`; `token_file must be an absolute path`; `could not be opened` (the volume or Secret is not mounted, the path is wrong, or the file is not readable by the user running git-sync: for a Kubernetes Secret, check `fsGroup`); `is not a regular file`; `is writable by group or others` (use `0600`, `0640` or `0440`); `is owned by another user` (the owner must be uid 65532, the user running git-sync, or `root`; for a bind mount, `chown` the host file); `is empty`; `ends with a carriage return` (re-save with LF line endings); `has more than one line`; `contains control or invisible characters`; `has leading or trailing whitespace`; `is larger than the 4096-byte limit`. `connector config list`, `set`, `remove` and `status` fail the same way, so fix the file first, even to remove a provider. Run them as the user that runs git-sync: as `root` in a container (`docker exec -u 0`), files owned by uid 65532 count as owned by another user. |
| Log warns `credential file is readable by group or other users` | Expected for a Docker secret (`0444`) or a Kubernetes Secret. Where you control the mode, tighten it to `0600`; the connector starts either way. |
| Log warns `credential file is owned by another user` for the provider configuration | The connector starts for now, but a later release will refuse to. Make the user running git-sync (uid 65532 in the image) or `root` own the file. |
| Start fails with `temp directory … is not writable` or `… is not usable`, or with `GIT_SYNC_TMP_DIR must be an absolute path` | The scratch directory (`GIT_SYNC_TMP_DIR`, else `TMPDIR`, else `/tmp`) is not writable by uid 65532, cannot be created, or is a relative path. In Docker, make sure `gitsync-tmp` is a writable volume; in Kubernetes, check that the `tmp` volume is mounted. |
| `cannot register: key directory … is not writable` | The `/data` volume is not writable by uid 65532. For a reused non-empty Docker volume, fix ownership once: `docker run --rm --user 0 --entrypoint chown -v gitsync-data:/data "$(docker inspect --format '{{.Config.Image}}' mkonnect-gitsync)" -R 65532:65532 /data`. In Kubernetes, check the storage class supports `fsGroup`. |
| After a restart, the log shows `key file has unsafe permissions 0660; require owner-only access` and the connector will not connect | Something loosened the signing key's mode, typically a Kubernetes volume whose permissions are re-applied with the pod's `fsGroup` at every mount. The chart sets `fsGroupChangePolicy: OnRootMismatch` to avoid this; if it recurs after the fix below, your storage driver ignores that setting. Restore `0600` as described in [Restoring the key file mode](#restoring-the-key-file-mode). The key itself is unchanged, so no re-registration is needed. |
| A credential change did not take effect | git-sync reloads the provider configuration while it runs. Look in its log for `local provider configuration reloaded`, or for `the git-sync config cannot be used` with its reason (it then keeps the previous configuration). On Kubernetes the kubelet delivers an updated Secret to the pod after a delay, often a minute or more. See [Reloading the provider configuration](#reloading-the-provider-configuration). |
| `connector config set` fails on Kubernetes | A mounted provider-config Secret is read-only. Update the Secret (git-sync reloads it without a restart), or unset `gitSync.providerConfig.secretName` to manage the file with the CLI. |
| A repository is `ok` but carries the warning `lfs_not_replicated` | It appears to use Git LFS (a `filter=lfs` rule in the root `.gitattributes` of the default branch). git-sync copies branches and tags only, so the replica holds the LFS pointer files and not the large files. This is not an error and nothing needs fixing on your side; if the repository does not use LFS (a rule left in `.gitattributes`), remove the rule and the warning clears at the next sync. |
| `connector status` says no finished attempt is recorded, or lists fewer repositories than the portal | It reads the run state of the directory it resolves from its own environment. Run it in the same container, as the user git-sync runs as, with the same `GIT_SYNC_MIRRORS_DIR` / `GIT_SYNC_CONFIG_FILE`. A repository that has not finished an attempt since its origin or replica last changed is not listed. See [Verify](#verify). |
| Log warns that syncing needs git 2.31 or newer | The image does not contain a usable git. Use an official image for your release ID. |

### Rejected configuration (`config_error`)

git-sync accepts a configuration from the platform only as a whole. If anything in it is not
acceptable, git-sync rejects all of it, keeps the previous configuration in effect (those
repositories keep syncing on their schedule, and nothing from the rejected one is used), logs
`git_sync_config rejected; leaving configuration unchanged` with the reason, and reports the reason
and the rejected version in its status as `config_error`. The next configuration that is accepted
clears it. While the latest configuration is rejected, [mirror cleanup](#mirror-cleanup) is
paused. The reason values are the connector's current wording and may be refined in later
releases.

Only the first two are about your installation. For the others the configuration came from the
platform, so there is nothing to change on your side: contact Memento with the reason.

| Reason | What it means | What to do |
|---|---|---|
| `replica_host_not_pinned` | `GIT_SYNC_REPLICA_HOST` (Helm: `gitSync.config.replicaHost`) is missing, empty, or not a valid `host` or `host:port`. git-sync stays connected but rejects **every** configuration and never pushes. The log says why at start; `connector status` shows what the process sees (it reads its own environment, so run it in the same container). | Set it to the replica host from your installation instructions (`host` or `host:port`, the port defaulting to 443; no scheme or path) and restart git-sync. |
| `replica_host_mismatch` | A repository's replica URL names a different host or port than you pinned, a scheme other than `https`, or something that cannot be shown to be the pinned host. The match is exact (no wildcards or subdomains) and applies to every repository, whether or not its origin is configured on your side. git-sync never pushes to any other host. | Compare the pin with the replica host and port in your installation instructions, including a non-default port as `host:port`; fix the pin and restart if it is wrong. If it is right, the platform sent a wrong URL: contact Memento. |
| `limits_out_of_range` | The configuration's schedule or limits has a value outside its accepted range. The log line `git_sync_config has a schedule or limit out of range` names the field (for example `interval_seconds`, accepted 60 to 86400). A value of the wrong type, such as a non-integer interval, is reported as `malformed_message` instead. | Contact Memento. |
| `too_many_repositories` | More than 4096 repositories in one configuration. | Contact Memento. |
| `invalid_repo_id` | A repository ID that is empty, longer than 256 characters, contains anything other than letters, digits, `.`, `_` and `-`, or is `.` or `..`. | Contact Memento. |
| `duplicate_repo_id` | Two entries with the same repository ID. | Contact Memento. |
| `invalid_config_version` | The configuration's version is a JSON object or array rather than a single value, or is longer than 256 bytes. | Contact Memento. |
| `malformed_message` | The configuration could not be read, or has no repository list. | Contact Memento. |

A repository whose replica URL or push token is merely unusable (a missing URL, one on the
pinned host but with a user name, query, or similar, or an empty push token) does not reject the whole configuration: if its origin host is
configured on your side, only that repository fails, as `unclassified` with the detail
`invalid replica configuration`.

### Restoring the key file mode

Run the one-off pod below with git-sync stopped (the volume can be mounted by one pod at a time).
Adjust the claim name (`FULLNAME-gitsync-data`, where `FULLNAME` is the API connector's Deployment name), and
use the same image as the Deployment, which the first command reads from it:

```bash
gitsync_image=$(kubectl get deployment mkonnect-gitsync --namespace "$NAMESPACE" -o jsonpath='{.spec.template.spec.containers[0].image}')
kubectl --namespace "${NAMESPACE:?set NAMESPACE}" scale deployment/mkonnect-gitsync --replicas=0
kubectl --namespace "${NAMESPACE:?set NAMESPACE}" run gitsync-fixperms --rm -i --restart=Never \
  --image="$gitsync_image" \
  --overrides='{"spec":{"securityContext":{"runAsUser":65532,"runAsGroup":65532},"containers":[{"name":"gitsync-fixperms","image":"'"$gitsync_image"'","command":["sh","-c","ls -ln /data/gitsync-key* && chmod 600 /data/gitsync-key* && ls -ln /data/gitsync-key*"],"volumeMounts":[{"name":"data","mountPath":"/data"}]}],"volumes":[{"name":"data","persistentVolumeClaim":{"claimName":"mkonnect-gitsync-data"}}]}}'
kubectl --namespace "${NAMESPACE:?set NAMESPACE}" scale deployment/mkonnect-gitsync --replicas=1
```

The first `ls` shows the current mode and the second confirms `-rw-------`. This pod sets no
`fsGroup`, so nothing re-applies group permissions while it runs.

For connection problems with the gateway itself (repeating `gateway connection failed` warnings,
registration errors), the causes and fixes are the same as for the API connector; see the
[Installation guide's troubleshooting](installation.md#troubleshooting).

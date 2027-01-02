# mkonnect

[![CI](https://github.com/memento-knowledge/mkonnect/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/memento-knowledge/mkonnect/actions/workflows/ci.yml)

Lightweight on-prem connector for the Memento Knowledge (mk) platform. It runs inside a customer's network and bridges internal tools — Jenkins, Prometheus, Coralogix, and more — to the Memento platform over a secure WebSocket tunnel, so nothing needs to be exposed to the public internet.

## Documentation

Administrator guides live in [`docs/`](docs/):

- **[Installation guide](docs/installation.md)** — [system requirements](docs/installation.md#system-requirements), deploy with Docker or Helm, verify the connection, upgrade, and uninstall.
- **[Setup guide](docs/setup.md)** — make your internal tools reachable and attach credentials safely.
- **[git-sync guide](docs/git-sync.md)** and **[git-sync security and data handling](docs/git-sync-security.md)** — the optional add-on that mirrors selected internal git repositories to Memento, with a separate image, connector ID, and volume.

The rest of this README is a conceptual overview and configuration reference.

## How it works

```
Memento platform ── wss:// ──▶ Bridge Gateway ── WebSocket ──▶ mkonnect ── HTTP ──▶ Jenkins / Prometheus / ...
```

1. **Connect.** mkonnect dials the Bridge Gateway over `wss://`. The gateway sends a random challenge nonce first, on every connection attempt.
   - **First run:** mkonnect makes its own ML-DSA-65 key pair (a post-quantum signature scheme) and sends the public key with a one-time `REGISTRATION_TOKEN` and a signature that proves it holds the private key. The private key is saved to disk (`0600` permissions) and is never sent: Memento never has it. Until the gateway confirms the key it is kept in `KEY_FILE.next`; then it becomes `KEY_FILE`.
   - **Every reconnect after that:** mkonnect proves possession of its private key by signing the challenge. No long-lived secret crosses the wire.
   - **Key replacement:** a connector that registered with an older version holds a key the gateway made. When the gateway asks, mkonnect makes a new key and offers it at its next reconnect, signed with the current one. This needs no action and no new registration. A gateway that does not support this yet keeps working with the key it knows, and still issues the key at registration. See [The connector's key](docs/setup.md#the-connectors-key).
2. **Serve requests.** The platform sends `http_request` messages down the tunnel, each naming a plugin (e.g. `jenkins`) plus an HTTP method, path (see [Request paths](#request-paths)), headers, body, and an optional `expires_at` deadline (see [Connector error markers](#connector-error-markers)). mkonnect resolves the plugin name to an internal base URL (from a local credential entry, else the `PLUGIN_*` registry), optionally injects locally-stored Bearer or Basic credentials, forwards the request to the internal service, and returns the result as an `http_response`. Credentials configured locally (see [Internal tool credentials](#internal-tool-credentials)) are injected on-prem and never transit the tunnel.
3. **Report status.** On connect, on local config change (SIGHUP), and on each heartbeat, mkonnect sends a `connection_status` message listing each plugin's state. The platform can also request an on-demand connectivity probe (`test_connection`), which mkonnect runs against the plugin and answers with a `test_result` — no credential ever appears in either message.
4. **Stay alive.** A heartbeat every 30s — a WebSocket ping (detects silent TCP drops from NAT timeouts or load balancer failures) and an application-level health message (what the gateway actually uses to track connector liveness) — keeps the connection monitored from both sides. If the connection drops, mkonnect reconnects with exponential backoff (1s → 60s cap).

### Limits

Each forwarded request is subject to fixed resource limits. They bound the connector's memory and stop one slow or oversized request from starving others; the platform sizes its own retries and timeouts against them. Every over-limit outcome is a **visible, marked reply** (see [Connector error markers](#connector-error-markers)) — never a silently dropped connection — except the concurrency `429`, which is unmarked.

| Limit | Value | When exceeded |
|---|---|---|
| Concurrent requests | 4 | A `429` (unmarked); the request is refused rather than queued unbounded. |
| Request body | 32 MiB | `413` with `X-Mkonnect-Error: request_too_large`; rejected before being forwarded. |
| Response body | 32 MiB | `413` with `X-Mkonnect-Error: response_too_large`; the upstream was contacted and may have acted, but the oversized response is withheld. |
| Upstream timeout | 10s (default) | `504` with `X-Mkonnect-Error: upstream_timeout` if the upstream does not respond in time (connecting, sending, or reading the response). |

The 4-request concurrency limit and the 32 MiB body caps together keep the connector's peak buffering bounded — on the order of its default 128 MiB container memory limit, though a single request buffers its request body, the response, and a copy of it, so the true peak is a small multiple of 32 MiB per in-flight request. The concurrency and body limits are therefore fixed.

The **upstream timeout is configurable per plugin** (the other limits are not). Set `--upstream-timeout` on `connector config set` — or the `upstream_timeout` field in the credentials file — to a Go duration with a unit between `1s` and `10m` (e.g. `30s`, `2m`); omit it to keep the 10s default. Raise it for upstreams that are legitimately slow, such as a large commit or a slow self-managed instance. It applies only to forwarded `http_request`s, not to the `test_connection` probe (which keeps its own fixed timeout); it bounds the whole request, but the connect phase (30s) and TLS handshake (10s) keep their own fixed ceilings, so a larger value does not extend them. The platform stops waiting at its own caller deadline (see `expires_at` below), so raising this timeout does not make the platform wait longer — the connector checks `expires_at` only on arrival and does not clamp an in-flight request to it, so a long value holds a worker slot for its full duration, and a request still running when the connector drains on shutdown (a 10s window) may not return a reply. A change takes effect after a reload (SIGHUP or restart). See [Tuning the upstream timeout](docs/setup.md#tuning-the-upstream-timeout) for examples.

### Connector error markers

Some `http_response` replies are **synthesised by the connector while forwarding a request** (for example when a request is rejected before it is forwarded, or when the upstream could not be reached) rather than relayed from the upstream service. Because a synthesised status such as `504` is otherwise indistinguishable from the same status returned by the upstream, mkonnect tags every such response with a response header:

```
X-Mkonnect-Error: <code>
```

Responses relayed from the upstream never carry this header; any `X-Mkonnect-Error` the upstream itself sets is stripped before relaying, so the marker is always trustworthy. Match the header name case-insensitively. The header is optional and additive — older platforms that do not read it are unaffected.

The code tells the consumer whether the request can have reached the upstream:

| Code | Status | Request reached upstream? | Meaning |
|---|---|---|---|
| `provider_not_found` | 404 | No | No backend is configured for the requested provider. |
| `method_not_allowed` | 405 | No | The HTTP method is not permitted. |
| `invalid_path` | 400 | No | The request path was malformed or did not resolve to the configured host. |
| `path_blocked` | 400 | No | The path was rejected by path-confinement checks (e.g. traversal outside the base path). |
| `invalid_base_url` | 500 | No | The configured base URL for the provider is invalid (misconfiguration). |
| `request_too_large` | 413 | No | The request body exceeded the size limit. |
| `upstream_unreachable` | 504 | No | The connection could not be established (dial failure). |
| `response_too_large` | 413 | Yes (response withheld) | The upstream response exceeded the size limit. The upstream may already have acted. |
| `upstream_credential_leak` | 502 | Yes (response withheld) | The upstream response reflected locally-held credentials and was withheld to keep them on-prem. |
| `upstream_timeout` | 504 | Unknown | The upstream did not respond in time (connecting, sending, or reading the response). |
| `upstream_error` | 504 | Unknown | A transport error other than a timeout or dial failure (e.g. TLS failure or reset); the request may already have been sent. |
| `expired` | 504 | No | The request's `expires_at` deadline had already passed when it was received; it was not forwarded. |
| `sign_in_only_tool` | 403 | No | The provider is a sign-in-only tool (`--auth form`), which never forwards a request. See [Sign-in-only tools](docs/setup.md#sign-in-only-tools). |

A request may carry an optional `expires_at` deadline (RFC 3339 with a UTC offset, e.g. `2026-10-20T12:00:00Z`; fractional seconds allowed). When present and already in the past on arrival, the connector does not forward the request and returns the `expired` marker above — a safe default against the outbound queue redelivering a request the caller abandoned after its timeout. The deadline is only checked on arrival; it does not bound the upstream call itself. It is compared against the connector host's clock, which should be NTP-synced. The field is optional and backward-compatible: an absent value (older platform messages) or an unparseable string is ignored and the request is forwarded as before. It must be a JSON *string*: like any other field, a non-string value (e.g. a number) fails to decode the message, which is then dropped with no response.

The status code on a synthesised response is kept for backward compatibility and is not always a precise fit (e.g. `upstream_error` reuses `504`); the `X-Mkonnect-Error` code is the authoritative signal.

Connector responses produced outside the request-forwarding path — the backpressure `429` and lifecycle responses such as the suspension `503` — are not marked yet.

### Web sign-in messages

A [sign-in-only tool](docs/setup.md#sign-in-only-tools) answers two message pairs instead of `http_request`. Each reply echoes `request_id` and `responder_id` verbatim, as `http_response` does.

| Message | Fields |
|---|---|
| `web_sign_in` | `request_id`, `responder_id`, `tool`, `host` (the page host; it must be the tool's base URL host), `owner` (1 to 200 characters of `[A-Za-z0-9._-]`), `max_seconds` (above 0), `reply_by` (RFC 3339, required) |
| `web_sign_in_result` | `request_id`, `responder_id`, then either `session_id`, `expires_at` and `session`, or `error`. `session` is `{"kind":"cookie","cookies":[...]}` (Playwright `storageState` cookies) or `{"kind":"token","storage":"local"\|"session"\|"cookie","key":...,"value":...}`, plus `"stored":[{"storage":"local"\|"session","key":...,"value":...}]` when the tool keeps more values next to the token (`--token-storage-extra`; omitted otherwise). `account_busy` and `session_lost` also carry `expires_at`. |
| `web_sign_out` | `request_id`, `responder_id`, `tool`, and `session_id` or `owner` |
| `web_sign_out_result` | `request_id`, `responder_id`, `ok`, and `error` when `ok` is false. Signing out a session the connector does not hold is `ok`. |

A `web_sign_in` or `web_sign_out` whose `tool` or `owner` is malformed is dropped without a reply. Error codes are plain strings, with no reflected content:

| Code | Meaning |
|---|---|
| `credential_rejected` | The login request itself was refused (`4xx` other than `429`), or it was refused earlier and the credential has not changed and been reloaded since. A failing login page or post-login landing page is never this code. With Amazon Cognito: the user or password was refused, or the account needs a password reset, confirmation or a new password. |
| `sign_in_form_changed` | The login page answered `4xx`, or a hidden field the recipe names is missing from it or appears twice with different values. |
| `second_factor_required` | The login asks for a second factor. |
| `not_signed_in` | The signed-in check did not answer `2xx`, a named cookie was not set, or the JWT had already expired. |
| `host_mismatch` | `host` is not the tool's base URL host. |
| `credential_reflected` | A cookie or token contains the password (plain, URL-encoded, base64 or inside a JWT). |
| `token_not_found` | The login answer has no string at `--token-json-field`. |
| `token_unbounded` | No sign-out path (or an Amazon Cognito login, always), and the token is not a JWT whose `exp` is within `--max-token-life`; or a `--token-storage-extra` value uses `${expires_in}` and the token has no `exp`. |
| `account_busy` | Another owner's session is live (single-session), the same owner's sign-in is still running, or the tool has 8 sessions. |
| `sign_in_timeout` | The sign-in ran past its 15 s budget or one second before `reply_by`. A cookie session the application had already set is signed out; a token the connector never received cannot be. |
| `expired` | `reply_by` is missing, unparseable or past, or `max_seconds` is not above 0. |
| `upstream_unreachable` | The application could not be reached. |
| `upstream_error` | Any other transport failure, an answer of `429` or `5xx`, an oversized answer, a failed sign-out, a session file that could not be written, or a sign-in that ended while the tool's credential was changed. |
| `tool_not_configured` | No sign-in-only tool of that name on this connector. With Amazon Cognito: the app client does not allow this sign-in (SRP not allowed, a client secret, or an unknown pool or client). |
| `session_lost` | The connector restarted, so it no longer holds this owner's session values; the kept entry ends at `expires_at`. |
| `connector_busy` | Both sign-in slots are in use, or the connector is shutting down. |
| `critical_patch_required` | The connector has suspended sign-ins pending a critical security update. |

### Browser-reach streams

A sign-in-only tool with [browser hosts](docs/setup.md#browser-reach) also carries the platform browser's TLS bytes to those hosts, so the browser can load an application that only the connector's network can reach. The connector opens a stream only to port 443 of a host in the tool's `--browser-hosts`, only while the tool has a live session from `web_sign_in` (a `test_connection` session does not count), and only when the TLS server name (SNI) of the stream's first record equals the opened host. It forwards that record unchanged and never reads or changes the bytes after it. Every stream of a tool closes when the tool's last live session ends (sign-out, expiry, or a reload that changed the tool).

Four JSON text messages control a stream. A control message is at most 4 KiB.

| Message | Direction | Fields |
|---|---|---|
| `stream_open` | gateway → connector | `stream_id` (unsigned 32-bit, not 0, unique on the connection), `tool`, `host`, `port`, `stream_window` (the first window the gateway grants, 1 byte to 1 MiB) |
| `stream_opened` | connector → gateway | `stream_id`, `stream_window` (the first window the connector grants: 256 KiB) |
| `stream_refused` | connector → gateway | `stream_id`, `reason` |
| `stream_close` | either way | `stream_id`, `reason` |

Bytes and flow control are binary WebSocket messages, one frame per message: a 9-byte header, then, for a data frame only, the payload.

| Bytes | Meaning |
|---|---|
| 0 | Frame type: `1` data, `2` window |
| 1-4 | `stream_id`, big endian |
| 5-8 | Big endian: the payload length of a data frame (1 byte to 64 KiB), or the increment of a window frame (1 byte to 1 MiB; no payload) |

Each side may send only as many data bytes as the other has granted (the first window, then window frames). A grant may not raise a stream's open window above 1 MiB. The connector checks each header before it reads or allocates the payload, and closes the stream with `protocol_error` when a length or increment is over its bound, data passes the granted window, or data arrives before `stream_opened`. A frame for an unknown stream gets a `stream_close` with `protocol_error`, except for a stream that closed a moment ago. A stream closes after 60 s without bytes either way, and after 900 s in all.

| Reason | Meaning |
|---|---|
| `host_not_listed` | `host` is not in the tool's `--browser-hosts` (hosts are compared in lower case, exactly). |
| `port_not_allowed` | `port` is not 443. |
| `not_signed_in` | The tool has no live session, or it ended while the connector dialed. |
| `tool_not_configured` | No sign-in-only tool of that name, or this connector does not serve streams. |
| `connector_busy` | `MAX_STREAMS` streams are open. |
| `critical_patch_required` | The connector has suspended new streams pending a critical security update. |
| `dial_failed` | The host could not be resolved or reached on port 443. |
| `server_name_mismatch` | The first record is not a TLS ClientHello whose server name equals `host`. |
| `protocol_error` | A malformed or out-of-bound message or frame, a reused `stream_id`, or data past the window. |
| `idle_timeout`, `max_duration` | The stream was idle for 60 s (or sent no ClientHello within 10 s), or ran for 900 s. |
| `session_ended` | The tool's last live session ended. |
| `upstream_closed` | The host closed the connection, or a write to it failed. |
| `send_failed` | A frame to the gateway could not be written in time while the connection stayed up. |
| `peer_closed`, `connection_ended` | Only in the connector's log: the gateway closed the stream, or the connection to the gateway ended. |

JSON messages (sign-in replies, `connection_status`, the heartbeat's `health`) are written ahead of waiting stream frames, so stream data does not delay them by more than the frame being written.

The connector logs each stream (tool, host, opening and closing time, bytes each way, reason), never its bytes.

`test_connection` of a tool with browser hosts also dials each of them on port 443 (a TCP connection only) and adds `"browser_hosts":[{"host":...,"status":"reachable"|"unreachable"|"timeout","diagnostic":...}]` to its `test_result`. The diagnostic is an error class, never an address.

### Request paths

The request `path` is forwarded with its percent-encoding **preserved**, so the request-target the upstream receives is the one the platform sent (after any base-URL path prefix is prepended) — provided it round-trips cleanly (see the fallback below). A single `%2F` reaches the upstream as `%2F`, not as a decoded `/`.

- **Encode each segment once.** An escaped `%25` is itself preserved, so double-encoding (`%252F`) would arrive literally as `%252F`, not `%2F`. Percent-encode each path segment exactly once. This assumes the upstream decodes the path once, as HTTP servers normally do; an upstream that decodes twice is outside this contract.
- **Base-URL path prefix.** A non-default path prefix on the plugin's base URL is prepended with its own encoding preserved — `/api/v1` + `/group%2Fsub` → `/api/v1/group%2Fsub` (a trailing slash on the base is not doubled).
- **Query string** is passed through as received.
- **Plain paths without a trailing slash are unchanged**, and lower-case escapes such as `%2f` are kept as written.

Security and confinement checks run on the **decoded, normalized** path, not the escaped form:

- A path that is malformed, does not begin with `/`, does not resolve to the configured host, or carries userinfo or an authority (`//host/…`, `//user:pw@host/…`) is rejected with [`invalid_path`](#connector-error-markers) and never forwarded. An encoded `//` is not treated as an authority, so it cannot redirect the request to another host — `/%2F%2Fexample` is handled as the same-host path `/example` (or `/<prefix>/example` under a base-URL path prefix).
- A `..` traversal that escapes a non-root base-URL path prefix is rejected with [`path_blocked`](#connector-error-markers). With a root base URL there is no prefix to escape, so `..` segments are simply normalized away rather than rejected.

**Fallback.** If the escaped path is not an unambiguous round-trip — for example it mixes escapes with an unencoded character that must itself be escaped in a path (a space, `|`, `{`, `}`, or any non-ASCII character, as in `/a%2Fb c`), contains `.`, `..`, or `//` segments, or ends in a trailing `/` (a trailing slash is not preserved, even on an otherwise plain path) — the connector forwards the **decoded, cleaned** path instead. In that case an escaped slash does not survive and segment boundaries change (`/a%2Fb c` → `/a/b%20c`; `/group%2Fsub/` → `/group/sub`). To keep `%2F` intact, send fully-encoded paths with no trailing slash, no `.`, `..`, or `//` segments, and no unencoded characters that require escaping. (Sub-delimiters such as `:`, `;`, `=`, and `@` are valid in a path and do not trigger the fallback.)

## Configuration

Runtime configuration comes from environment variables (internal-tool credentials are configured separately via the `connector` CLI — see [Internal tool credentials](#internal-tool-credentials)):

| Variable | Required | Description |
|---|---|---|
| `GATEWAY_URL` | yes | Secure WebSocket URL of the Bridge Gateway. Copy it exactly from the Memento portal; it must use `wss://`. |
| `CONNECTOR_ID` | yes | Stable UUID identifying this connector instance. |
| `REGISTRATION_TOKEN` | first run only | One-time token used to register a new connector. Not needed after the gateway has confirmed the connector's key. |
| `REGISTRATION_TOKEN_FILE` | no | Absolute path to a file containing the registration token, as an alternative to `REGISTRATION_TOKEN` (for example a mounted Kubernetes `Secret`). When set, the file is used and `REGISTRATION_TOKEN` is ignored. The connector exits with an error if the file is missing or unreadable, and does not fall back to `REGISTRATION_TOKEN`; so after the connector has registered, either keep the file in place or unset this variable, because deleting the file while the variable is still set makes startup fail. The file must be a regular file of at most 4 KiB, not accessible by "other" and not writable by group (group read is allowed); a single trailing newline is removed. On Kubernetes, mount the `Secret` with `defaultMode` `0440` or `0400` and set the pod `fsGroup`; the default `0644` is rejected. The Helm chart does this when `config.registrationTokenSecret.name` names an existing Secret. |
| `KEY_FILE` | no | Path to the ML-DSA-65 private key file. Defaults to `~/.mkonnect/key`. A new key waits beside it, in the same path with `.next` appended, until the gateway confirms it, so the directory must stay writable. |
| `PROTOCOL_VERSION` | no | Wire protocol version to negotiate. Defaults to `v1`. |
| `CREDS_FILE` | no | Path to the local credential store written by `connector config set`. Defaults to `/data/credentials.json`. |
| `WEB_SESSIONS_FILE` | no | Where the connector keeps the owner and expiry of each web sign-in session (never a session value), so that a restart still refuses other owners until those sessions expire. Defaults to `web-sessions.json` in the directory of `KEY_FILE`, which is the data volume; it must be writable. A file that cannot be parsed stops the connector at startup. See [Sign-in-only tools](docs/setup.md#sign-in-only-tools). |
| `MAX_STREAMS` | no | Most [browser-reach streams](#browser-reach-streams) open at once. Defaults to `32`, which is also the minimum; a lower or non-numeric value stops the connector at startup. Helm: `config.maxStreams`, in chart `0.3.11` and later. |
| `PLUGIN_<NAME>` | no | Base URL of an internal service to expose as plugin `<name>` (lowercased), e.g. `PLUGIN_JENKINS=http://jenkins.internal:8080`. Must be an absolute `http://` or `https://` URL. Use this for endpoints that need no local credential; for endpoints requiring a token, use `connector config set` instead (see below). |
| `ALLOW_INSECURE_GATEWAY` | no | Local development escape hatch. Setting this to `true` permits `ws://` only when `GATEWAY_URL` targets `localhost` or a loopback IP address. Never enable it in production. |

## Internal tool credentials

A plugin's backend can be defined two ways:

- **`PLUGIN_<NAME>` env var** — just a base URL, no authentication injected. Suitable for unauthenticated internal endpoints (e.g. an open Prometheus).
- **Local credential store** — configured on the connector host with the `connector` CLI and persisted to `CREDS_FILE` (`/data/credentials.json`, mode `0600`). It supports Bearer tokens and HTTP Basic credentials (username plus token). It also holds sign-in-only tools (`--auth form`): a web application's service-account password and a recipe for signing in, which never forward requests; see [Sign-in-only tools](docs/setup.md#sign-in-only-tools). **Credentials are injected into the outbound request inside your network and are never sent to the Memento platform.** When a local credential is applied, caller-supplied credential headers (`Authorization`, `Cookie`, `PRIVATE-TOKEN`, `JOB-TOKEN`, `X-Api-Key`, `X-Auth-Token`, `Proxy-Authorization`) and credential query parameters (`private_token`, `job_token`, `access_token`, `token`) are stripped first, so the local credential is the only one the tool sees; add more with `--strip-headers` / `--strip-query-params`. They are stored in cleartext on the connector's volume (not encrypted at rest); on Kubernetes you can mount a `Secret` as the credential file instead. See [How your credentials are stored](docs/setup.md#how-your-credentials-are-stored).

When both define the same plugin name, the credential store wins.

Plugin base URLs cannot include userinfo, query parameters, or fragments. Requests to plugins with local credentials bypass ambient `HTTP_PROXY` and `HTTPS_PROXY` settings. If an upstream response contains a complete local authorization representation or a supported encoded form of one, mkonnect returns a `502` instead of sending that response through the bridge.

The `connector` command is a subcommand of the `/mkonnect` binary, so you run it inside the container by the binary's path (`docker exec`/`kubectl exec` bypass the image entrypoint). Define a small shell function once, so that the examples below read `mkonnect_exec connector ...` (in Zsh, run `setopt interactivecomments` first so that the `#` comments are ignored). For Docker (change `mkonnect` if your container has another name):

```bash
mkonnect_exec() { docker exec -i mkonnect /mkonnect "$@"; }
```

For Kubernetes, after you set `NAMESPACE` to the release's namespace (the commands assume a release named `mkonnect`):

```bash
mkonnect_exec() { kubectl exec -i --namespace "${NAMESPACE:?set NAMESPACE}" deploy/mkonnect -- /mkonnect "$@"; }
```

Then:

```bash
# Bearer-authenticated tool (e.g. Grafana) — tokens must be piped via stdin so
# they never land in the process list or shell history:
printf %s "$GRAFANA_TOKEN" | \
  mkonnect_exec connector config set grafana \
    --base-url http://grafana.internal:3000 --auth bearer --token-stdin

# Basic-authenticated tool — e.g. Jenkins, whose REST API uses HTTP Basic with the
# API token as the password (it does not accept Bearer). The username and token
# stay in the local credential store; only the token is passed through stdin:
printf %s "$JENKINS_API_TOKEN" | \
  mkonnect_exec connector config set jenkins \
    --base-url http://jenkins.internal:8080 --auth basic \
    --username "$JENKINS_USERNAME" --token-stdin

# Unauthenticated tool:
mkonnect_exec connector config set prometheus --base-url http://prometheus.internal:9090

# Base URLs; credentials shown masked
mkonnect_exec connector config list
mkonnect_exec connector config remove jenkins
# Configured plugins on this connector
mkonnect_exec connector status
```

If your cluster does not allow `kubectl exec`, see [Configuring tools without `kubectl exec`](docs/setup.md#configuring-tools-without-kubectl-exec). Invoking a bare `connector` fails with `executable file not found in $PATH`. The running connector caches credentials in memory, so reload it after a change — `docker kill -s HUP mkonnect` (Docker) or `kubectl rollout restart deployment/mkonnect --namespace "$NAMESPACE"` (Kubernetes; the distroless image has no shell to signal PID 1). Bearer tokens must be at least 16 characters, basic-auth passwords at least 10 and sign-in-only (`--auth form`) passwords at least 8; all are accepted only through `--token-stdin`; `--token` is rejected to prevent exposure through command arguments and shell history. See the [Setup guide](docs/setup.md) for the full walkthrough.

## Releases

Each stable release has a [GitHub Release](https://github.com/memento-knowledge/mkonnect/releases) with release notes, a downloadable Helm chart, and its SHA-256 checksum. Releases use calendar identifiers in the form `YYYYMMDD.n`: the first release on a date is `.0`, then the index increases without gaps. You do not have to choose a release to install: the Docker image tag `latest` is the newest published release, and Helm installs the newest chart when you give no `--version`. `latest` moves with every release, so for production pin a release, ideally by image digest, which each release records in its `release-metadata.json` (see [Choosing a release](docs/installation.md#choosing-a-release)).

The container image uses the calendar release identifier. Helm requires its own SemVer chart version, and each chart's `appVersion` records the calendar release identifier that supplies its default image tag.

The published artifacts are:

- Container image: `public.ecr.aws/h2a8k0r3/memento-connector`, tagged with the release ID (`YYYYMMDD.n`) and `latest`
- Helm chart: `oci://public.ecr.aws/h2a8k0r3/mkonnect`, versioned with SemVer (the newest is used when you give no `--version`)

OCI Helm installation is recommended. If you download the chart from a GitHub Release instead, download its `.sha256` asset too and verify it with `sha256sum -c` before installing the local `.tgz` file.

## Running

### Docker

Follow the [Docker installation guide](docs/installation.md#option-a--docker). It keeps the
one-time registration token out of shell history and source checkouts, then removes it from the
container configuration only after the portal confirms registration. The guide also covers Docker
Desktop, Linux host, and sibling-container networking.

The container image is a distroless, non-root, statically linked binary — see the [Dockerfile](Dockerfile).

### Kubernetes (Helm)

Follow the [Helm installation guide](docs/installation.md#option-b--kubernetes-helm). It passes the
token using `--set-file`, retains it until the portal confirms registration, and explains the
remaining Helm release-history exposure. For GitOps (Argo CD, Flux) or a secret manager, the chart
can instead read the token from an existing Secret; see
[Taking the token from an existing Secret](docs/installation.md#taking-the-token-from-an-existing-secret-gitops).
The chart provisions a `PersistentVolumeClaim` so the
ML-DSA-65 key survives pod restarts. See [charts/mkonnect/values.yaml](charts/mkonnect/values.yaml)
for all options.

### From source

```bash
# Bash or Zsh; this path is intended for local development.
# Set GATEWAY_URL and CONNECTOR_ID to the values from the portal before you run it.
: "${GATEWAY_URL:?set GATEWAY_URL from the portal}" "${CONNECTOR_ID:?set CONNECTOR_ID from the portal}" &&
go build -o mkonnect ./cmd/mkonnect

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

REGISTRATION_TOKEN_FILE="$mkonnect_config_dir/registration.token" \
GATEWAY_URL="${GATEWAY_URL:?set GATEWAY_URL from the portal}" CONNECTOR_ID="${CONNECTOR_ID:?set CONNECTOR_ID from the portal}" ./mkonnect
```

The file is owner-only (`0600`), which `REGISTRATION_TOKEN_FILE` requires. After it has registered, stop the process, then restart without the token. Remove the variable together with the file: with `REGISTRATION_TOKEN_FILE` still set, a missing file makes startup fail.

```bash
: "${GATEWAY_URL:?set GATEWAY_URL from the portal}" "${CONNECTOR_ID:?set CONNECTOR_ID from the portal}" &&
unset REGISTRATION_TOKEN_FILE &&
rm "$mkonnect_config_dir/registration.token"
GATEWAY_URL="${GATEWAY_URL:?set GATEWAY_URL from the portal}" CONNECTOR_ID="${CONNECTOR_ID:?set CONNECTOR_ID from the portal}" ./mkonnect
```

For production, use the Docker or Helm instructions above.

## Development

```bash
# Run tests
go test ./... -race
# Vet
go vet ./...
# Formatting (should print nothing)
gofmt -l .
# Lint the chart
helm lint charts/mkonnect
```

CI (see [.github/workflows/ci.yml](.github/workflows/ci.yml)) runs tests, a lint gate (`gofmt`, `go vet`, `staticcheck`, `govulncheck`, `actionlint`), and Helm lint on every push and pull request. Versioned artifacts are published only by the [release workflow](.github/workflows/release.yml) when an annotated stable release tag is pushed.

## Project layout

| Path | Purpose |
|---|---|
| [`cmd/mkonnect`](cmd/mkonnect) | Entry point: dispatches the `connector` CLI, loads config, wires up the plugin registry, credential store, and WebSocket client. |
| [`internal/config`](internal/config) | Environment-variable configuration loading and validation. |
| [`internal/auth`](internal/auth) | ML-DSA-65 key storage (`keystore.go`) and challenge signing (`mldsa.go`). |
| [`internal/ws`](internal/ws) | WebSocket client: handshake, reconnect-with-backoff, heartbeat, and the `http_request` / `connection_status` / `test_connection` dispatch loop. |
| [`internal/browserreach`](internal/browserreach) | Browser-reach streams: the open checks, the TLS server-name check, flow control and the byte relay. |
| [`internal/plugin`](internal/plugin) | Plugin registry (`PLUGIN_*` env vars) and the HTTP reverse-proxy handler that injects local credentials. |
| [`internal/creds`](internal/creds) | Local credential store (`credentials.json`) — atomic, `0600`, reloadable. |
| [`internal/cli`](internal/cli) | The `connector config` / `connector status` subcommands. |
| [`internal/proto`](internal/proto) | JSON message types and the binary stream frames of the mkonnect ↔ Bridge Gateway protocol. |
| [`internal/version`](internal/version) | Build-time connector version, reported in the handshake. |
| [`charts/mkonnect`](charts/mkonnect) | Helm chart for Kubernetes deployment. |

## License

[MIT](LICENSE)

# boringd

Control plane for **boring computers** — a Firecracker microVM sandbox platform.

`boringd` is a single Go binary that manages Firecracker microVMs on one bare-metal
Ubuntu 24.04 host (x86_64 or arm64) with `/dev/kvm`. It exposes a REST API to create/list/delete/fork
microVMs, WebSocket endpoints for a live serial shell, a VNC desktop, and AI agents that
drive them, plus guest internet, port previews, file transfer, and an OpenAI-compatible
inference gateway. The built-in shell and computer-use agents can use either Anthropic API
access or a host-side OpenAI Codex subscription.

## How it works

Each machine is one `firecracker` child process launched by boringd:

```
firecracker --api-sock /opt/boring/run/<id>.sock --id <id>
```

boringd owns the child's **stdin/stdout** pipes. The guest kernel boots with
`console=ttyS0`, so the guest serial console is wired to firecracker's stdio:

- bytes boringd writes to child **stdin** → guest `/dev/ttyS0` (shell input)
- bytes the child writes to **stdout** → guest serial console (shell output)

A per-machine **Console** runs one pump goroutine that reads the child's stdout, keeps a
bounded scrollback buffer, and fans each chunk out to every subscriber. The boot-timer and
every WebSocket client subscribe to the same stream, so nobody misses bytes. `boot_ms` is
measured from just-before `InstanceStart` until the guest prints `BORING_READY` on serial.

Cold boot is the guaranteed path. Snapshot restore (`mode:"snapshot"`) and `branch` (fork
from a live snapshot) are best-effort optimizations that fall back cleanly.

## Endpoints

| Method         | Path                                  | Description                                                                                                                                                                      |
| -------------- | ------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| GET            | `/healthz`                            | `{"ok":true,"machines":<int>,"kvm":<bool>}` (no auth)                                                                                                                            |
| POST           | `/v1/machines`                        | body `{"template":"python","ttl_seconds":120,"net":false}` → machine                                                                                                             |
| GET            | `/v1/machines`                        | `{"machines":[...]}`                                                                                                                                                             |
| GET            | `/v1/machines/{id}`                   | machine or 404                                                                                                                                                                   |
| DELETE         | `/v1/machines/{id}`                   | 204 or 404                                                                                                                                                                       |
| POST           | `/v1/machines/{id}/exec`              | body `{"command":"…","timeout_seconds":30}` → `{"output","exit_code","timed_out","duration_ms"}` (409 while an exec/agent holds the console)                                     |
| POST           | `/v1/machines/{id}/extend`            | body `{"ttl_seconds":300}` (0/omitted → default) → machine with its new expiry                                                                                                   |
| POST           | `/v1/machines/{id}/branch`            | live fork → machine (501 if snapshot unavailable). `?count=N` forks N clones from ONE snapshot → `{"machines":[…]}`; partial failures keep the successes; forks carry `"parent"` |
| POST           | `/v1/machines/{id}/publish`           | body `{"name":"my-tpl"}` → freeze the machine as a template; boot it later via `{"template":"my-tpl"}` in ms (400 bad/built-in name, 409 exists, 429 quota)                      |
| GET            | `/v1/templates`                       | `{"templates":[…]}` — built-ins + published (name, size, display, source)                                                                                                        |
| DELETE         | `/v1/templates/{name}`                | remove a published template (400 for built-ins)                                                                                                                                  |
| GET            | `/v1/machines/{id}/screenshot`        | PNG of a desktop machine                                                                                                                                                         |
| POST           | `/v1/machines/{id}/upload`            | upload a file to `/root` (`X-Filename` header)                                                                                                                                   |
| GET            | `/v1/machines/{id}/download?path=`    | download a file (needs a connected machine)                                                                                                                                      |
| GET            | `/v1/machines/{id}/tty`               | WebSocket, binary frames both directions                                                                                                                                         |
| GET            | `/v1/machines/{id}/vnc`               | WebSocket, RFB/VNC framebuffer (desktop)                                                                                                                                         |
| GET            | `/v1/machines/{id}/agent?goal=`       | WebSocket, computer-use agent narration (JSON)                                                                                                                                   |
| GET            | `/v1/machines/{id}/shell-agent?goal=` | WebSocket, terminal agent narration (JSON)                                                                                                                                       |
| POST           | `/v1/chat/completions`                | OpenAI-compatible inference gateway                                                                                                                                              |
| GET            | `/v1/models`                          | models the gateway can serve                                                                                                                                                     |
| POST           | `/v1/volumes`                         | create a persistent volume (S3-backed)                                                                                                                                           |
| GET/DELETE     | `/v1/volumes/{id}`                    | volume metadata / delete                                                                                                                                                         |
| GET            | `/v1/volumes/{id}/files`              | list files                                                                                                                                                                       |
| PUT/GET/DELETE | `/v1/volumes/{id}/file?path=`         | upload / download / delete a file                                                                                                                                                |
| POST           | `/v1/machines/{id}/save?volume=`      | save a machine's /root into a volume                                                                                                                                             |

Preview: a Host of `<id>--<port>.<BORING_PREVIEW_BASE>` reverse-proxies to the guest's
port (see `preview.go`); `GET /internal/tls-check` gates Caddy on-demand TLS.

`<machine>` = `{"id","status","mode","boot_ms","template","created_at","expires_at"}`.
`mode` is `coldboot`, `snapshot`, or `warm` (from the desktop pool). IDs look like `m-<8 hex>`.

## Auth

If `BORING_TOKEN` is set, all `/v1/*` routes require `Authorization: Bearer <token>`.
The WebSocket routes also accept `?token=<token>`. `/healthz` is always open.

`BORING_TOKEN` protects boringd; it is not an OpenAI credential. A Codex-backed agent is
disabled on a non-loopback listener unless this token is configured. Codex authentication
stays in the dedicated host directory and is never copied into a guest rootfs.

## Environment variables

| Var                                  | Default                          | Meaning                                                                                                                         |
| ------------------------------------ | -------------------------------- | ------------------------------------------------------------------------------------------------------------------------------- |
| `BORING_TOKEN`                       | _(unset)_                        | Bearer token; empty disables auth                                                                                               |
| `BORING_CORS_ORIGIN`                 | _(unset)_                        | exact browser origin allowed to call a direct public endpoint                                                                   |
| `BORING_MAX`                         | `20`                             | max live machines (429 when full)                                                                                               |
| `BORING_MAX_TEMPLATES`               | `10`                             | max user-published templates (`/publish`); `0` disables publishing                                                              |
| `BORING_MAX_FORKS`                   | `8`                              | max clones per fleet fork (`branch?count=N`)                                                                                    |
| `BORING_ALLOW_PERSISTENT`            | `0`                              | `1` honors `"persistent": true` (no-TTL machines that run until deleted). Off by default so a public instance can't be drained. |
| `BORING_MEM_RESERVE_MB`              | `3072`                           | host RAM kept free; boot refused (429) rather than OOM the box (0 disables)                                                     |
| `BORING_FIRECRACKER_BIN`             | `/opt/boring/bin/firecracker`    | firecracker binary                                                                                                              |
| `BORING_KERNEL`                      | `/opt/boring/kernel/vmlinux`     | uncompressed kernel                                                                                                             |
| `BORING_ROOTFS`                      | `/opt/boring/rootfs/rootfs.ext4` | base rootfs                                                                                                                     |
| `BORING_TEMPLATES`                   | `/opt/boring/templates`          | snapshot template dir                                                                                                           |
| `BORING_RUN`                         | `/opt/boring/run`                | per-machine sockets/overlays                                                                                                    |
| `BORING_NET`                         | `0`                              | `1` enables guest internet (per-VM NIC + NAT; see `infra/latitude/net-setup.sh`)                                                |
| `BORING_NET_BRIDGE`                  | `boring0`                        | host bridge for guest taps                                                                                                      |
| `BORING_NET_SUBNET`                  | `10.200.0`                       | guest /24 prefix (gateway `.1`)                                                                                                 |
| `BORING_DESKTOP_POOL`                | `1`                              | warm desktops kept pre-booted for instant launch                                                                                |
| `BORING_PREVIEW_BASE`                | _(unset)_                        | wildcard host for previews, e.g. `previews.example.com`; unset disables                                                         |
| `BORING_LEASES`                      | `/var/lib/misc/dnsmasq.leases`   | dnsmasq lease file, for guest IP lookup                                                                                         |
| `BORING_ANTHROPIC_KEY`               | _(unset)_                        | powers the gateway's Claude path and the built-in agents when Anthropic is selected                                             |
| `BORING_OPENROUTER_KEY`              | _(unset)_                        | powers the gateway's non-Claude models                                                                                          |
| `BORING_AGENT_PROVIDER`              | `auto`                           | `anthropic`, `codex`, or `auto` (prefer a configured Anthropic key, then a ready Codex install)                                 |
| `BORING_AGENT_MODEL`                 | provider default                 | optional model override; Anthropic falls back to `claude-opus-4-8`, while blank lets Codex select its configured default        |
| `BORING_AGENT_MAX_STEPS`             | `30`                             | agent tool/turn cap (cost guard)                                                                                                |
| `BORING_AGENT_MAX_CONCURRENT`        | `2`                              | simultaneous agent runs; Codex subscription runs sharing one auth cache are additionally serialized                             |
| `BORING_CODEX_BIN`                   | `/usr/local/bin/codex`           | pinned host Codex CLI used for app-server sessions                                                                              |
| `BORING_CODEX_HOME`                  | `/var/lib/boring/codex`          | host-only Codex auth and configuration directory                                                                                |
| `BORING_CODEX_WORKDIR`               | `/var/lib/boring/codex-work`     | empty host working directory for ephemeral agent threads                                                                        |
| `BORING_CODEX_USER`                  | `boring-codex`                   | unprivileged OS account used to run the Codex process                                                                           |
| `BORING_INFER_MAX_TOKENS`            | `1024`                           | `max_tokens` clamp on the gateway                                                                                               |
| `BORING_INFER_RATE`                  | `20`                             | gateway requests/min per IP                                                                                                     |
| `BORING_DAILY_AGENT_MAX`             | `200`                            | global daily cap on agent runs (cost circuit breaker; 0 disables)                                                               |
| `BORING_DAILY_INFER_MAX`             | `3000`                           | global daily cap on inference requests (0 disables)                                                                             |
| `BORING_S3_ENDPOINT`                 | _(unset)_                        | S3 host:port for volumes (MinIO/Latitude); unset disables storage                                                               |
| `BORING_S3_KEY` / `BORING_S3_SECRET` | _(unset)_                        | S3 access key + secret                                                                                                          |
| `BORING_S3_BUCKET`                   | `boring-volumes`                 | bucket that holds all volumes                                                                                                   |
| `BORING_S3_SSL`                      | `0`                              | `1` for an https S3 endpoint                                                                                                    |
| `BORING_VOLUME_QUOTA_MB`             | `256`                            | per-volume size cap                                                                                                             |
| `BORING_VOLUME_TTL` / `_MAX`         | `86400` / `604800`               | default / max volume lifetime (s)                                                                                               |
| `BORING_VOLUME_RATE`                 | `10`                             | volume creations/min per IP                                                                                                     |

TTL is clamped to `[15, 900]` seconds, default `120`.

## Run

```sh
go build -o boringd ./...
BORING_TOKEN=secret ./boringd            # listens on 0.0.0.0:8080
```

Flags: `-addr` (default `0.0.0.0:8080`), `-max`.

### Quick demo

```sh
# create
curl -s -XPOST localhost:8080/v1/machines \
  -H 'Authorization: Bearer secret' \
  -d '{"template":"python","ttl_seconds":120}'

# attach a shell (needs a ws client, e.g. websocat)
websocat "ws://localhost:8080/v1/machines/<id>/tty?token=secret"
#   then type:  python3 -c 'print(2**10)'

# fork it
curl -s -XPOST localhost:8080/v1/machines/<id>/branch -H 'Authorization: Bearer secret'
```

Build/vet:

```sh
go mod tidy && go build ./... && go vet ./...
```

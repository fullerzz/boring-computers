# boring computers

[![CI](https://github.com/michaelshimeles/boring-computers/actions/workflows/ci.yml/badge.svg)](https://github.com/michaelshimeles/boring-computers/actions/workflows/ci.yml)

**On-demand Linux computers you can hand to an AI.**

Each one is a real [Firecracker](https://firecracker-microvm.github.io/) microVM —
a full machine with its own kernel — that boots in milliseconds, does its thing,
and self-destructs when it's done (or stays up as long as you want).
**Open source (Apache-2.0), self-hosted with your own keys or Codex subscription.**
[boringcomputers.com](https://boringcomputers.com) is a showcase; you run the real
thing yourself.

!["build a snake game I can play" → a warm desktop boots in seconds, the AI writes and serves the game, and you play it at a live URL](docs/demo.gif)

<details>
<summary>What a boring computer looks like</summary>

![A boring computer: a live desktop with a browser and calculator, a terminal with claude/codex/cursor/pi preinstalled, and an AI build box](docs/hero.png)

</details>

> One machine, everything on it — a live desktop with a real browser, a terminal
> with coding agents preinstalled, and an AI you can hand the whole thing to.
> Type _"build a snake game"_ and it writes it, runs it, and gives you a link to play.

## What you get

- **A computer** — a full Linux desktop (browser, terminal, apps) over VNC, or a
  fast headless shell.
- **Coding agents preinstalled** — `claude`, `codex`, `cursor`, `pi`, plus node,
  python, git and internet.
- **An AI that drives it** — say what you want. It either uses the screen
  (clicks, browses) or writes + runs code and hands you a **live URL**.
- **Files & ports** — drag files in and out; open any port through the daemon.
- **Fork** — clone a running computer, exact live state and all, in ~35 ms.
- **Storage** — persistent volumes (S3-backed) that outlive a machine.
- **Ephemeral or not** — machines self-destruct on a TTL by default; flip
  _keep alive_ and one runs until you stop it.

## Run your own

You need a machine that can run Firecracker — a Linux box with `/dev/kvm`, **or
just your Mac**:

**On a Linux box** — Ubuntu 24.04, **x86_64 or arm64**, with `/dev/kvm`
(bare-metal, or a VM with nested virtualization) that you can root-SSH into. One
command turns it into a running boringd:

```sh
git clone https://github.com/michaelshimeles/boring-computers
cd boring-computers && npm install

# Use your ChatGPT/Codex subscription for the built-in agents. The setup
# installs Codex on the host and prompts for a device login on first run.
BORING_AGENT_PROVIDER=codex BIND_LOCALHOST=1 ./infra/setup.sh root@YOUR_BOX_IP

# Or keep using an Anthropic API key.
BORING_ANTHROPIC_KEY=sk-ant-... ./infra/setup.sh root@YOUR_BOX_IP
```

Don't have a box? If you use [Latitude.sh](https://latitude.sh),
[`infra/latitude/provision.sh`](infra/latitude/provision.sh) creates one for you
first. Any other provider works too — just point `setup.sh` at it.

**On an Apple Silicon Mac** (M3 or later) — no server needed. One command builds
the whole arm64 stack in a nested-virt [Lima](https://lima-vm.io) VM; real
microVMs boot on your laptop (a shell restores from snapshot in ~5 ms):

```sh
brew install lima
BORING_AGENT_PROVIDER=codex ./infra/local/setup-local.sh
# boringd is now at http://localhost:8088 — details in infra/local/README.md
```

(Windows 11 via WSL2 is designed but not yet wired up — see
[`infra/local/README.md`](infra/local/README.md).)

Then run the site through the development proxy. This keeps the daemon token on
the server side and works for both HTTP and WebSocket requests:

```sh
# apps/web/.env
BORING_URL=http://localhost:8080   # use :8088 for the Mac/Lima setup
BORING_TOKEN=...                   # when setup configured or generated one
npm run dev -w web
```

For a deployed site, `PUBLIC_BORING_URL=https://boringd.example.com` makes the
browser connect directly. That mode needs HTTPS/WSS and a matching
`BORING_CORS_ORIGIN`; a token-protected daemon must sit behind an authenticating
HTTP + WebSocket reverse proxy because no daemon secret is shipped to browsers.

`setup.sh` options (env): `BORING_AGENT_PROVIDER=auto|codex|anthropic`,
`BORING_AGENT_MODEL` (optional model override), `BORING_CODEX_AUTH_FILE` (seed a
headless host from an existing Codex login), `BORING_TOKEN` (require auth),
`BORING_CORS_ORIGIN` (direct browser deployments), `BORING_S3_*` (persistent
volumes), `BIND_LOCALHOST=1` (reach it only via SSH tunnel — most private), and
`SKIP_DESKTOP=1` (skip the ~8-min desktop image).
Codex subscription auth powers only the built-in shell and computer-use agents;
the OpenAI-compatible inference gateway still uses Anthropic/OpenRouter API
keys. Full REST + WebSocket API in the [docs](https://boringcomputers.com/docs).

**From any AI** — an MCP server
([`boring-computers-mcp`](packages/mcp)) lets Claude Desktop, Cursor, and other
agents spin up and drive your computers as a tool:

```json
{
  "mcpServers": {
    "boring-computers": {
      "command": "npx",
      "args": ["-y", "boring-computers-mcp"],
      "env": {
        "BORING_URL": "http://localhost:8080",
        "BORING_TOKEN": "same-token-as-boringd"
      }
    }
  }
}
```

There's also an Effect-native TypeScript client,
[`boring-computers-sdk`](packages/sdk) (`npm install boring-computers-sdk`).

## How it works

Real hardware-virtualized isolation — a kernel per machine, not a shared
container. Each VM is jailed and resource-capped, restored from a memory
snapshot in ~3 ms, and self-destructs on a TTL (or runs until you stop it, when
the server enables `BORING_ALLOW_PERSISTENT`). Guests are network-isolated
behind an egress firewall. The control plane is [`boringd/`](boringd) (Go); host
setup is one command ([`infra/setup.sh`](infra/setup.sh)).

## Repo

A [Turborepo](https://turbo.build/repo) monorepo (npm workspaces):

```
apps/web/          the site — SvelteKit
boringd/           the control plane — Go, runs the microVMs
packages/sdk/      boring-computers-sdk — Effect-native TypeScript client
packages/mcp/      boring-computers-mcp — MCP server
infra/setup.sh     one-command host setup (any Ubuntu + KVM box)
infra/latitude/    rootfs/kernel/image builds, networking, Caddy, Latitude helpers
```

```sh
npm install      # all workspaces
npm run dev      # the site
npm run build    # production build
npm run check    # type-check
npm run lint     # prettier + eslint
```

## Contributing & license

Contributions welcome — see [CONTRIBUTING.md](CONTRIBUTING.md). Licensed under
[Apache 2.0](LICENSE).

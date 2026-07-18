#!/usr/bin/env bash
#
# setup.sh — turn a fresh Ubuntu 24.04 box (x86_64 or arm64) with /dev/kvm into a
# running boringd (the boring computers control plane), end to end, from your laptop.
#
# Provider-agnostic: works on any such box you can root-SSH into (Latitude,
# Hetzner, a bare-metal, a nested-virt VM, …). Idempotent — safe to re-run.
#
#   BORING_AGENT_PROVIDER=codex BIND_LOCALHOST=1 ./infra/setup.sh root@YOUR_BOX_IP
#   BORING_ANTHROPIC_KEY=sk-ant-... ./infra/setup.sh root@YOUR_BOX_IP
#
# Options (env vars):
#   BORING_AGENT_PROVIDER  auto (default), anthropic, or codex. Explicit codex
#                          installs the host CLI and authenticates it with ChatGPT
#   BORING_AGENT_MODEL     optional provider-specific model override
#   BORING_CODEX_AUTH_FILE seed first-time Codex auth from an existing auth.json
#   BORING_ANTHROPIC_KEY   powers Anthropic-selected agents + inference gateway
#   BORING_TOKEN           require this bearer token on /v1/* (recommended if the
#                          endpoint is public; omit only behind an SSH tunnel)
#   BORING_CORS_ORIGIN     browser origin allowed to call a public boringd
#   BORING_S3_ENDPOINT     S3 host for persistent volumes (+ _KEY/_SECRET/_BUCKET/
#                          _REGION/_SSL) — optional; omit to disable storage
#   SKIP_DESKTOP=1         skip the ~8-min desktop image build (browser + agents)
#   BIND_LOCALHOST=1       bind boringd to 127.0.0.1 (reach it only via SSH tunnel)
#
set -euo pipefail

TARGET="${1:-}"
if [[ -z "${TARGET}" || "${TARGET}" == "-h" || "${TARGET}" == "--help" ]]; then
	grep -E '^#( |$)' "$0" | sed 's/^# \{0,1\}//'
	exit 0
fi

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SSH_OPTS=(-o ConnectTimeout=20 -o StrictHostKeyChecking=accept-new)
SSH=(ssh "${SSH_OPTS[@]}" "${TARGET}")
GO_VERSION="1.25.0"
AGENT_PROVIDER="${BORING_AGENT_PROVIDER:-auto}"
CODEX_BIN="/usr/local/bin/codex"
CODEX_HOME="/var/lib/boring/codex"
CODEX_WORKDIR="/var/lib/boring/codex-work"
CODEX_USER="boring-codex"

log() { printf '\033[1;34m[setup]\033[0m %s\n' "$*"; }
die() { printf '\033[1;31m[setup:error]\033[0m %s\n' "$*" >&2; exit 1; }

# --- 0. preflight ------------------------------------------------------------
case "${AGENT_PROVIDER}" in
	auto | anthropic | codex) : ;;
	*) die "BORING_AGENT_PROVIDER must be auto, anthropic, or codex" ;;
esac
if [[ -n "${BORING_CODEX_AUTH_FILE:-}" && "${AGENT_PROVIDER}" != "codex" ]]; then
	die "BORING_CODEX_AUTH_FILE requires BORING_AGENT_PROVIDER=codex"
fi
if [[ -n "${BORING_CODEX_AUTH_FILE:-}" && ! -f "${BORING_CODEX_AUTH_FILE}" ]]; then
	die "BORING_CODEX_AUTH_FILE does not exist: ${BORING_CODEX_AUTH_FILE}"
fi
if [[ "${AGENT_PROVIDER}" == "codex" && -z "${BORING_TOKEN:-}" && "${BIND_LOCALHOST:-}" != "1" ]]; then
	die "Codex subscription auth requires BORING_TOKEN or BIND_LOCALHOST=1"
fi

log "Preflight on ${TARGET}…"
"${SSH[@]}" 'true' || die "can't SSH to ${TARGET}"
eval "$("${SSH[@]}" 'echo ARCH=$(uname -m) KVM=$([ -e /dev/kvm ] && echo yes || echo no) ID=$(. /etc/os-release; echo $VERSION_ID)')"
case "${ARCH}" in
	x86_64) GOARCH="amd64" ;;
	aarch64) GOARCH="arm64" ;;
	*) die "box arch is ${ARCH}; boringd needs x86_64 or aarch64" ;;
esac
[[ "${KVM}" == "yes" ]] || die "/dev/kvm missing — the box needs hardware/nested virtualization"
log "  ok: Ubuntu ${ID:-?} ${ARCH} with /dev/kvm"

# --- 1. ship infra scripts + boringd source ----------------------------------
log "Copying infra scripts + boringd source…"
"${SSH[@]}" 'mkdir -p /root/infra /opt/boring/src'
scp -q -o StrictHostKeyChecking=accept-new \
	"${REPO_ROOT}"/infra/latitude/*.sh "${REPO_ROOT}"/infra/latitude/*.service \
	"${REPO_ROOT}"/infra/latitude/Caddyfile "${TARGET}:/root/infra/"
rsync -az --delete -e "ssh -o StrictHostKeyChecking=accept-new" \
	--exclude '*_test.go' "${REPO_ROOT}/boringd/" "${TARGET}:/opt/boring/src/"

# --- 2. install Go (matching go.mod) -----------------------------------------
log "Ensuring Go ${GO_VERSION}…"
"${SSH[@]}" bash -euo pipefail <<EOF
if ! /usr/local/go/bin/go version 2>/dev/null | grep -q "go${GO_VERSION}"; then
  curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${GOARCH}.tar.gz" -o /tmp/go.tgz
  rm -rf /usr/local/go && tar -C /usr/local -xzf /tmp/go.tgz && rm -f /tmp/go.tgz
fi
/usr/local/go/bin/go version
EOF

# --- 3. bootstrap: firecracker, jailer, kernel, base rootfs ------------------
log "Bootstrap (firecracker + jailer + kernel + base rootfs)…"
"${SSH[@]}" 'bash /root/infra/bootstrap.sh'

if [[ "${AGENT_PROVIDER}" == "codex" ]]; then
	log "Installing the host Codex CLI…"
	"${SSH[@]}" 'bash /root/infra/install-codex.sh'

	if "${SSH[@]}" "test -s ${CODEX_HOME}/auth.json"; then
		log "Keeping the existing host Codex login."
	elif [[ -n "${BORING_CODEX_AUTH_FILE:-}" ]]; then
		log "Seeding the first host Codex login (secret not printed)…"
		"${SSH[@]}" "tmp=\$(mktemp); trap 'rm -f \"\${tmp}\"' EXIT; cat > \"\${tmp}\"; install -o ${CODEX_USER} -g ${CODEX_USER} -m0600 \"\${tmp}\" ${CODEX_HOME}/auth.json" \
			< "${BORING_CODEX_AUTH_FILE}"
	else
		log "First-time Codex login: open the displayed URL and enter its device code."
		ssh "${SSH_OPTS[@]}" -t "${TARGET}" \
			"runuser --user ${CODEX_USER} -- env HOME=${CODEX_HOME} CODEX_HOME=${CODEX_HOME} ${CODEX_BIN} login --device-auth"
	fi
	"${SSH[@]}" "test -s ${CODEX_HOME}/auth.json" || die "Codex login did not create ${CODEX_HOME}/auth.json"
	"${SSH[@]}" \
		"runuser --user ${CODEX_USER} -- env HOME=${CODEX_HOME} CODEX_HOME=${CODEX_HOME} ${CODEX_BIN} login status" || \
		die "Codex login validation failed; authenticate ${CODEX_USER} again"
fi

# --- 4. build the guest images + snapshot ------------------------------------
log "Building base rootfs (python + node + claude)…"
"${SSH[@]}" 'bash /root/infra/build-rootfs.sh'
log "Building the python snapshot template (~3ms restore)…"
"${SSH[@]}" 'bash /root/infra/build-template.sh python'
if [[ "${SKIP_DESKTOP:-}" == "1" ]]; then
	log "Skipping the desktop image (SKIP_DESKTOP=1)."
else
	log "Building the desktop image (chromium + node + coding agents) — a few minutes…"
	"${SSH[@]}" 'bash /root/infra/build-desktop-rootfs.sh'
fi

# --- 5. guest networking (bridge + NAT + egress firewall) --------------------
log "Setting up guest networking…"
"${SSH[@]}" bash -euo pipefail <<'EOF'
install -m0755 /root/infra/net-setup.sh /opt/boring/bin/net-setup.sh
bash /opt/boring/bin/net-setup.sh
cp /root/infra/boring-net.service /etc/systemd/system/ 2>/dev/null || true
systemctl daemon-reload && systemctl enable boring-net.service 2>/dev/null || true
EOF

# --- 6. build + install boringd, write env, start ----------------------------
log "Building + installing boringd…"
"${SSH[@]}" bash -euo pipefail <<'EOF'
cd /opt/boring/src
CGO_ENABLED=0 /usr/local/go/bin/go build -trimpath -ldflags="-s -w" -o /usr/local/bin/boringd .
cp /root/infra/boringd.service /etc/systemd/system/boringd.service
EOF

log "Writing config (secrets not printed)…"
ADDR="0.0.0.0:8080"; [[ "${BIND_LOCALHOST:-}" == "1" ]] && ADDR="127.0.0.1:8080"
# Private (localhost-bound) installs are single-owner, so no-TTL machines are
# safe to allow; a public bind leaves it off so it can't be drained.
ALLOW_PERSISTENT=0; [[ "${BIND_LOCALHOST:-}" == "1" ]] && ALLOW_PERSISTENT=1
"${SSH[@]}" "install -d -m0755 /etc/boring && umask 077 && cat > /etc/boring/boringd.env" <<EOF
BORING_ADDR=${ADDR}
BORING_ALLOW_PERSISTENT=${ALLOW_PERSISTENT}
BORING_JAILER=1
BORING_NET=1
BORING_TOKEN=${BORING_TOKEN:-}
BORING_CORS_ORIGIN=${BORING_CORS_ORIGIN:-}
BORING_AGENT_PROVIDER=${AGENT_PROVIDER}
BORING_AGENT_MODEL=${BORING_AGENT_MODEL:-}
BORING_CODEX_BIN=${CODEX_BIN}
BORING_CODEX_HOME=${CODEX_HOME}
BORING_CODEX_WORKDIR=${CODEX_WORKDIR}
BORING_CODEX_USER=${CODEX_USER}
BORING_ANTHROPIC_KEY=${BORING_ANTHROPIC_KEY:-}
BORING_OPENROUTER_KEY=${BORING_OPENROUTER_KEY:-}
BORING_S3_ENDPOINT=${BORING_S3_ENDPOINT:-}
BORING_S3_KEY=${BORING_S3_KEY:-}
BORING_S3_SECRET=${BORING_S3_SECRET:-}
BORING_S3_BUCKET=${BORING_S3_BUCKET:-boring-volumes}
BORING_S3_REGION=${BORING_S3_REGION:-}
BORING_S3_SSL=${BORING_S3_SSL:-}
EOF

"${SSH[@]}" 'systemctl daemon-reload && systemctl enable --now boringd && sleep 2 && systemctl is-active boringd'

# --- 7. verify ---------------------------------------------------------------
log "Health check…"
HEALTH="$("${SSH[@]}" 'curl -s --max-time 8 http://127.0.0.1:8080/healthz' || true)"
echo "  ${HEALTH}"
echo "${HEALTH}" | grep -q '"ok":true' || die "boringd is up but /healthz didn't return ok — check: ssh ${TARGET} journalctl -u boringd"

log "Done. boringd is running on ${TARGET}."
if [[ "${BIND_LOCALHOST:-}" == "1" ]]; then
	echo "  It's bound to localhost — reach it with:  ssh -N -L 8080:localhost:8080 ${TARGET}"
	echo "  then set apps/web/.env: BORING_URL=http://localhost:8080 (+ BORING_TOKEN) and npm run dev -w web"
else
	echo "  Point the site at it: PUBLIC_BORING_URL=http://<box-ip>:8080 (put it behind TLS for production)."
fi

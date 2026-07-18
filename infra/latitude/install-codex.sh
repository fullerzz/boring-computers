#!/usr/bin/env bash
#
# Install a pinned Codex CLI for boringd's built-in agents. Codex runs as a
# dedicated unprivileged user and keeps its subscription credentials outside
# guest root filesystems.

set -Eeuo pipefail

readonly CODEX_RELEASE="0.144.6"
readonly CODEX_USER="${BORING_CODEX_USER:-boring-codex}"
readonly CODEX_HOME_DIR="${BORING_CODEX_HOME:-/var/lib/boring/codex}"
readonly CODEX_WORK_DIR="${BORING_CODEX_WORKDIR:-/var/lib/boring/codex-work}"
readonly CODEX_BIN="/usr/local/bin/codex"
readonly CODEX_RUNTIME_ROOT="/opt/boring/codex"
readonly RELEASE_URL_ROOT="https://github.com/openai/codex/releases/download/rust-v${CODEX_RELEASE}"
readonly REQUIREMENTS_DIR="/etc/codex"
readonly REQUIREMENTS_FILE="${REQUIREMENTS_DIR}/requirements.toml"

tmp_dir=""
runtime_tmp=""
requirements_tmp=""
codex_link_tmp=""

log() { printf '\033[1;34m[install-codex]\033[0m %s\n' "$*"; }
die() { printf '\033[1;31m[install-codex:error]\033[0m %s\n' "$*" >&2; exit 1; }

cleanup() {
	if [[ -n "${tmp_dir}" && -d "${tmp_dir}" ]]; then
		rm -rf -- "${tmp_dir}"
	fi
	if [[ -n "${runtime_tmp}" && -d "${runtime_tmp}" ]]; then
		rm -rf -- "${runtime_tmp}"
	fi
	if [[ -n "${requirements_tmp}" && -f "${requirements_tmp}" ]]; then
		rm -f -- "${requirements_tmp}"
	fi
	if [[ -n "${codex_link_tmp}" && ( -f "${codex_link_tmp}" || -L "${codex_link_tmp}" ) ]]; then
		rm -f -- "${codex_link_tmp}"
	fi
}
trap cleanup EXIT

[[ "$(id -u)" -eq 0 ]] || die "must run as root"
command -v curl >/dev/null || die "curl is required (run bootstrap.sh first)"
command -v getent >/dev/null || die "getent is required"
command -v sha256sum >/dev/null || die "sha256sum is required"
command -v tar >/dev/null || die "tar is required"

case "$(uname -m)" in
	x86_64 | amd64)
		codex_target="x86_64-unknown-linux-musl"
		codex_sha256="99ae48e4743da6c530ecd998ab2f7e66572c092f4190c88dca8236c07b06ce1d"
		;;
	aarch64 | arm64)
		codex_target="aarch64-unknown-linux-musl"
		codex_sha256="b4359896bb548e02fdd72ea0cb3395fe8a88d20d3a4a421c4481e504f8e8927f"
		;;
	*) die "unsupported Codex architecture: $(uname -m)" ;;
esac

if ! getent group "${CODEX_USER}" >/dev/null; then
	groupadd --system "${CODEX_USER}"
fi
if ! id -u "${CODEX_USER}" >/dev/null 2>&1; then
	useradd --system \
		--gid "${CODEX_USER}" \
		--home-dir "${CODEX_HOME_DIR}" \
		--no-create-home \
		--shell /usr/sbin/nologin \
		"${CODEX_USER}"
fi

actual_home="$(getent passwd "${CODEX_USER}" | cut -d: -f6)"
[[ "${actual_home}" == "${CODEX_HOME_DIR}" ]] || \
	die "${CODEX_USER} already exists with home ${actual_home}; expected ${CODEX_HOME_DIR}"

install -d -m0755 /var/lib/boring
install -d -o "${CODEX_USER}" -g "${CODEX_USER}" -m0700 \
	"${CODEX_HOME_DIR}" "${CODEX_WORK_DIR}"
install -d -o root -g root -m0755 "${CODEX_RUNTIME_ROOT}"

tmp_dir="$(mktemp -d)"
config="${tmp_dir}/config.toml"
codex_asset="codex-package-${codex_target}.tar.gz"
codex_archive="${tmp_dir}/${codex_asset}"
codex_release_dir="${CODEX_RUNTIME_ROOT}/${CODEX_RELEASE}-${codex_target}"

log "Downloading the pinned Codex CLI ${CODEX_RELEASE} release…"
curl -fsSL --retry 3 --proto '=https' --tlsv1.2 \
	"${RELEASE_URL_ROOT}/${codex_asset}" -o "${codex_archive}"
[[ -s "${codex_archive}" ]] || die "downloaded Codex archive is empty"

# These digests come from the immutable rust-v0.144.6
# codex-package_SHA256SUMS release asset. Keeping them in this reviewed script
# authenticates both the selected release and the code that installs it.
actual_sha256="$(sha256sum "${codex_archive}" | awk '{print $1}')"
[[ "${actual_sha256}" == "${codex_sha256}" ]] || \
	die "Codex archive checksum mismatch for ${codex_asset}"

# Keep executable code root-owned and separate from the service-owned auth
# home. A compromised boring-codex account must not be able to replace a binary
# that a later root-run setup will execute.
runtime_tmp="$(mktemp -d "${CODEX_RUNTIME_ROOT}/.release.XXXXXX")"
tar -xzf "${codex_archive}" -C "${runtime_tmp}"
[[ -x "${runtime_tmp}/bin/codex" ]] || die "Codex archive is missing bin/codex"
chown -R root:root "${runtime_tmp}"
chmod -R a+rX,go-w "${runtime_tmp}"

rm -rf -- "${codex_release_dir}"
mv -- "${runtime_tmp}" "${codex_release_dir}"
runtime_tmp=""

codex_bin_dir="$(dirname "${CODEX_BIN}")"
install -d -o root -g root -m0755 "${codex_bin_dir}"
codex_link_tmp="${codex_bin_dir}/.codex.$$.tmp"
rm -f -- "${codex_link_tmp}"
ln -s "${codex_release_dir}/bin/codex" "${codex_link_tmp}"
mv -Tf -- "${codex_link_tmp}" "${CODEX_BIN}"
codex_link_tmp=""

[[ -x "${CODEX_BIN}" ]] || die "Codex install did not create ${CODEX_BIN}"
installed_release="$("${CODEX_BIN}" --version | awk '{print $NF}')"
[[ "${installed_release}" == "${CODEX_RELEASE}" ]] || \
	die "installed Codex ${installed_release}; expected ${CODEX_RELEASE}"

# The built-in agents expose their own narrowly-scoped dynamic tool. Disable
# Codex's host tools and integrations so the subscription cannot be used to
# inspect or mutate the control-plane host outside that tool boundary.
cat > "${config}" <<EOF
cli_auth_credentials_store = "file"
forced_login_method = "chatgpt"
approval_policy = "never"
sandbox_mode = "read-only"
allow_login_shell = false
web_search = "disabled"
include_environment_context = false
include_permissions_instructions = false
include_apps_instructions = false
include_collaboration_mode_instructions = false
mcp_servers = {}

[shell_environment_policy]
inherit = "none"
ignore_default_excludes = false
set = { HOME = "${CODEX_HOME_DIR}", PATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", LANG = "C.UTF-8" }
include_only = ["HOME", "PATH", "LANG"]
experimental_use_profile = false

[analytics]
enabled = false

[features]
apps = false
browser_use = false
browser_use_external = false
browser_use_full_cdp_access = false
code_mode = false
code_mode_host = false
computer_use = false
goals = false
hooks = false
image_generation = false
in_app_browser = false
memories = false
multi_agent = false
network_proxy = false
plugins = false
plugin_sharing = false
remote_plugin = false
shell_snapshot = false
shell_tool = false
skill_mcp_dependency_install = false
standalone_web_search = false
tool_call_mcp_elicitation = false
tool_suggest = false
unified_exec = false
workspace_dependencies = false
EOF

install -o "${CODEX_USER}" -g "${CODEX_USER}" -m0600 \
	"${config}" "${CODEX_HOME_DIR}/config.toml"
chown -R "${CODEX_USER}:${CODEX_USER}" "${CODEX_HOME_DIR}" "${CODEX_WORK_DIR}"
chmod 0700 "${CODEX_HOME_DIR}" "${CODEX_WORK_DIR}"

# System requirements cannot be relaxed by user or command-line configuration.
# Insert the scalar before any TOML table and retain every unrelated requirement.
install -d -m0755 "${REQUIREMENTS_DIR}"
requirements_tmp="$(mktemp "${REQUIREMENTS_DIR}/.requirements.toml.XXXXXX")"
{
	printf 'allow_remote_control = false\n'
	if [[ -f "${REQUIREMENTS_FILE}" ]]; then
		awk '
			BEGIN { in_table = 0 }
			/^[[:space:]]*\[/ { in_table = 1 }
			!in_table && /^[[:space:]]*allow_remote_control[[:space:]]*=/ { next }
			{ print }
		' "${REQUIREMENTS_FILE}"
	fi
} > "${requirements_tmp}"
chown root:root "${requirements_tmp}"
chmod 0644 "${requirements_tmp}"
mv -f -- "${requirements_tmp}" "${REQUIREMENTS_FILE}"
requirements_tmp=""

log "Installed $("${CODEX_BIN}" --version) for ${CODEX_USER}."

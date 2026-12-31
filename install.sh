#!/usr/bin/env bash
# Artel standalone install, setup, upgrade, and rollback helper for humans and agents.
# Pure-Go 4-binary set: artel, arteld, artelctl, arteltui.
# No sudo; installs strictly into a user-local directory (default: ~/.local/bin).
set -euo pipefail
umask 022

SCRIPT_VERSION="1.0.0"
DEFAULT_REPO="lllypuk/artel"
BINARIES=(artel arteld artelctl arteltui)

# Exit codes:
#   0 - success
#   1 - operational / network / checksum / build / verification / restart error
#   2 - invalid CLI flags or arguments
#   3 - precondition blocked (running arteld without --restart, install lock busy, unsupported OS/arch)
#   Note: `setup` delegates directly to `artelctl init` and forwards its stdout/stderr and exit codes
#         unchanged (where exit 3 means a live project was attached/configured with ready=false).

CMD=""
JSON_MODE=0
BIN_DIR="${ARTEL_BIN_DIR:-$HOME/.local/bin}"
BACKUP_BASE="${ARTEL_BACKUP_DIR:-${XDG_DATA_HOME:-$HOME/.local/share}/artel/backups}"
OWNER_DIR="${ARTEL_OWNER_DIR:-/tmp/artel-owner-$(id -u)}"
REPO="${ARTEL_GITHUB_REPO:-$DEFAULT_REPO}"
BASE_URL="${ARTEL_RELEASE_BASE_URL:-}"
VERSION=""
FROM_SOURCE=""
FROM_TARBALL=""
SHA256SUMS_PATH=""
SKILL_DIR=""
SKILL_SOURCE=""
BACKUP_TARGET=""
CHECK_LATEST=0
DO_RESTART=0
ASSUME_YES=0
FORCE=0
ARTEL_ENDPOINT_ARG="${ARTEL_ENDPOINT:-}"
ARTEL_TOKEN_ARG="${ARTEL_TOKEN_FILE:-}"
SETUP_ARGS=()

# Globals populated by helpers (avoiding command substitutions that swallow die_err JSON).
PLAT_OS=""
PLAT_ARCH=""
NORMALIZED_TAG=""
BACKUP_DIR_RESULT=""
VERIFIED_VERSION=""
INSTALLED_SKILL_PATH=""
INSTALLED_SKILL_BACKUP=""
INSTALLED_SKILL_CHANGED=0
PREPARED_SKILL_DIR=""
PREPARED_SKILL_DEST=""
PREPARED_SKILL_SRC=""
STAGED_BIN_TEMPS=()
DAEMON_STATE="stopped"
DAEMON_PID=""
DAEMON_INSTANCE_ID=""
DAEMON_LOCK_VERIFIED=0
DAEMON_STATUS_OK=0
POST_RESTART_CLEAR_ENDPOINT=0
LOCK_FD_OPEN=0
OWNER_PUBLISH_FD_OPEN=0
FALLBACK_LOCK_DIR=""
INSTALL_LOCK_ROOT="${ARTEL_LOCK_DIR:-/tmp/artel-install-locks-$(id -u)}"

CAPTURED_ARGV=()
CAPTURED_CWD=""
CAPTURED_ENV_SET=()
CAPTURED_ENV_KEYS=(PATH HOME XDG_DATA_HOME XDG_CONFIG_HOME XDG_STATE_HOME XDG_CACHE_HOME XDG_RUNTIME_DIR ARTEL_OWNER_DIR TMPDIR)
declare -A CAPTURED_ENV_MAP=()
declare -A CAPTURED_ENV_PRESENT=()

TMP_WORK=""
cleanup() {
  local tmp_f
  if [[ "${#STAGED_BIN_TEMPS[@]}" -gt 0 ]]; then
    for tmp_f in "${STAGED_BIN_TEMPS[@]}"; do
      rm -f "$tmp_f" 2>/dev/null || true
    done
    STAGED_BIN_TEMPS=()
  fi
  if [[ "$OWNER_PUBLISH_FD_OPEN" -eq 1 ]]; then
    exec 7>&- 2>/dev/null || true
    OWNER_PUBLISH_FD_OPEN=0
  fi
  if [[ "$LOCK_FD_OPEN" -eq 1 ]]; then
    exec 8>&- 2>/dev/null || true
    LOCK_FD_OPEN=0
  fi
  if [[ -n "${FALLBACK_LOCK_DIR:-}" && -d "$FALLBACK_LOCK_DIR" ]]; then
    rmdir "$FALLBACK_LOCK_DIR" 2>/dev/null || true
  fi
  if [[ -n "${TMP_WORK:-}" && -d "$TMP_WORK" ]]; then
    rm -rf "$TMP_WORK"
  fi
}
trap cleanup EXIT

usage() {
  cat <<'EOF'
Usage: install.sh <command> [options]

Commands:
  status         Inspect installed binaries, running arteld, backups, and optional latest release
  install        Install Artel (artel, arteld, artelctl, arteltui) into --bin-dir without sudo
  upgrade        Back up current binaries and upgrade Artel (refuses running arteld unless --restart)
  setup          Delegate project setup directly to `artelctl init` (forwards output & exit codes)
  install-skill  Install or update the portable agent SKILL.md into an explicit --skill-dir
  rollback       Restore binaries from the latest matching (or --backup DIR) backup

Common options:
  --bin-dir DIR           Target user-local binary directory (default: $ARTEL_BIN_DIR or ~/.local/bin)
  --backup-dir DIR        Backup storage root (default: $XDG_DATA_HOME/artel/backups)
  --repo OWNER/REPO       GitHub repository for releases (default: lllypuk/artel)
  --base-url URL          Override release download base URL (https:// or loopback http://127.0.0.1:PORT)
  --endpoint URL          Explicit arteld endpoint passed to artelctl status/snapshot
  --token-file PATH       Explicit owner token file passed to artelctl snapshot
  --json                  Emit structured JSON to stdout (recommended for agents)
  --help, -h              Show this help

Install / upgrade options:
  --version TAG           Release tag to install (e.g. v0.8.6; defaults to latest GitHub release)
  --from-source [DIR]     Build from a local Artel Git checkout instead of downloading a release
  --from-tarball FILE     Install from a local release .tar.gz archive (verifies SHA256SUMS)
  --sha256sums FILE       Explicit SHA256SUMS file for --from-tarball (default: sibling SHA256SUMS)
  --skill-dir DIR         Also install/update SKILL.md into this explicit agent skill directory
  --skill-source FILE     Local SKILL.md path when using --skill-dir / install-skill
  --restart               Opt-in: gracefully stop local owner arteld, upgrade, and restart with preserved flags
  --yes                   Confirm non-interactive --restart (agents must obtain owner approval first)
  --force                 Reinstall even if target version is already installed

Status / rollback options:
  --check-latest          Query latest published GitHub release tag in `status` (tag discovery only)
  --backup DIR            Specific backup directory to restore in `rollback`

Exit codes:
  0  Success
  1  Operational, download, checksum, build, verification, or restart failure
  2  Invalid arguments
  3  Precondition blocked (running arteld without --restart, busy install lock, or unsupported OS/arch)
     Note: `setup` forwards `artelctl init` exit codes directly (exit 3 = attached/configured, ready=false).
     Note: Rollback supports 4-binary v0.8+ backups; legacy v0.1.0 installs lack `artel` and `arteld --version`,
           and rolling back across SQLite schema bumps requires restoring a matching pre-upgrade `--data-dir` backup.
EOF
}

json_escape() {
  local s="$1"
  s="${s//\\/\\\\}"
  s="${s//\"/\\\"}"
  s="${s//$'\n'/\\n}"
  s="${s//$'\r'/\\r}"
  s="${s//$'\t'/\\t}"
  printf '%s' "$s"
}

json_str() {
  printf '"%s"' "$(json_escape "$1")"
}

json_str_or_null() {
  if [[ -z "$1" ]]; then
    printf 'null'
  else
    json_str "$1"
  fi
}

die_usage() {
  local msg="$1"
  if [[ "$JSON_MODE" -eq 1 ]]; then
    printf '{"ok":false,"code":2,"error":%s}\n' "$(json_str "$msg")"
  else
    printf 'install.sh: %s\n' "$msg" >&2
  fi
  exit 2
}

die_err() {
  local code="$1"
  local reason="$2"
  local msg="$3"
  local hint="${4:-}"
  local recovered="${5:-}"
  if [[ "$JSON_MODE" -eq 1 ]]; then
    if [[ -n "$recovered" ]]; then
      printf '{"ok":false,"code":%d,"reason":%s,"error":%s,"next_step":%s,"recovered":%s}\n' \
        "$code" "$(json_str "$reason")" "$(json_str "$msg")" "$(json_str_or_null "$hint")" "$recovered"
    else
      printf '{"ok":false,"code":%d,"reason":%s,"error":%s,"next_step":%s}\n' \
        "$code" "$(json_str "$reason")" "$(json_str "$msg")" "$(json_str_or_null "$hint")"
    fi
  else
    printf 'install.sh: %s\n' "$msg" >&2
    if [[ -n "$hint" ]]; then
      printf 'Next step: %s\n' "$hint" >&2
    fi
  fi
  exit "$code"
}

log_info() {
  if [[ "$JSON_MODE" -eq 0 ]]; then
    printf '%s\n' "$*"
  fi
}

normalize_path() {
  local p="$1"
  while [[ "$p" != "/" && "$p" == */ ]]; do
    p="${p%/}"
  done
  printf '%s' "$p"
}

# Pure-Bash lexical path cleaner matching Go filepath.Clean (resolves //, /./, and /foo/../).
clean_lexical_path() {
  local raw="$1"
  local is_abs=0
  [[ "$raw" == /* ]] && is_abs=1
  local IFS='/'
  local parts=() out=() seg
  read -r -a parts <<< "$raw"
  for seg in "${parts[@]}"; do
    case "$seg" in
      ""|".")
        continue
        ;;
      "..")
        if [[ "${#out[@]}" -gt 0 && "${out[$(( ${#out[@]} - 1 ))]}" != ".." ]]; then
          unset 'out[${#out[@]}-1]'
        elif [[ "$is_abs" -eq 0 ]]; then
          out+=("..")
        fi
        ;;
      *)
        out+=("$seg")
        ;;
    esac
  done
  local joined=""
  if [[ "${#out[@]}" -gt 0 ]]; then
    for seg in "${out[@]}"; do
      if [[ -n "$joined" ]]; then
        joined="${joined}/${seg}"
      else
        joined="$seg"
      fi
    done
  fi
  if [[ "$is_abs" -eq 1 ]]; then
    printf '/%s' "$joined"
  elif [[ -n "$joined" ]]; then
    printf '%s' "$joined"
  else
    printf '.'
  fi
}

normalize_tag_into() {
  local raw="$1"
  local stripped="${raw#v}"
  if [[ ! "$stripped" =~ ^[0-9]+\.[0-9]+\.[0-9]+([.-][0-9A-Za-z.-]+)?$ ]]; then
    die_usage "invalid version/tag: $1"
  fi
  NORMALIZED_TAG="v${stripped}"
}

detect_platform_vars() {
  local os arch
  os="$(uname -s | tr '[:upper:]' '[:lower:]')"
  arch="$(uname -m)"
  if [[ "$os" != "linux" ]]; then
    die_err 3 "unsupported_platform" "Artel releases currently support Linux only (detected: $os)" ""
  fi
  case "$arch" in
    x86_64|amd64) arch="amd64" ;;
    aarch64|arm64) arch="arm64" ;;
    *)
      die_err 3 "unsupported_platform" "unsupported CPU architecture: $arch" ""
      ;;
  esac
  PLAT_OS="$os"
  PLAT_ARCH="$arch"
}

is_group_or_world_writable() {
  local perm="$1"
  [[ "$perm" =~ [2367][0-7]$ || "$perm" =~ [2367]$ ]]
}

check_no_symlink_components() {
  local path="$1"
  local label="$2"
  local cur="$path"
  while [[ "$cur" != "/" && "$cur" != "." && -n "$cur" ]]; do
    if [[ -L "$cur" ]]; then
      die_err 1 "unsafe_path" "refusing symlink component in $label: $cur" ""
    fi
    cur="$(dirname "$cur")"
  done
}

require_safe_user_dir() {
  local dir label mode
  dir="$(normalize_path "$1")"
  label="$2"
  mode="${3:-0755}"
  if [[ "$dir" != /* ]]; then
    die_usage "$label must be an absolute path: $1"
  fi
  check_no_symlink_components "$dir" "$label"
  if [[ -e "$dir" && ! -d "$dir" ]]; then
    die_err 1 "unsafe_path" "$label exists and is not a directory: $dir" ""
  fi
  if [[ ! -d "$dir" ]]; then
    if ! (umask 022 && mkdir -p "$dir") 2>/dev/null; then
      die_err 1 "filesystem_error" "failed to create $label: $dir" "check parent directory permissions"
    fi
    if [[ "$mode" == "0700" ]]; then
      if ! chmod 0700 "$dir" 2>/dev/null; then
        die_err 1 "filesystem_error" "failed to set mode 0700 on $label: $dir" ""
      fi
    fi
  fi
  if [[ -L "$dir" ]]; then
    die_err 1 "unsafe_path" "refusing symlinked $label: $dir" ""
  fi
  local owner_uid perm
  owner_uid="$(stat -c '%u' "$dir")"
  if [[ "$owner_uid" != "$(id -u)" ]]; then
    die_err 1 "unsafe_path" "$label is not owned by current user: $dir" ""
  fi
  perm="$(stat -c '%a' "$dir")"
  if is_group_or_world_writable "$perm"; then
    die_err 1 "unsafe_path" "refusing group/world-writable $label ($perm): $dir" "chmod 755 or 700 on $dir"
  fi
}

require_safe_existing_file() {
  local path label check_parents
  path="$(normalize_path "$1")"
  label="$2"
  check_parents="${3:-1}"
  if [[ -L "$path" ]]; then
    die_err 1 "unsafe_path" "refusing symlink $label: $path" ""
  fi
  if [[ "$check_parents" -eq 1 && "$path" == /* ]]; then
    check_no_symlink_components "$(dirname "$path")" "$label"
  fi
  if [[ ! -f "$path" ]]; then
    die_err 1 "unsafe_path" "$label is missing or not a regular file: $path" ""
  fi
  local owner_uid perm
  owner_uid="$(stat -c '%u' "$path")"
  if [[ "$owner_uid" != "$(id -u)" ]]; then
    die_err 1 "unsafe_path" "$label is not owned by current user: $path" ""
  fi
  perm="$(stat -c '%a' "$path")"
  if is_group_or_world_writable "$perm"; then
    die_err 1 "unsafe_path" "refusing group/world-writable $label ($perm): $path" "chmod go-w on $path"
  fi
}

check_target_files_safe() {
  local dir="$1"
  shift
  local name path
  for name in "$@"; do
    path="$dir/$name"
    if [[ -L "$path" ]]; then
      die_err 1 "unsafe_path" "refusing to overwrite symlink target: $path" ""
    fi
    if [[ -e "$path" ]]; then
      require_safe_existing_file "$path" "target binary $name" 0
    fi
  done
}

validate_download_url() {
  local url="$1"
  if [[ "$url" =~ ^https://[^[:space:]]+$ ]]; then
    return 0
  fi
  if [[ "$url" =~ ^http://127\.0\.0\.1:[0-9]+(/[^[:space:]@]*)?$ ]]; then
    return 0
  fi
  die_err 1 "unsafe_url" "refusing unsafe download URL (only https:// or loopback http://127.0.0.1:PORT without userinfo allowed): $url" ""
}

require_downloader() {
  if ! command -v curl >/dev/null 2>&1 && ! command -v wget >/dev/null 2>&1; then
    die_err 1 "missing_downloader" "neither curl nor wget is installed" "install curl or use --from-tarball / --from-source"
  fi
}

http_get() {
  local url="$1"
  local dest="$2"
  if command -v curl >/dev/null 2>&1; then
    if [[ "$url" == https://* ]]; then
      curl -fsSL --proto '=https' --proto-redir '=https' --max-time 120 -o "$dest" "$url" 2>/dev/null
    else
      curl -fsSL --proto '=http' --max-redirs 0 --max-time 120 -o "$dest" "$url" 2>/dev/null
    fi
  else
    if [[ "$url" == https://* ]]; then
      wget -q --https-only --timeout=120 -O "$dest" "$url" 2>/dev/null
    else
      wget -q --max-redirect=0 --timeout=120 -O "$dest" "$url" 2>/dev/null
    fi
  fi
}

http_get_stdout() {
  local url="$1"
  if command -v curl >/dev/null 2>&1; then
    if [[ "$url" == https://* ]]; then
      curl -fsSL --proto '=https' --proto-redir '=https' --max-time 30 -H "Accept: application/vnd.github+json" "$url" 2>/dev/null
    else
      curl -fsSL --proto '=http' --max-redirs 0 --max-time 30 -H "Accept: application/vnd.github+json" "$url" 2>/dev/null
    fi
  else
    if [[ "$url" == https://* ]]; then
      wget -q --https-only --timeout=30 -O - "$url" 2>/dev/null
    else
      wget -q --max-redirect=0 --timeout=30 -O - "$url" 2>/dev/null
    fi
  fi
}

resolve_latest_tag_into() {
  local required="$1" # 1=mandatory (fail on missing downloader/network), 0=best-effort
  NORMALIZED_TAG=""
  local url
  if [[ -n "$BASE_URL" ]]; then
    url="${BASE_URL%/}/latest.json"
  else
    url="https://api.github.com/repos/${REPO}/releases/latest"
  fi
  validate_download_url "$url"
  if [[ "$required" -eq 1 ]]; then
    require_downloader
  elif ! command -v curl >/dev/null 2>&1 && ! command -v wget >/dev/null 2>&1; then
    return 1
  fi
  local body tag
  if ! body="$(http_get_stdout "$url")"; then
    return 1
  fi
  tag="$(printf '%s' "$body" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
  if [[ -z "$tag" ]]; then
    return 1
  fi
  local stripped="${tag#v}"
  if [[ ! "$stripped" =~ ^[0-9]+\.[0-9]+\.[0-9]+([.-][0-9A-Za-z.-]+)?$ ]]; then
    return 1
  fi
  NORMALIZED_TAG="v${stripped}"
  return 0
}

is_safe_executable_file() {
  local path="$1"
  [[ -f "$path" && ! -L "$path" && -x "$path" ]] || return 1
  local owner_uid perm
  owner_uid="$(stat -c '%u' "$path" 2>/dev/null || printf '')"
  [[ "$owner_uid" == "$(id -u)" ]] || return 1
  perm="$(stat -c '%a' "$path" 2>/dev/null || printf '777')"
  ! is_group_or_world_writable "$perm"
}

find_artelctl_bin() {
  if is_safe_executable_file "$BIN_DIR/artelctl"; then
    printf '%s' "$BIN_DIR/artelctl"
    return 0
  fi
  local from_path
  if from_path="$(command -v artelctl 2>/dev/null)"; then
    if is_safe_executable_file "$from_path"; then
      printf '%s' "$from_path"
      return 0
    fi
  fi
  return 1
}

read_binary_version() {
  local bin_path="$1"
  local bin_name="$2"
  if ! is_safe_executable_file "$bin_path"; then
    printf ''
    return 0
  fi
  local out
  if ! out="$("$bin_path" --version 2>/dev/null | head -n 1)"; then
    printf ''
    return 0
  fi
  if [[ "$out" == "$bin_name "* ]]; then
    printf '%s' "${out#"$bin_name "}"
  else
    printf '%s' "$out"
  fi
}

pid_is_alive() {
  local pid="$1"
  if ! kill -0 "$pid" 2>/dev/null; then
    return 1
  fi
  local stat_line
  stat_line="$(cat "/proc/$pid/stat" 2>/dev/null || true)"
  if [[ -z "$stat_line" || "$stat_line" == *") Z "* || "$stat_line" == *") X "* ]]; then
    return 1
  fi
  return 0
}

pid_looks_like_arteld() {
  local pid="$1"
  local comm argv0=""
  comm="$(cat "/proc/$pid/comm" 2>/dev/null || true)"
  if [[ -r "/proc/$pid/cmdline" ]]; then
    IFS= read -r -d '' argv0 < "/proc/$pid/cmdline" || true
  fi
  local base_argv0=""
  if [[ -n "$argv0" ]]; then
    base_argv0="$(basename "$argv0")"
  fi
  [[ "$comm" == "arteld" || "$base_argv0" == "arteld" ]]
}

pid_holds_flock_on_inode() {
  local pid="$1"
  local target_inode="$2"
  [[ -r /proc/locks && -n "$target_inode" ]] || return 1
  local locks_data _idx kind mode access lpid dev_inode _rest
  locks_data="$(cat /proc/locks 2>/dev/null || true)"
  while read -r _idx kind mode access lpid dev_inode _rest; do
    if [[ "$kind" == "FLOCK" && "$access" == "WRITE" && "$lpid" == "$pid" && "${dev_inode##*:}" == "$target_inode" ]]; then
      return 0
    fi
  done <<< "$locks_data"
  return 1
}

# Verify exclusive FLOCK WRITE directly on /proc/<pid>/fdinfo/<fd_num> (atomic per-FD kernel metadata,
# immune to /proc/locks seq_file pagination shifts under heavy concurrent locking).
fd_holds_flock_write() {
  local pid="$1"
  local fd_num="$2"
  local target_inode="$3"
  [[ -n "$pid" && -n "$fd_num" && -n "$target_inode" ]] || return 1
  local fdinfo="/proc/$pid/fdinfo/$fd_num"
  if [[ -r "$fdinfo" ]]; then
    local info_data line _lbl _idx kind mode access lpid dev_inode _rest
    info_data="$(cat "$fdinfo" 2>/dev/null || true)"
    while IFS= read -r line; do
      if [[ "$line" == lock:* ]]; then
        read -r _lbl _idx kind mode access lpid dev_inode _rest <<< "$line"
        if [[ "$kind" == "FLOCK" && "$access" == "WRITE" && "$lpid" == "$pid" && "${dev_inode##*:}" == "$target_inode" ]]; then
          return 0
        fi
      fi
    done <<< "$info_data"
    return 1
  fi
  pid_holds_flock_on_inode "$pid" "$target_inode"
}

# Verify that one specific PID is alive, owned by current UID, matches arteld,
# AND holds both an open FD on owner.lock and an exclusive kernel FLOCK WRITE on its inode.
pid_owns_active_owner_lock() {
  local pid="$1"
  local my_uid lock_path lock_inode fd fd_num target
  my_uid="$(id -u)"
  lock_path="${OWNER_DIR}/owner.lock"
  [[ -n "$pid" && -d "/proc/$pid" ]] || return 1
  [[ "$(stat -c '%u' "/proc/$pid" 2>/dev/null || true)" == "$my_uid" ]] || return 1
  pid_is_alive "$pid" || return 1
  pid_looks_like_arteld "$pid" || return 1
  [[ -f "$lock_path" && ! -L "$lock_path" ]] || return 1
  lock_inode="$(stat -c '%i' "$lock_path" 2>/dev/null || true)"
  for fd in "/proc/$pid"/fd/*; do
    [[ -L "$fd" ]] || continue
    target="$(readlink "$fd" 2>/dev/null || true)"
    if [[ "$target" == "$lock_path" || "$target" == "$lock_path (deleted)" ]]; then
      fd_num="${fd##*/}"
      if fd_holds_flock_write "$pid" "$fd_num" "$lock_inode"; then
        return 0
      fi
    fi
  done
  return 1
}

# Find unique live arteld PIDs owned by current user holding exclusive flock on owner.lock.
# Sets global FIND_LOCK_VERIFIED=1 only when results come from the exact exclusive owner.lock scan.
find_local_arteld_pids_into() {
  local my_uid lock_path lock_glob lock_inode hit pid fd_num comm seen=" "
  my_uid="$(id -u)"
  lock_path="${OWNER_DIR}/owner.lock"
  FOUND_ARTELD_PIDS=()
  FIND_LOCK_VERIFIED=0

  # 1. Exact check: live process owned by current UID holding BOTH an open FD on owner.lock
  #    AND an exclusive kernel FLOCK WRITE lock on its inode, with arteld process identity.
  if [[ -f "$lock_path" && ! -L "$lock_path" ]]; then
    lock_inode="$(stat -c '%i' "$lock_path" 2>/dev/null || true)"
    lock_glob="$lock_path"
    lock_glob="${lock_glob//\\/\\\\}"
    lock_glob="${lock_glob//\*/\\*}"
    lock_glob="${lock_glob//\?/\\?}"
    lock_glob="${lock_glob//\[/\\[}"
    lock_glob="${lock_glob//\]/\\]}"
    while IFS= read -r hit; do
      [[ "$hit" == /proc/*/fd/* ]] || continue
      pid="${hit#/proc/}"
      pid="${pid%%/fd/*}"
      fd_num="${hit##*/fd/}"
      [[ "$seen" == *" $pid "* ]] && continue
      if pid_is_alive "$pid" && pid_looks_like_arteld "$pid" && fd_holds_flock_write "$pid" "$fd_num" "$lock_inode"; then
        seen+="$pid "
        FOUND_ARTELD_PIDS+=("$pid")
      fi
    done < <(find /proc/[0-9]*/fd -maxdepth 1 -user "$my_uid" \
      \( -lname "$lock_glob" -o -lname "${lock_glob} (deleted)" \) 2>/dev/null || true)
    if [[ "${#FOUND_ARTELD_PIDS[@]}" -gt 0 ]]; then
      FIND_LOCK_VERIFIED=1
      return 0
    fi
  fi

  # 2. Fallback: only when OWNER_DIR is the default /tmp/artel-owner-<uid> and no lock hit
  #    (e.g. legacy pre-owner-lock arteld). Used ONLY to block unsafe overwrites; NEVER enables --restart.
  if [[ "$OWNER_DIR" == "/tmp/artel-owner-${my_uid}" ]]; then
    while read -r pid comm; do
      [[ -n "$pid" && "$comm" == "arteld" ]] || continue
      [[ "$seen" == *" $pid "* ]] && continue
      if pid_is_alive "$pid" && pid_looks_like_arteld "$pid"; then
        seen+="$pid "
        FOUND_ARTELD_PIDS+=("$pid")
      fi
    done < <(ps -u "$my_uid" -o pid=,comm= 2>/dev/null || true)
  fi
}

read_instance_id_from_discovery() {
  local inst_file="${OWNER_DIR}/instance.json"
  if [[ -f "$inst_file" && ! -L "$inst_file" && "$(stat -c '%u' "$inst_file" 2>/dev/null || true)" == "$(id -u)" ]]; then
    sed -n 's/.*"database_instance_id"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$inst_file" 2>/dev/null | head -n 1
  fi
}

run_artelctl_probe() {
  local clear_ep="$1"
  local bin="$2"
  shift 2
  if [[ "$clear_ep" -eq 1 ]]; then
    env -u ARTEL_ENDPOINT "$bin" "$@"
  else
    "$bin" "$@"
  fi
}

probe_daemon_status() {
  local token_override="${1:-$ARTEL_TOKEN_ARG}"
  local clear_ep="${2:-0}"
  DAEMON_STATE="stopped"
  DAEMON_PID=""
  DAEMON_INSTANCE_ID=""
  DAEMON_LOCK_VERIFIED=0
  DAEMON_STATUS_OK=0

  local artelctl_bin=""
  local status_args=(status --json)
  if [[ "$clear_ep" -eq 0 && -n "$ARTEL_ENDPOINT_ARG" ]]; then
    status_args+=(--endpoint "$ARTEL_ENDPOINT_ARG")
  fi

  if artelctl_bin="$(find_artelctl_bin 2>/dev/null)"; then
    if run_artelctl_probe "$clear_ep" "$artelctl_bin" "${status_args[@]}" >/dev/null 2>&1; then
      DAEMON_STATUS_OK=1
    fi
  fi

  find_local_arteld_pids_into

  if [[ "${#FOUND_ARTELD_PIDS[@]}" -gt 1 ]]; then
    DAEMON_STATE="ambiguous"
    DAEMON_PID="${FOUND_ARTELD_PIDS[0]}"
  elif [[ "${#FOUND_ARTELD_PIDS[@]}" -eq 1 ]]; then
    DAEMON_STATE="running"
    DAEMON_PID="${FOUND_ARTELD_PIDS[0]}"
    DAEMON_LOCK_VERIFIED="$FIND_LOCK_VERIFIED"
  elif [[ "$DAEMON_STATUS_OK" -eq 1 ]]; then
    DAEMON_STATE="running"
  fi

  # Only read live database identity after a live artelctl status probe succeeds (never pair stale discovery).
  if [[ "$DAEMON_STATE" == "running" && "$DAEMON_STATUS_OK" -eq 1 && -n "$artelctl_bin" ]]; then
    local snap_args=(snapshot --json)
    if [[ "$clear_ep" -eq 0 && -n "$ARTEL_ENDPOINT_ARG" ]]; then
      snap_args+=(--endpoint "$ARTEL_ENDPOINT_ARG")
    fi
    if [[ -n "$token_override" ]]; then
      snap_args+=(--token-file "$token_override")
    fi
    local snap_raw
    if snap_raw="$(run_artelctl_probe "$clear_ep" "$artelctl_bin" "${snap_args[@]}" 2>/dev/null)"; then
      DAEMON_INSTANCE_ID="$(printf '%s' "$snap_raw" | sed -n 's/.*"instance_id"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
    fi
    if [[ -z "$DAEMON_INSTANCE_ID" ]]; then
      DAEMON_INSTANCE_ID="$(read_instance_id_from_discovery)"
    fi
  fi
}

# Read NUL-delimited /proc/<pid>/cmdline and scan /proc/<pid>/environ, retaining ONLY
# the explicit allowlist of non-secret path/scope variables (CAPTURED_ENV_KEYS) for restart.
capture_daemon_invocation() {
  local pid="$1"
  CAPTURED_ARGV=()
  CAPTURED_CWD=""
  CAPTURED_ENV_MAP=()
  CAPTURED_ENV_PRESENT=()
  if [[ -z "$pid" || ! -r "/proc/$pid/cmdline" ]]; then
    return 1
  fi
  local arg
  while IFS= read -r -d '' arg; do
    CAPTURED_ARGV+=("$arg")
  done < "/proc/$pid/cmdline"
  if [[ "${#CAPTURED_ARGV[@]}" -eq 0 ]]; then
    return 1
  fi
  if ! pid_looks_like_arteld "$pid"; then
    return 1
  fi
  CAPTURED_CWD="$(readlink "/proc/$pid/cwd" 2>/dev/null || printf '%s' "$HOME")"
  if [[ -r "/proc/$pid/environ" ]]; then
    local kv key val allow
    while IFS= read -r -d '' kv; do
      [[ "$kv" == *=* ]] || continue
      key="${kv%%=*}"
      val="${kv#*=}"
      for allow in "${CAPTURED_ENV_KEYS[@]}"; do
        if [[ "$key" == "$allow" ]]; then
          CAPTURED_ENV_MAP["$key"]="$val"
          CAPTURED_ENV_PRESENT["$key"]=1
          break
        fi
      done
    done < "/proc/$pid/environ"
  fi
  return 0
}

# Return the LAST occurrence of a Go string flag from CAPTURED_ARGV (matching flag.FlagSet).
extract_flag_from_captured_argv() {
  local flag_name="$1" # without leading dashes, e.g. data-dir, token-file, listen
  local i=1 n="${#CAPTURED_ARGV[@]}" a found=0 val=""
  while [[ "$i" -lt "$n" ]]; do
    a="${CAPTURED_ARGV[$i]}"
    [[ "$a" == "--" ]] && break
    case "$a" in
      "--${flag_name}"|"-${flag_name}")
        if [[ $((i + 1)) -lt "$n" ]]; then
          val="${CAPTURED_ARGV[$((i + 1))]}"
          found=1
          i=$((i + 2))
          continue
        fi
        ;;
      "--${flag_name}="*)
        val="${a#"--${flag_name}="}"
        found=1
        ;;
      "-${flag_name}="*)
        val="${a#"-${flag_name}="}"
        found=1
        ;;
    esac
    i=$((i + 1))
  done
  if [[ "$found" -eq 1 ]]; then
    printf '%s' "$val"
    return 0
  fi
  return 1
}

daemon_uses_ephemeral_port() {
  local listen_val=""
  if listen_val="$(extract_flag_from_captured_argv "listen")"; then
    [[ "$listen_val" == *:0 ]] && return 0
  fi
  return 1
}

resolve_daemon_data_dir() {
  local raw=""
  if raw="$(extract_flag_from_captured_argv "data-dir")" && [[ -n "$raw" ]]; then
    if [[ "$raw" != /* ]]; then
      raw="${CAPTURED_CWD%/}/${raw}"
    fi
    clean_lexical_path "$raw"
    return 0
  fi
  local d_home="${CAPTURED_ENV_MAP[HOME]:-$HOME}"
  local d_xdg="${CAPTURED_ENV_MAP[XDG_DATA_HOME]:-}"
  if [[ -n "$d_xdg" ]]; then
    clean_lexical_path "${d_xdg}/artel/v2"
  else
    clean_lexical_path "${d_home}/.local/share/artel/v2"
  fi
}

resolve_daemon_token_arg() {
  if [[ -n "$ARTEL_TOKEN_ARG" ]]; then
    printf '%s' "$ARTEL_TOKEN_ARG"
    return 0
  fi
  local raw=""
  if raw="$(extract_flag_from_captured_argv "token-file")" && [[ -n "$raw" ]]; then
    if [[ "$raw" != /* ]]; then
      raw="${CAPTURED_CWD%/}/${raw}"
    fi
    clean_lexical_path "$raw"
    return 0
  fi
  printf ''
}

verify_restart_target_matches_bin_dir() {
  local pid="$1"
  local expected_ver="$2"
  local b
  for b in "${BINARIES[@]}"; do
    if [[ ! -f "$BIN_DIR/$b" || -L "$BIN_DIR/$b" ]]; then
      die_err 3 "restart_source_mismatch" \
        "refusing --restart: $BIN_DIR does not contain a complete 4-binary installation to back up and recover ($b missing)" \
        "stop arteld manually and install without --restart, or point --bin-dir to the running installation"
    fi
  done
  local proc_exe bin_exe
  proc_exe="$(readlink -f "/proc/$pid/exe" 2>/dev/null || true)"
  bin_exe="$(readlink -f "$BIN_DIR/arteld" 2>/dev/null || true)"
  if [[ -z "$proc_exe" || -z "$bin_exe" || "$proc_exe" != "$bin_exe" ]]; then
    die_err 3 "restart_source_mismatch" \
      "refusing --restart: running arteld (${proc_exe:-unknown}) does not match $BIN_DIR/arteld" \
      "stop arteld manually or pass --bin-dir matching the running arteld"
  fi
  if [[ -z "$expected_ver" ]] || ! verify_installed_binaries_version "$expected_ver"; then
    die_err 3 "restart_source_mismatch" \
      "refusing --restart: binaries in $BIN_DIR do not all report a consistent version (${expected_ver:-unknown}); automated recovery requires a uniform pre-upgrade set" \
      "stop arteld manually and reinstall without --restart"
  fi
}

stop_local_arteld() {
  local pid="$1"
  if [[ -z "$pid" ]] || ! pid_is_alive "$pid"; then
    return 0
  fi
  kill -TERM "$pid" 2>/dev/null || return 1
  local tries=0
  while pid_is_alive "$pid"; do
    tries=$((tries + 1))
    if [[ "$tries" -ge 150 ]]; then
      return 1
    fi
    sleep 0.1
  done
  return 0
}

force_stop_child_pid() {
  local pid="$1"
  [[ -n "$pid" ]] || return 0
  if pid_is_alive "$pid"; then
    kill -TERM "$pid" 2>/dev/null || true
    local tries=0
    while pid_is_alive "$pid" && [[ "$tries" -lt 50 ]]; do
      tries=$((tries + 1))
      sleep 0.1
    done
  fi
  if pid_is_alive "$pid"; then
    kill -KILL "$pid" 2>/dev/null || true
    sleep 0.1
  fi
  wait "$pid" 2>/dev/null || true
}

start_restarted_arteld() {
  local new_bin="$1"
  local strip_observer="${2:-1}" # 1=strip legacy observer-socket for replacement, 0=preserve verbatim for recovery/rollback
  local log_dir log_file
  log_dir="$(resolve_daemon_data_dir)"
  (umask 077 && mkdir -p "$log_dir") 2>/dev/null || true
  log_file="$log_dir/arteld.log"
  if [[ ! -L "$log_file" ]]; then
    (umask 077 && : >> "$log_file") 2>/dev/null || true
    chmod 0600 "$log_file" 2>/dev/null || true
  fi

  local launch_args=("$new_bin")
  local i=1 a
  while [[ "$i" -lt "${#CAPTURED_ARGV[@]}" ]]; do
    a="${CAPTURED_ARGV[$i]}"
    # Drop removed observer-socket flag (single- or double-dash, space or =) only for upgraded replacement.
    if [[ "$strip_observer" -eq 1 ]]; then
      case "$a" in
        --observer-socket|-observer-socket)
          i=$((i + 2))
          continue
          ;;
        --observer-socket=*|-observer-socket=*)
          i=$((i + 1))
          continue
          ;;
      esac
    fi
    launch_args+=("$a")
    i=$((i + 1))
  done

  # Resolve setsid before restoring captured PATH so restarted arteld runs in its own session/PGID
  # (surviving agent tool runners that clean up their own process group on command exit).
  local setsid_bin=""
  setsid_bin="$(command -v setsid 2>/dev/null || true)"

  # Launch in a subshell with SIGHUP ignored, detached session (when setsid is available),
  # closed install lock FD (8>&-), and exact captured non-secret path env vars.
  (
    trap '' HUP
    cd "${CAPTURED_CWD:-$HOME}" 2>/dev/null || cd "$HOME"
    local k
    for k in "${CAPTURED_ENV_KEYS[@]}"; do
      if [[ "${CAPTURED_ENV_PRESENT[$k]:-0}" -eq 1 ]]; then
        export "$k=${CAPTURED_ENV_MAP[$k]}"
      else
        unset "$k"
      fi
    done
    if [[ -n "$setsid_bin" && -x "$setsid_bin" ]]; then
      exec "$setsid_bin" "${launch_args[@]}"
    fi
    exec "${launch_args[@]}"
  ) >> "$log_file" 2>&1 </dev/null 8>&- &
  local child_pid=$!

  local artelctl_bin="$BIN_DIR/artelctl"
  local status_args=(status --json)
  if [[ "$POST_RESTART_CLEAR_ENDPOINT" -eq 0 && -n "$ARTEL_ENDPOINT_ARG" ]]; then
    status_args+=(--endpoint "$ARTEL_ENDPOINT_ARG")
  fi
  local tries=0
  while [[ "$tries" -lt 100 ]]; do
    if ! pid_is_alive "$child_pid"; then
      wait "$child_pid" 2>/dev/null || true
      return 1
    fi
    if run_artelctl_probe "$POST_RESTART_CLEAR_ENDPOINT" "$artelctl_bin" "${status_args[@]}" >/dev/null 2>&1 \
      && pid_owns_active_owner_lock "$child_pid"; then
      RESTARTED_CHILD_PID="$child_pid"
      return 0
    fi
    tries=$((tries + 1))
    sleep 0.1
  done
  # Timed out while still alive: stop and reap before returning failure so no orphan holds locks.
  force_stop_child_pid "$child_pid"
  return 1
}

semver_at_least() {
  local ver="${1#v}" min="${2#v}"
  local core_v="${ver%%-*}" core_m="${min%%-*}"
  local v1=0 v2=0 v3=0 m1=0 m2=0 m3=0
  IFS='.' read -r v1 v2 v3 <<< "$core_v"
  IFS='.' read -r m1 m2 m3 <<< "$core_m"
  [[ "$v1" =~ ^[0-9]+$ && "$v2" =~ ^[0-9]+$ && "$v3" =~ ^[0-9]+$ ]] || return 1
  if (( 10#$v1 != 10#$m1 )); then (( 10#$v1 > 10#$m1 )); return $?; fi
  if (( 10#$v2 != 10#$m2 )); then (( 10#$v2 > 10#$m2 )); return $?; fi
  (( 10#$v3 >= 10#$m3 ))
}

acquire_owner_lock_for_stopped_publish() {
  if ! command -v flock >/dev/null 2>&1; then
    die_err 3 "missing_flock" \
      "flock is required to fence stopped-daemon binary publication safely" \
      "install util-linux (flock) and retry"
  fi
  require_safe_user_dir "$OWNER_DIR" "owner lock directory" 0700
  local owner_perm
  owner_perm="$(stat -c '%a' "$OWNER_DIR" 2>/dev/null || printf '777')"
  if [[ "$owner_perm" != "700" ]]; then
    die_err 1 "unsafe_path" "owner lock directory must have private mode 700 (got $owner_perm): $OWNER_DIR" "chmod 700 $OWNER_DIR"
  fi
  local owner_lock="${OWNER_DIR}/owner.lock"
  if [[ -e "$owner_lock" || -L "$owner_lock" ]]; then
    require_safe_existing_file "$owner_lock" "owner lock file" 0
    local nlink
    nlink="$(stat -c '%h' "$owner_lock" 2>/dev/null || printf '0')"
    if [[ "$nlink" != "1" ]]; then
      die_err 1 "unsafe_path" "refusing hardlinked owner.lock: $owner_lock" ""
    fi
  fi
  local old_umask
  old_umask="$(umask)"
  umask 077
  if ! exec 7>>"$owner_lock" 2>/dev/null; then
    umask "$old_umask"
    die_err 1 "filesystem_error" "failed to open owner.lock for stopped publication fencing: $owner_lock" ""
  fi
  umask "$old_umask"
  OWNER_PUBLISH_FD_OPEN=1
  local fd_target
  fd_target="$(readlink "/proc/$$/fd/7" 2>/dev/null || true)"
  if [[ "$fd_target" != "$owner_lock" || -L "$owner_lock" || ! -f "$owner_lock" ]]; then
    release_owner_lock_for_stopped_publish
    die_err 1 "unsafe_path" "owner.lock changed unsafely during open: $owner_lock" ""
  fi
  if ! flock -n 7; then
    release_owner_lock_for_stopped_publish
    die_err 3 "daemon_running" \
      "local arteld started while staging binaries; refusing to publish underneath a running daemon" \
      "stop arteld manually and re-run, or re-run with --restart --yes after explicit owner confirmation"
  fi
  probe_daemon_status
  if [[ "$DAEMON_STATE" != "stopped" ]]; then
    release_owner_lock_for_stopped_publish
    die_err 3 "daemon_running" \
      "local arteld is now running${DAEMON_PID:+ (pid $DAEMON_PID)}; refusing to publish underneath a running daemon" \
      "stop arteld manually and re-run, or re-run with --restart --yes after explicit owner confirmation"
  fi
}

release_owner_lock_for_stopped_publish() {
  if [[ "$OWNER_PUBLISH_FD_OPEN" -eq 1 ]]; then
    exec 7>&- 2>/dev/null || true
    OWNER_PUBLISH_FD_OPEN=0
  fi
}

canonicalize_bin_dir() {
  local resolved=""
  if ! resolved="$(cd "$BIN_DIR" 2>/dev/null && pwd -P)" || [[ -z "$resolved" ]]; then
    die_err 1 "filesystem_error" "cannot enter or resolve bin-dir: $BIN_DIR" "check execute/search permissions on $BIN_DIR"
  fi
  BIN_DIR="$resolved"
}

acquire_install_lock() {
  require_safe_user_dir "$INSTALL_LOCK_ROOT" "install lock directory" 0700
  local canonical_bin key_hash
  if ! canonical_bin="$(cd "$BIN_DIR" 2>/dev/null && pwd -P)" || [[ -z "$canonical_bin" ]]; then
    die_err 1 "filesystem_error" "cannot enter or resolve bin-dir: $BIN_DIR" "check execute/search permissions on $BIN_DIR"
  fi
  key_hash="$(printf '%s' "$canonical_bin" | sha256sum | cut -d' ' -f1)"
  if command -v flock >/dev/null 2>&1; then
    local lock_file="$INSTALL_LOCK_ROOT/bin-${key_hash}.lock"
    if [[ -L "$lock_file" ]]; then
      die_err 1 "unsafe_path" "refusing symlinked install lock file: $lock_file" ""
    fi
    if ! (umask 077 && : >> "$lock_file") 2>/dev/null; then
      die_err 1 "filesystem_error" "failed to open install lock file: $lock_file" ""
    fi
    chmod 0600 "$lock_file" 2>/dev/null || true
    exec 8>"$lock_file"
    LOCK_FD_OPEN=1
    if ! flock -n 8; then
      exec 8>&-
      LOCK_FD_OPEN=0
      die_err 3 "install_locked" "another install.sh operation is already modifying $canonical_bin" "wait for it to finish and retry"
    fi
  else
    local fb_dir="$INSTALL_LOCK_ROOT/bin-${key_hash}.lockdir"
    if ! (umask 077 && mkdir "$fb_dir" 2>/dev/null); then
      die_err 3 "install_locked" "another install.sh operation is already modifying $canonical_bin" "wait for it to finish and retry"
    fi
    FALLBACK_LOCK_DIR="$fb_dir"
  fi
}

backup_existing_binaries() {
  local old_ver="$1"
  BACKUP_DIR_RESULT=""
  require_safe_user_dir "$BACKUP_BASE" "backup root" 0700
  local existing=() b
  for b in "${BINARIES[@]}"; do
    if [[ -e "$BIN_DIR/$b" ]]; then
      require_safe_existing_file "$BIN_DIR/$b" "existing binary $b" 0
      existing+=("$b")
    fi
  done
  if [[ "${#existing[@]}" -eq 0 ]]; then
    return 0
  fi

  local ts label tmp_bdir final_bdir
  ts="$(date -u +%Y%m%dT%H%M%SZ)"
  label="${old_ver:-unknown}"
  label="${label//[^0-9A-Za-z._-]/_}"
  tmp_bdir="$BACKUP_BASE/.tmp-${ts}-${label}-$$"
  final_bdir="$BACKUP_BASE/${ts}-${label}-$$"
  if ! (umask 077 && mkdir "$tmp_bdir"); then
    die_err 1 "backup_failed" "failed to create backup directory in $BACKUP_BASE" ""
  fi
  for b in "${existing[@]}"; do
    if ! cp -p "$BIN_DIR/$b" "$tmp_bdir/$b" || [[ ! -f "$tmp_bdir/$b" ]] || ! cmp -s "$BIN_DIR/$b" "$tmp_bdir/$b"; then
      rm -rf "$tmp_bdir"
      die_err 1 "backup_failed" "failed to back up $BIN_DIR/$b into $BACKUP_BASE" "check disk space and permissions"
    fi
  done
  if ! (umask 077 && cat > "$tmp_bdir/metadata.txt" <<EOF
created_at=$ts
version=${old_ver:-unknown}
bin_dir=$BIN_DIR
EOF
  ); then
    rm -rf "$tmp_bdir"
    die_err 1 "backup_failed" "failed to write backup metadata in $BACKUP_BASE" ""
  fi
  chmod 0600 "$tmp_bdir/metadata.txt"
  if ! mv "$tmp_bdir" "$final_bdir"; then
    rm -rf "$tmp_bdir"
    die_err 1 "backup_failed" "failed to finalize backup directory $final_bdir" ""
  fi
  BACKUP_DIR_RESULT="$final_bdir"
}

# Run a stopped-DB operation while exclusively holding both owner.lock and data-dir/daemon.lock
# (if flock is available) so a racing manually started arteld cannot share or corrupt SQLite files.
run_under_daemon_lifetime_locks() {
  local data_dir="$1"
  shift
  local owner_lock="${OWNER_DIR}/owner.lock"
  local data_lock="${data_dir}/daemon.lock"
  if ! command -v flock >/dev/null 2>&1; then
    return 1
  fi
  [[ -d "$OWNER_DIR" && ! -L "$OWNER_DIR" && "$(stat -c '%u:%a' "$OWNER_DIR" 2>/dev/null || true)" == "$(id -u):700" ]] || return 1
  [[ -d "$data_dir" && ! -L "$data_dir" && "$(stat -c '%u' "$data_dir" 2>/dev/null || true)" == "$(id -u)" ]] || return 1
  local lf
  for lf in "$owner_lock" "$data_lock"; do
    if [[ -e "$lf" || -L "$lf" ]]; then
      [[ -f "$lf" && ! -L "$lf" && "$(stat -c '%u:%h' "$lf" 2>/dev/null || true)" == "$(id -u):1" ]] || return 1
    fi
  done
  (
    set -euo pipefail
    umask 077
    exec 9>>"$owner_lock"
    flock -n 9 || exit 1
    exec 10>>"$data_lock"
    flock -n 10 || exit 1
    "$@"
  ) 2>/dev/null
}

backup_stopped_database_locked() {
  local bdir="$1"
  local data_dir="$2"
  [[ -n "$bdir" && -d "$bdir" && -n "$data_dir" ]] || return 1
  local db_file="$data_dir/artel.sqlite"
  if [[ -L "$db_file" || ! -f "$db_file" ]]; then
    return 1
  fi
  local db_bdir="$bdir/db"
  if ! (umask 077 && mkdir -p "$db_bdir") 2>/dev/null; then
    return 1
  fi
  local suffix f owner_uid perm
  for suffix in "" "-wal" "-shm"; do
    f="${db_file}${suffix}"
    if [[ -e "$f" ]]; then
      if [[ -L "$f" || ! -f "$f" ]]; then
        return 1
      fi
      owner_uid="$(stat -c '%u' "$f" 2>/dev/null || printf '')"
      perm="$(stat -c '%a' "$f" 2>/dev/null || printf '777')"
      if [[ "$owner_uid" != "$(id -u)" ]] || is_group_or_world_writable "$perm"; then
        return 1
      fi
      if ! (umask 077 && cp -p "$f" "$db_bdir/artel.sqlite${suffix}") 2>/dev/null || ! cmp -s "$f" "$db_bdir/artel.sqlite${suffix}"; then
        return 1
      fi
      chmod 0600 "$db_bdir/artel.sqlite${suffix}" 2>/dev/null || true
    fi
  done
  return 0
}

backup_stopped_database() {
  local bdir="$1"
  local data_dir="$2"
  run_under_daemon_lifetime_locks "$data_dir" backup_stopped_database_locked "$bdir" "$data_dir"
}

restore_stopped_database_locked() {
  local bdir="$1"
  local data_dir="$2"
  local db_bdir="$bdir/db"
  [[ -d "$db_bdir" && -f "$db_bdir/artel.sqlite" && -n "$data_dir" ]] || return 1
  local db_file="$data_dir/artel.sqlite"
  local suffix tmp_db
  for suffix in "" "-wal" "-shm"; do
    if [[ -f "$db_bdir/artel.sqlite${suffix}" && ! -L "$db_bdir/artel.sqlite${suffix}" ]]; then
      tmp_db="$data_dir/.artel.sqlite${suffix}.restore.$$"
      if ! (umask 077 && cp -p "$db_bdir/artel.sqlite${suffix}" "$tmp_db") 2>/dev/null || ! mv -f "$tmp_db" "${db_file}${suffix}" 2>/dev/null; then
        rm -f "$tmp_db" 2>/dev/null || true
        return 1
      fi
    else
      rm -f "${db_file}${suffix}" 2>/dev/null || true
    fi
  done
  return 0
}

restore_stopped_database() {
  local bdir="$1"
  local data_dir="$2"
  run_under_daemon_lifetime_locks "$data_dir" restore_stopped_database_locked "$bdir" "$data_dir"
}

# Two-phase binary install/restore:
# Phase 1: stage ALL 4 temp files inside BIN_DIR BEFORE stopping arteld (fails cleanly if BIN_DIR is unwritable).
stage_binaries_into_bin_dir() {
  local src_dir="$1"
  local b tmp_dest
  STAGED_BIN_TEMPS=()
  for b in "${BINARIES[@]}"; do
    if [[ ! -f "$src_dir/$b" || -L "$src_dir/$b" ]]; then
      for tmp_dest in "${STAGED_BIN_TEMPS[@]}"; do rm -f "$tmp_dest" 2>/dev/null || true; done
      STAGED_BIN_TEMPS=()
      return 1
    fi
    tmp_dest="$BIN_DIR/.${b}.swap.$$"
    if ! install -m 0755 "$src_dir/$b" "$tmp_dest" 2>/dev/null; then
      for tmp_dest in "${STAGED_BIN_TEMPS[@]}"; do rm -f "$tmp_dest" 2>/dev/null || true; done
      rm -f "$BIN_DIR/.${b}.swap.$$" 2>/dev/null || true
      STAGED_BIN_TEMPS=()
      return 1
    fi
    STAGED_BIN_TEMPS+=("$tmp_dest")
  done
  return 0
}

# Phase 2: atomically rename the 4 already-staged temp files onto live binaries.
commit_staged_binaries() {
  local idx=0 b tmp_dest rem
  if [[ "${#STAGED_BIN_TEMPS[@]}" -ne "${#BINARIES[@]}" ]]; then
    return 1
  fi
  for b in "${BINARIES[@]}"; do
    tmp_dest="${STAGED_BIN_TEMPS[$idx]}"
    if ! mv -f "$tmp_dest" "$BIN_DIR/$b" 2>/dev/null; then
      for ((rem = idx; rem < ${#STAGED_BIN_TEMPS[@]}; rem++)); do
        rm -f "${STAGED_BIN_TEMPS[$rem]}" 2>/dev/null || true
      done
      STAGED_BIN_TEMPS=()
      return 1
    fi
    idx=$((idx + 1))
  done
  STAGED_BIN_TEMPS=()
  return 0
}

swap_binaries_from_dir() {
  local src_dir="$1"
  stage_binaries_into_bin_dir "$src_dir" && commit_staged_binaries
}

verify_installed_binaries_version() {
  local expected="$1"
  local b actual
  for b in "${BINARIES[@]}"; do
    actual="$(read_binary_version "$BIN_DIR/$b" "$b")"
    if [[ -z "$actual" || "$actual" != "$expected" ]]; then
      return 1
    fi
  done
  return 0
}

find_latest_backup() {
  if [[ ! -d "$BACKUP_BASE" || -L "$BACKUP_BASE" ]]; then
    printf ''
    return 0
  fi
  local target_bin_canonical=""
  if [[ -d "$BIN_DIR" && ! -L "$BIN_DIR" ]]; then
    target_bin_canonical="$(cd "$BIN_DIR" 2>/dev/null && pwd -P || true)"
  fi
  if [[ -z "$target_bin_canonical" ]]; then
    target_bin_canonical="$(clean_lexical_path "$BIN_DIR")"
  fi
  local d meta rec_bin b complete latest=""
  while IFS= read -r d; do
    [[ -n "$d" ]] || continue
    [[ "$d" == .* || "$d" == "skills" || "$d" == "locks" ]] && continue
    meta="$BACKUP_BASE/$d/metadata.txt"
    [[ -f "$meta" && ! -L "$meta" ]] || continue
    rec_bin="$(sed -n 's/^bin_dir=//p' "$meta" 2>/dev/null | head -n 1)"
    rec_bin="$(clean_lexical_path "$rec_bin")"
    [[ "$rec_bin" == "$target_bin_canonical" ]] || continue
    complete=1
    for b in "${BINARIES[@]}"; do
      if [[ ! -f "$BACKUP_BASE/$d/$b" || -L "$BACKUP_BASE/$d/$b" ]]; then
        complete=0
        break
      fi
    done
    if [[ "$complete" -eq 1 ]]; then
      latest="$BACKUP_BASE/$d"
    fi
  done < <(find "$BACKUP_BASE" -mindepth 1 -maxdepth 1 -type d -printf '%f\n' 2>/dev/null | sort || true)
  printf '%s' "$latest"
}

stage_from_source() {
  local src_dir="$1"
  local out_dir="$2"
  if [[ ! -f "$src_dir/go.mod" || ! -d "$src_dir/cmd/arteld" ]]; then
    die_err 1 "invalid_source" "not an Artel Go checkout: $src_dir" ""
  fi
  if ! command -v go >/dev/null 2>&1; then
    die_err 1 "missing_go" "go toolchain not found for --from-source build" ""
  fi
  local build_err="$TMP_WORK/go-build.err"
  if ! (
    cd "$src_dir"
    CGO_ENABLED=0 go build -trimpath -o "$out_dir/" \
      ./cmd/artel ./cmd/arteld ./cmd/artelctl ./cmd/arteltui
  ) >"$build_err" 2>&1; then
    local snippet
    snippet="$(tail -n 5 "$build_err" 2>/dev/null | tr '\n' ' ')"
    die_err 1 "build_failed" "go build from source failed: ${snippet:-see Go toolchain output}" "verify Go 1.27.5+ and run 'make build' in $src_dir"
  fi
}

verify_tarball_and_extract() {
  local tarball="$1"
  local sums_file="$2"
  local extract_dir="$3"
  tarball="$(normalize_path "$tarball")"
  sums_file="$(normalize_path "$sums_file")"
  local expected_name
  expected_name="$(basename "$tarball")"

  if [[ ! -f "$tarball" || -L "$tarball" ]]; then
    die_err 1 "missing_tarball" "release archive not found or unsafe: $tarball" ""
  fi
  if [[ ! -f "$sums_file" || -L "$sums_file" ]]; then
    die_err 1 "missing_sha256sums" "SHA256SUMS file not found or unsafe: $sums_file" "provide --sha256sums PATH alongside --from-tarball"
  fi
  local sums_content=""
  if [[ ! -r "$sums_file" ]] || ! sums_content="$(cat "$sums_file" 2>/dev/null)"; then
    die_err 1 "filesystem_error" "SHA256SUMS file is not readable: $sums_file" "check file read permissions on $sums_file"
  fi
  local matched_hash="" line hash fname
  while IFS= read -r line || [[ -n "$line" ]]; do
    line="${line%$'\r'}"
    [[ -z "$line" || "$line" == \#* ]] && continue
    hash="${line%%[[:space:]]*}"
    fname="${line#"$hash"}"
    fname="${fname#"${fname%%[![:space:]]*}"}"
    fname="${fname#\*}"
    fname="${fname#./}"
    if [[ "$fname" == "$expected_name" && "$hash" =~ ^[0-9a-fA-F]{64}$ ]]; then
      matched_hash="$hash"
      break
    fi
  done <<< "$sums_content"
  if [[ -z "$matched_hash" ]]; then
    die_err 1 "checksum_missing_entry" "SHA256SUMS does not list archive $expected_name" ""
  fi

  # Copy once into a private 0700 directory, then verify checksum, inspect entries, and extract
  # strictly from that same private copy (eliminating TOCTOU on --from-tarball).
  local check_dir="$TMP_WORK/verify-sum"
  if ! (umask 077 && mkdir "$check_dir") 2>/dev/null; then
    die_err 1 "filesystem_error" "failed to create verification directory under $TMP_WORK" ""
  fi
  local verified_copy="$check_dir/$expected_name"
  if ! cp "$tarball" "$verified_copy" 2>/dev/null; then
    die_err 1 "filesystem_error" "failed to copy release archive $tarball for verification" "check file read permissions and free space in TMPDIR"
  fi
  if ! printf '%s  %s\n' "$matched_hash" "$expected_name" > "$check_dir/SHA256SUMS.single" 2>/dev/null; then
    die_err 1 "filesystem_error" "failed to write checksum verification manifest under $TMP_WORK" "check free space in TMPDIR"
  fi
  if ! (cd "$check_dir" && sha256sum -c SHA256SUMS.single >/dev/null 2>&1); then
    die_err 1 "checksum_mismatch" "SHA256SUMS verification FAILED for $expected_name; aborting before extraction" ""
  fi

  local tar_verbose tar_names tline tmode entry
  if ! tar_verbose="$(tar -tvzf "$verified_copy" 2>/dev/null)" || [[ -z "$tar_verbose" ]]; then
    die_err 1 "unsafe_tarball" "failed to inspect release archive (corrupt or empty): $expected_name" ""
  fi
  while IFS= read -r tline; do
    tmode="${tline%% *}"
    case "$tmode" in
      -*|d*) ;;
      *) die_err 1 "unsafe_tarball" "refusing archive with non-regular entry ($tmode)" "" ;;
    esac
  done <<< "$tar_verbose"
  if ! tar_names="$(tar -tzf "$verified_copy" 2>/dev/null)" || [[ -z "$tar_names" ]]; then
    die_err 1 "unsafe_tarball" "failed to list release archive entries: $expected_name" ""
  fi
  while IFS= read -r entry; do
    if [[ "$entry" == /* || "$entry" == ".." || "$entry" == ../* || "$entry" == */.. || "$entry" == */../* ]]; then
      die_err 1 "unsafe_tarball" "refusing archive with unsafe path entry: $entry" ""
    fi
  done <<< "$tar_names"

  if ! (umask 077 && mkdir "$extract_dir") 2>/dev/null; then
    die_err 1 "filesystem_error" "failed to create extract directory under $TMP_WORK" ""
  fi
  if ! tar --no-same-owner --no-same-permissions -xzf "$verified_copy" -C "$extract_dir" 2>/dev/null; then
    die_err 1 "extract_failed" "failed to extract verified archive $expected_name into $extract_dir" "check free space in TMPDIR"
  fi
}

locate_staged_binaries() {
  local extract_dir="$1"
  local stage_out="$2"
  local b found_path cand
  if ! (umask 077 && mkdir "$stage_out") 2>/dev/null; then
    die_err 1 "filesystem_error" "failed to create staging directory under $TMP_WORK" ""
  fi
  for b in "${BINARIES[@]}"; do
    found_path=""
    if [[ -f "$extract_dir/$b" && ! -L "$extract_dir/$b" ]]; then
      found_path="$extract_dir/$b"
    else
      for cand in "$extract_dir"/*/"$b"; do
        if [[ -f "$cand" && ! -L "$cand" ]]; then
          found_path="$cand"
          break
        fi
      done
    fi
    if [[ -z "$found_path" ]]; then
      die_err 1 "incomplete_archive" "expected binary '$b' missing or unsafe in archive" ""
    fi
    if ! install -m 0755 "$found_path" "$stage_out/$b" 2>/dev/null; then
      die_err 1 "filesystem_error" "failed to stage binary '$b' into $stage_out" "check free space in TMPDIR"
    fi
  done
}

verify_staged_binaries() {
  local stage_dir="$1"
  local expected_ver="$2"
  local b actual inferred=""
  for b in "${BINARIES[@]}"; do
    require_safe_existing_file "$stage_dir/$b" "staged binary $b" 0
    actual="$(read_binary_version "$stage_dir/$b" "$b")"
    if [[ -z "$actual" ]]; then
      die_err 1 "verify_failed" "staged binary failed --version check: $b" ""
    fi
    if [[ -n "$expected_ver" && "$actual" != "$expected_ver" ]]; then
      die_err 1 "version_mismatch" "staged $b reported '$actual', expected '$expected_ver'" ""
    fi
    if [[ -z "$inferred" ]]; then
      inferred="$actual"
    elif [[ "$actual" != "$inferred" ]]; then
      die_err 1 "version_mismatch" "inconsistent binary versions in bundle ($b=$actual vs $inferred)" ""
    fi
  done
  VERIFIED_VERSION="$inferred"
}

# Validate target skill directory, existing SKILL.md, and resolve/validate SKILL.md source
# BEFORE any binary swap or daemon stop.
prepare_skill_install() {
  local target_dir src_file
  target_dir="$(normalize_path "$1")"
  src_file="$2"
  PREPARED_SKILL_DIR=""
  PREPARED_SKILL_DEST=""
  PREPARED_SKILL_SRC=""
  INSTALLED_SKILL_PATH=""
  INSTALLED_SKILL_BACKUP=""
  INSTALLED_SKILL_CHANGED=0

  require_safe_user_dir "$target_dir" "skill directory"
  if [[ ! -w "$target_dir" ]]; then
    die_err 1 "skill_install_failed" "skill directory is not writable: $target_dir" "check directory write permissions on $target_dir"
  fi
  local dest="$target_dir/SKILL.md"
  if [[ -L "$dest" ]]; then
    die_err 1 "unsafe_path" "refusing to overwrite symlinked skill file: $dest" ""
  fi
  if [[ -e "$dest" ]]; then
    require_safe_existing_file "$dest" "existing skill file" 0
  fi

  local resolved_src=""
  if [[ -n "$src_file" ]]; then
    src_file="$(normalize_path "$src_file")"
    if [[ ! -e "$src_file" && ! -L "$src_file" ]]; then
      die_err 1 "missing_skill_source" "skill source file not found: $src_file" ""
    fi
    require_safe_existing_file "$src_file" "skill source file" 0
    resolved_src="$src_file"
  elif [[ -n "$FROM_SOURCE" && -e "$FROM_SOURCE/skills/artel/SKILL.md" ]]; then
    require_safe_existing_file "$FROM_SOURCE/skills/artel/SKILL.md" "checkout skill file" 0
    resolved_src="$FROM_SOURCE/skills/artel/SKILL.md"
  else
    local script_path="${BASH_SOURCE[0]:-}"
    if [[ -n "$script_path" && -f "$script_path" && -z "$BASE_URL" ]]; then
      local script_dir
      script_dir="$(cd "$(dirname "$script_path")" && pwd)"
      if [[ -e "$script_dir/skills/artel/SKILL.md" ]]; then
        require_safe_existing_file "$script_dir/skills/artel/SKILL.md" "adjacent skill file" 0
        resolved_src="$script_dir/skills/artel/SKILL.md"
      fi
    fi
    if [[ -z "$resolved_src" ]]; then
      local dl_url dl_file="$TMP_WORK/SKILL.md"
      if [[ -n "$BASE_URL" ]]; then
        dl_url="${BASE_URL%/}/SKILL.md"
      else
        # Always fetch refreshed install.sh-compatible skill from main when installing alongside older release tags.
        dl_url="https://raw.githubusercontent.com/${REPO}/main/skills/artel/SKILL.md"
      fi
      validate_download_url "$dl_url"
      require_downloader
      if ! http_get "$dl_url" "$dl_file"; then
        die_err 1 "skill_download_failed" "failed to download SKILL.md from $dl_url" "pass --skill-source /path/to/skills/artel/SKILL.md"
      fi
      resolved_src="$dl_file"
    fi
  fi

  if ! grep -q '^name: artel$' "$resolved_src" 2>/dev/null; then
    die_err 1 "invalid_skill" "downloaded or provided SKILL.md is missing 'name: artel' front matter" ""
  fi

  # If an existing SKILL.md will be replaced, validate backup roots & writability BEFORE any mutations.
  if [[ -f "$dest" ]] && ! cmp -s "$resolved_src" "$dest"; then
    require_safe_user_dir "$BACKUP_BASE" "backup root" 0700
    require_safe_user_dir "$BACKUP_BASE/skills" "skill backup root" 0700
    if [[ ! -w "$BACKUP_BASE/skills" ]]; then
      die_err 1 "skill_install_failed" "skill backup directory is not writable: $BACKUP_BASE/skills" "check directory permissions on $BACKUP_BASE/skills"
    fi
  fi

  PREPARED_SKILL_DIR="$target_dir"
  PREPARED_SKILL_DEST="$dest"
  PREPARED_SKILL_SRC="$resolved_src"
}

commit_skill_install() {
  local ctx_note="${1:-}"
  local target_dir="$PREPARED_SKILL_DIR"
  local dest="$PREPARED_SKILL_DEST"
  local resolved_src="$PREPARED_SKILL_SRC"

  if [[ -f "$dest" ]] && cmp -s "$resolved_src" "$dest"; then
    INSTALLED_SKILL_PATH="$dest"
    INSTALLED_SKILL_BACKUP=""
    INSTALLED_SKILL_CHANGED=0
    return 0
  fi

  local skill_backup=""
  if [[ -f "$dest" ]]; then
    if [[ -L "$BACKUP_BASE" || -L "$BACKUP_BASE/skills" || ! -d "$BACKUP_BASE/skills" ]]; then
      die_err 1 "skill_install_failed" "skill backup directory is missing or unsafe: $BACKUP_BASE/skills${ctx_note:+ ($ctx_note)}" ""
    fi
    local skill_bdir="$BACKUP_BASE/skills/$(date -u +%Y%m%dT%H%M%SZ)-$$"
    if ! (umask 077 && mkdir "$skill_bdir") 2>/dev/null; then
      die_err 1 "skill_install_failed" "failed to create skill backup directory: $skill_bdir${ctx_note:+ ($ctx_note)}" ""
    fi
    skill_backup="$skill_bdir/SKILL.md"
    if ! (umask 077 && cp -p "$dest" "$skill_backup") 2>/dev/null; then
      rm -rf "$skill_bdir" 2>/dev/null || true
      die_err 1 "skill_install_failed" "failed to back up existing SKILL.md into $skill_bdir${ctx_note:+ ($ctx_note)}" ""
    fi
    chmod 0600 "$skill_backup" 2>/dev/null || true
  fi
  local tmp_skill="$target_dir/.SKILL.md.new.$$"
  if ! install -m 0644 "$resolved_src" "$tmp_skill" 2>/dev/null; then
    rm -f "$tmp_skill" 2>/dev/null || true
    die_err 1 "skill_install_failed" "failed to stage SKILL.md inside $target_dir${ctx_note:+ ($ctx_note)}" "check directory write permissions on $target_dir"
  fi
  if ! mv -f "$tmp_skill" "$dest" 2>/dev/null; then
    rm -f "$tmp_skill" 2>/dev/null || true
    die_err 1 "skill_install_failed" "failed to publish $dest${ctx_note:+ ($ctx_note)}" "check directory write permissions on $target_dir"
  fi
  INSTALLED_SKILL_PATH="$dest"
  INSTALLED_SKILL_BACKUP="$skill_backup"
  INSTALLED_SKILL_CHANGED=1
}

install_skill_to_dir() {
  prepare_skill_install "$1" "$2"
  commit_skill_install "${3:-}"
}

# Recover non-daemon BIN_DIR state per file: restore any binary that existed before this run
# from backup_dir, and remove any binary newly introduced by this failed run.
rollback_non_daemon_binaries() {
  local backup_dir="$1"
  local b tmp_dest ok=1
  for b in "${BINARIES[@]}"; do
    if [[ -n "$backup_dir" && -f "$backup_dir/$b" && ! -L "$backup_dir/$b" ]]; then
      tmp_dest="$BIN_DIR/.${b}.recover.$$"
      if install -m 0755 "$backup_dir/$b" "$tmp_dest" 2>/dev/null \
        && mv -f "$tmp_dest" "$BIN_DIR/$b" 2>/dev/null \
        && cmp -s "$backup_dir/$b" "$BIN_DIR/$b"; then
        :
      else
        rm -f "$tmp_dest" 2>/dev/null || true
        ok=0
      fi
    else
      rm -f "$BIN_DIR/$b" 2>/dev/null || true
      if [[ -e "$BIN_DIR/$b" || -L "$BIN_DIR/$b" ]]; then
        ok=0
      fi
    fi
  done
  [[ "$ok" -eq 1 ]]
}

recover_previous_daemon_installation() {
  local backup_dir="$1"
  local expected_old_ver="$2"
  local data_dir="$3"
  local expected_instance_id="$4"
  local token_override="$5"
  local restore_db="$6" # 1=restore stopped DB snapshot, 0=keep current DB

  if [[ -z "$backup_dir" || ! -d "$backup_dir" ]]; then
    return 1
  fi
  if ! swap_binaries_from_dir "$backup_dir"; then
    return 1
  fi
  if [[ -n "$expected_old_ver" ]] && ! verify_installed_binaries_version "$expected_old_ver"; then
    return 1
  fi
  if [[ "$restore_db" -eq 1 && -n "$data_dir" ]]; then
    if ! restore_stopped_database "$backup_dir" "$data_dir"; then
      return 1
    fi
  fi
  if ! start_restarted_arteld "$BIN_DIR/arteld" 0; then
    return 1
  fi
  probe_daemon_status "$token_override" "$POST_RESTART_CLEAR_ENDPOINT"
  if [[ "$DAEMON_STATUS_OK" -ne 1 || -z "$DAEMON_INSTANCE_ID" || "$DAEMON_INSTANCE_ID" != "$expected_instance_id" ]]; then
    force_stop_child_pid "${RESTARTED_CHILD_PID:-}"
    return 1
  fi
  return 0
}

cmd_status() {
  detect_platform_vars
  local os="$PLAT_OS" arch="$PLAT_ARCH"

  probe_daemon_status
  local in_path=0
  case ":$PATH:" in
    *":$BIN_DIR:"*) in_path=1 ;;
  esac

  local latest_tag=""
  if [[ "$CHECK_LATEST" -eq 1 ]]; then
    if resolve_latest_tag_into 0; then
      latest_tag="$NORMALIZED_TAG"
    fi
  fi

  local latest_backup
  latest_backup="$(find_latest_backup)"

  local v_artel v_arteld v_artelctl v_arteltui
  v_artel="$(read_binary_version "$BIN_DIR/artel" "artel")"
  v_arteld="$(read_binary_version "$BIN_DIR/arteld" "arteld")"
  v_artelctl="$(read_binary_version "$BIN_DIR/artelctl" "artelctl")"
  v_arteltui="$(read_binary_version "$BIN_DIR/arteltui" "arteltui")"

  local skill_present="false"
  if [[ -n "$SKILL_DIR" && -f "$SKILL_DIR/SKILL.md" && ! -L "$SKILL_DIR/SKILL.md" ]]; then
    skill_present="true"
  fi

  if [[ "$JSON_MODE" -eq 1 ]]; then
    printf '{"ok":true,"command":"status","script_version":%s,"platform":{"os":%s,"arch":%s},"bin_dir":%s,"bin_dir_in_path":%s,"installed":{"artel":%s,"arteld":%s,"artelctl":%s,"arteltui":%s},"daemon":{"state":%s,"pid":%s,"instance_id":%s},"latest_release":%s,"latest_backup":%s,"skill_dir":%s,"skill_present":%s}\n' \
      "$(json_str "$SCRIPT_VERSION")" \
      "$(json_str "$os")" \
      "$(json_str "$arch")" \
      "$(json_str "$BIN_DIR")" \
      "$([[ "$in_path" -eq 1 ]] && printf 'true' || printf 'false')" \
      "$(json_str_or_null "$v_artel")" \
      "$(json_str_or_null "$v_arteld")" \
      "$(json_str_or_null "$v_artelctl")" \
      "$(json_str_or_null "$v_arteltui")" \
      "$(json_str "$DAEMON_STATE")" \
      "$(json_str_or_null "$DAEMON_PID")" \
      "$(json_str_or_null "$DAEMON_INSTANCE_ID")" \
      "$(json_str_or_null "$latest_tag")" \
      "$(json_str_or_null "$latest_backup")" \
      "$(json_str_or_null "$SKILL_DIR")" \
      "$skill_present"
  else
    printf 'Artel install status (%s/%s)\n' "$os" "$arch"
    printf '  bin_dir: %s (in PATH: %s)\n' "$BIN_DIR" "$([[ "$in_path" -eq 1 ]] && printf 'yes' || printf 'no')"
    printf '  artel:    %s\n' "${v_artel:-not installed}"
    printf '  arteld:   %s\n' "${v_arteld:-not installed}"
    printf '  artelctl: %s\n' "${v_artelctl:-not installed}"
    printf '  arteltui: %s\n' "${v_arteltui:-not installed}"
    printf '  arteld daemon: %s%s\n' "$DAEMON_STATE" "${DAEMON_PID:+ (pid $DAEMON_PID)}"
    if [[ -n "$latest_tag" ]]; then
      printf '  latest release: %s\n' "$latest_tag"
    fi
    if [[ -n "$latest_backup" ]]; then
      printf '  latest backup:  %s\n' "$latest_backup"
    fi
  fi
}

cmd_install_or_upgrade() {
  local mode="$1" # install | upgrade
  detect_platform_vars
  local os="$PLAT_OS" arch="$PLAT_ARCH"

  require_safe_user_dir "$BIN_DIR" "bin-dir"
  canonicalize_bin_dir
  acquire_install_lock
  check_target_files_safe "$BIN_DIR" "${BINARIES[@]}"

  if ! TMP_WORK="$(umask 077 && mktemp -d "${TMPDIR:-/tmp}/artel-install.XXXXXX" 2>/dev/null)"; then
    die_err 1 "filesystem_error" "failed to create private temporary directory under ${TMPDIR:-/tmp}" "check TMPDIR permissions and free space"
  fi

  local current_ver
  current_ver="$(read_binary_version "$BIN_DIR/artelctl" "artelctl")"

  # Resolve source & stage binaries BEFORE touching any running daemon or target binaries.
  local stage_dir="$TMP_WORK/stage"
  local target_tag="" expected_ver="" source_kind=""
  VERIFIED_VERSION=""

  if [[ -n "$FROM_SOURCE" ]]; then
    source_kind="source"
    if [[ -n "$VERSION" ]]; then
      normalize_tag_into "$VERSION"
      target_tag="$NORMALIZED_TAG"
      expected_ver="${target_tag#v}"
    fi
    if ! (umask 077 && mkdir "$stage_dir") 2>/dev/null; then
      die_err 1 "filesystem_error" "failed to create source stage directory" ""
    fi
    stage_from_source "$FROM_SOURCE" "$stage_dir"
    verify_staged_binaries "$stage_dir" "$expected_ver"
    target_tag="v${VERIFIED_VERSION}"
  elif [[ -n "$FROM_TARBALL" ]]; then
    source_kind="tarball"
    local sums="${SHA256SUMS_PATH:-$(dirname "$FROM_TARBALL")/SHA256SUMS}"
    if [[ -n "$VERSION" ]]; then
      normalize_tag_into "$VERSION"
      target_tag="$NORMALIZED_TAG"
      expected_ver="${target_tag#v}"
    fi
    verify_tarball_and_extract "$FROM_TARBALL" "$sums" "$TMP_WORK/extract"
    locate_staged_binaries "$TMP_WORK/extract" "$stage_dir"
    verify_staged_binaries "$stage_dir" "$expected_ver"
    target_tag="v${VERIFIED_VERSION}"
  else
    source_kind="release"
    if [[ -n "$VERSION" ]]; then
      normalize_tag_into "$VERSION"
      target_tag="$NORMALIZED_TAG"
    else
      if ! resolve_latest_tag_into 1; then
        die_err 1 "latest_lookup_failed" "failed to resolve latest GitHub release for $REPO" "pass --version vX.Y.Z or use --from-tarball / --from-source"
      fi
      target_tag="$NORMALIZED_TAG"
    fi
    expected_ver="${target_tag#v}"
    if [[ "$FORCE" -eq 0 && "$current_ver" == "$expected_ver" ]] && verify_installed_binaries_version "$expected_ver"; then
      INSTALLED_SKILL_PATH=""
      INSTALLED_SKILL_BACKUP=""
      INSTALLED_SKILL_CHANGED=0
      if [[ -n "$SKILL_DIR" ]]; then
        install_skill_to_dir "$SKILL_DIR" "$SKILL_SOURCE"
      fi
      local changed_json="false"
      local msg="already up to date"
      if [[ "$INSTALLED_SKILL_CHANGED" -eq 1 ]]; then
        changed_json="true"
        msg="binaries already up to date; updated SKILL.md"
      fi
      if [[ "$JSON_MODE" -eq 1 ]]; then
        printf '{"ok":true,"command":%s,"changed":%s,"version":%s,"bin_dir":%s,"skill_path":%s,"skill_backup":%s,"message":%s}\n' \
          "$(json_str "$mode")" "$changed_json" "$(json_str "$expected_ver")" "$(json_str "$BIN_DIR")" \
          "$(json_str_or_null "$INSTALLED_SKILL_PATH")" "$(json_str_or_null "$INSTALLED_SKILL_BACKUP")" "$(json_str "$msg")"
      else
        log_info "Artel $expected_ver is already installed in $BIN_DIR."
        [[ -n "$INSTALLED_SKILL_PATH" ]] && log_info "Skill path: $INSTALLED_SKILL_PATH"
      fi
      return 0
    fi

    local archive_name="artel-${expected_ver}-${os}-${arch}.tar.gz"
    local dl_base
    if [[ -n "$BASE_URL" ]]; then
      dl_base="${BASE_URL%/}/${target_tag}"
    else
      dl_base="https://github.com/${REPO}/releases/download/${target_tag}"
    fi
    validate_download_url "${dl_base}/SHA256SUMS"
    validate_download_url "${dl_base}/${archive_name}"
    require_downloader
    local dl_dir="$TMP_WORK/dl"
    if ! (umask 077 && mkdir "$dl_dir") 2>/dev/null; then
      die_err 1 "filesystem_error" "failed to create download directory" ""
    fi
    if ! http_get "${dl_base}/SHA256SUMS" "$dl_dir/SHA256SUMS"; then
      die_err 1 "download_failed" "failed to download ${dl_base}/SHA256SUMS" "verify tag $target_tag exists on $REPO"
    fi
    if ! http_get "${dl_base}/${archive_name}" "$dl_dir/${archive_name}"; then
      die_err 1 "download_failed" "failed to download ${dl_base}/${archive_name}" "verify release asset exists for ${os}-${arch}"
    fi
    verify_tarball_and_extract "$dl_dir/${archive_name}" "$dl_dir/SHA256SUMS" "$TMP_WORK/extract"
    locate_staged_binaries "$TMP_WORK/extract" "$stage_dir"
    verify_staged_binaries "$stage_dir" "$expected_ver"
  fi

  # Validate & resolve optional skill destination/source BEFORE touching daemon or binaries.
  if [[ -n "$SKILL_DIR" ]]; then
    prepare_skill_install "$SKILL_DIR" "$SKILL_SOURCE"
  fi

  # Check running local arteld before swapping binaries.
  probe_daemon_status
  local did_restart="false"
  local pre_instance_id="$DAEMON_INSTANCE_ID"
  local post_instance_id=""
  local was_running=0
  local daemon_data_dir=""
  local daemon_token_arg=""

  if [[ "$DAEMON_STATE" == "ambiguous" ]]; then
    die_err 3 "daemon_ambiguous" "multiple local arteld processes detected; refusing automated upgrade" "stop extra arteld processes manually and re-run"
  elif [[ "$DAEMON_STATE" == "running" ]]; then
    was_running=1
    if [[ "$DO_RESTART" -ne 1 ]]; then
      die_err 3 "daemon_running" \
        "local arteld is running${DAEMON_PID:+ (pid $DAEMON_PID)}; refusing to overwrite binaries underneath a running daemon" \
        "stop arteld manually and re-run, or re-run with --restart --yes after explicit owner confirmation"
    fi
    if ! command -v flock >/dev/null 2>&1; then
      die_err 3 "missing_flock" \
        "flock is required for safe automated --restart with daemon lock fencing" \
        "install util-linux (flock) or stop arteld manually and upgrade without --restart"
    fi
    if [[ "$DAEMON_LOCK_VERIFIED" -ne 1 || "$DAEMON_STATUS_OK" -ne 1 || -z "$DAEMON_PID" ]] || ! capture_daemon_invocation "$DAEMON_PID"; then
      die_err 3 "daemon_argv_unavailable" \
        "arteld was detected, but exclusive owner.lock ownership, live status, and process arguments could not all be verified safely" \
        "stop arteld manually and re-run without --restart"
    fi
    verify_restart_target_matches_bin_dir "$DAEMON_PID" "$current_ver"
    daemon_data_dir="$(resolve_daemon_data_dir)"
    daemon_token_arg="$(resolve_daemon_token_arg)"
    if daemon_uses_ephemeral_port; then
      POST_RESTART_CLEAR_ENDPOINT=1
    else
      POST_RESTART_CLEAR_ENDPOINT=0
    fi
    if [[ -z "$pre_instance_id" && -n "$daemon_token_arg" ]]; then
      probe_daemon_status "$daemon_token_arg" 0
      pre_instance_id="$DAEMON_INSTANCE_ID"
    fi
    if [[ -z "$pre_instance_id" ]]; then
      die_err 3 "instance_id_unavailable" \
        "unable to verify running arteld database instance_id before restart; refusing automated restart" \
        "pass --token-file PATH or stop arteld manually and upgrade without --restart"
    fi
    if [[ "$ASSUME_YES" -ne 1 ]]; then
      if [[ ! -t 0 || "$JSON_MODE" -eq 1 ]]; then
        die_err 3 "restart_confirmation_required" \
          "--restart requires explicit confirmation (--yes after owner approval, or interactive TTY prompt)" \
          "confirm with the human owner and pass --restart --yes"
      fi
      printf 'Stop running arteld (pid %s), install Artel %s, and restart it with preserved flags? [y/N] ' "$DAEMON_PID" "$VERIFIED_VERSION" >&2
      local ans=""
      read -r ans
      case "$ans" in
        y|Y|yes|YES) ;;
        *) die_err 3 "restart_declined" "owner declined arteld restart; no binaries changed" "" ;;
      esac
    fi
  fi

  backup_existing_binaries "$current_ver"
  local backup_dir="$BACKUP_DIR_RESULT"

  # Stage all 4 replacement files inside BIN_DIR BEFORE stopping arteld so unwritable/full BIN_DIR fails cleanly.
  if ! stage_binaries_into_bin_dir "$stage_dir"; then
    die_err 1 "install_stage_failed" "failed to stage replacement binaries inside $BIN_DIR; original binaries and daemon were not modified" "check write permissions and disk space on $BIN_DIR"
  fi

  if [[ "$was_running" -eq 1 ]]; then
    if ! pid_owns_active_owner_lock "$DAEMON_PID"; then
      die_err 3 "daemon_lock_changed" "arteld (pid $DAEMON_PID) no longer holds the exclusive owner.lock; aborting before SIGTERM" "re-run install.sh status and retry"
    fi
    if ! stop_local_arteld "$DAEMON_PID"; then
      die_err 1 "daemon_stop_failed" "arteld (pid $DAEMON_PID) did not exit within 15s after SIGTERM; binaries were not modified" "stop arteld manually and retry"
    fi
    if ! backup_stopped_database "$backup_dir" "$daemon_data_dir"; then
      if start_restarted_arteld "$BIN_DIR/arteld" 0; then
        probe_daemon_status "$daemon_token_arg" "$POST_RESTART_CLEAR_ENDPOINT"
        if [[ "$DAEMON_STATUS_OK" -eq 1 && "$DAEMON_INSTANCE_ID" == "$pre_instance_id" ]]; then
          die_err 1 "backup_failed" "failed to snapshot stopped SQLite database in $daemon_data_dir; restarted original arteld without modifying binaries" "check disk space and permissions" "true"
        fi
        force_stop_child_pid "${RESTARTED_CHILD_PID:-}"
      fi
      die_err 1 "backup_and_recovery_failed" "failed to snapshot stopped SQLite database AND failed to restart original arteld" "inspect $daemon_data_dir and start arteld manually" "false"
    fi
  else
    acquire_owner_lock_for_stopped_publish
  fi

  if ! commit_staged_binaries; then
    if [[ "$was_running" -eq 1 ]]; then
      if recover_previous_daemon_installation "$backup_dir" "$current_ver" "$daemon_data_dir" "$pre_instance_id" "$daemon_token_arg" 0; then
        die_err 1 "install_swap_failed" "failed to swap all 4 binaries atomically; restored previous binaries and daemon" "" "true"
      fi
      die_err 1 "install_swap_and_recovery_failed" "failed to swap binaries AND failed to recover previous daemon; inspect $BIN_DIR and $backup_dir" "" "false"
    fi
    if rollback_non_daemon_binaries "$backup_dir"; then
      release_owner_lock_for_stopped_publish
      die_err 1 "install_swap_failed" "failed to swap all 4 binaries into $BIN_DIR; rolled back target directory cleanly" "" "true"
    fi
    release_owner_lock_for_stopped_publish
    die_err 1 "install_swap_and_recovery_failed" "failed to swap all 4 binaries into $BIN_DIR AND rollback could not restore prior state" "" "false"
  fi

  if ! verify_installed_binaries_version "$VERIFIED_VERSION"; then
    if [[ "$was_running" -eq 1 ]]; then
      if recover_previous_daemon_installation "$backup_dir" "$current_ver" "$daemon_data_dir" "$pre_instance_id" "$daemon_token_arg" 0; then
        die_err 1 "post_install_verify_failed" "installed binaries did not all report '$VERIFIED_VERSION'; restored previous binaries and daemon" "" "true"
      fi
      die_err 1 "post_install_verify_and_recovery_failed" "post-install verification failed AND daemon recovery failed; inspect $BIN_DIR and $backup_dir" "" "false"
    fi
    if rollback_non_daemon_binaries "$backup_dir"; then
      release_owner_lock_for_stopped_publish
      die_err 1 "post_install_verify_failed" "installed binaries did not all report '$VERIFIED_VERSION'; rolled back target directory cleanly" "" "true"
    fi
    release_owner_lock_for_stopped_publish
    die_err 1 "post_install_verify_and_recovery_failed" "installed binaries did not all report '$VERIFIED_VERSION' AND rollback could not restore prior state" "" "false"
  fi
  release_owner_lock_for_stopped_publish

  if [[ "$was_running" -eq 1 ]]; then
    RESTARTED_CHILD_PID=""
    local strip_obs=0
    if semver_at_least "$VERIFIED_VERSION" "0.8.6"; then
      strip_obs=1
    fi
    if ! start_restarted_arteld "$BIN_DIR/arteld" "$strip_obs"; then
      if recover_previous_daemon_installation "$backup_dir" "$current_ver" "$daemon_data_dir" "$pre_instance_id" "$daemon_token_arg" 1; then
        die_err 1 "daemon_restart_failed" "upgraded arteld failed to become healthy within 10s; restored previous binaries, database snapshot, and daemon" "check arteld.log in $daemon_data_dir" "true"
      fi
      die_err 1 "daemon_restart_and_recovery_failed" "upgraded arteld failed to start AND automatic rollback recovery failed; inspect $BIN_DIR, $backup_dir, and $daemon_data_dir" "restore manually from $backup_dir" "false"
    fi
    did_restart="true"
    probe_daemon_status "$daemon_token_arg" "$POST_RESTART_CLEAR_ENDPOINT"
    post_instance_id="$DAEMON_INSTANCE_ID"
    if [[ "$DAEMON_STATUS_OK" -ne 1 || -z "$post_instance_id" || "$post_instance_id" != "$pre_instance_id" ]]; then
      force_stop_child_pid "${RESTARTED_CHILD_PID:-}"
      if recover_previous_daemon_installation "$backup_dir" "$current_ver" "$daemon_data_dir" "$pre_instance_id" "$daemon_token_arg" 1; then
        die_err 1 "instance_id_mismatch" "restarted arteld database instance_id check failed (${post_instance_id:-missing} != $pre_instance_id); restored previous binaries, database snapshot, and daemon" "inspect arteld --data-dir and $backup_dir" "true"
      fi
      die_err 1 "instance_id_mismatch_and_recovery_failed" "restarted arteld instance_id check failed (${post_instance_id:-missing} != $pre_instance_id) AND automatic recovery failed" "inspect $BIN_DIR, $backup_dir, and $daemon_data_dir immediately" "false"
    fi
  fi

  INSTALLED_SKILL_PATH=""
  INSTALLED_SKILL_BACKUP=""
  INSTALLED_SKILL_CHANGED=0
  if [[ -n "$SKILL_DIR" ]]; then
    local skill_ctx="binaries already updated to $VERIFIED_VERSION in $BIN_DIR"
    [[ "$did_restart" == "true" ]] && skill_ctx="${skill_ctx}; daemon restarted"
    commit_skill_install "$skill_ctx"
  fi

  local in_path="false"
  case ":$PATH:" in
    *":$BIN_DIR:"*) in_path="true" ;;
  esac

  if [[ "$JSON_MODE" -eq 1 ]]; then
    printf '{"ok":true,"command":%s,"changed":true,"source":%s,"previous_version":%s,"version":%s,"bin_dir":%s,"bin_dir_in_path":%s,"backup_dir":%s,"daemon_restarted":%s,"instance_id":%s,"skill_path":%s,"skill_backup":%s}\n' \
      "$(json_str "$mode")" \
      "$(json_str "$source_kind")" \
      "$(json_str_or_null "$current_ver")" \
      "$(json_str "$VERIFIED_VERSION")" \
      "$(json_str "$BIN_DIR")" \
      "$in_path" \
      "$(json_str_or_null "$backup_dir")" \
      "$did_restart" \
      "$(json_str_or_null "$post_instance_id")" \
      "$(json_str_or_null "$INSTALLED_SKILL_PATH")" \
      "$(json_str_or_null "$INSTALLED_SKILL_BACKUP")"
  else
    log_info "Installed Artel $VERIFIED_VERSION into $BIN_DIR (${BINARIES[*]})."
    [[ -n "$backup_dir" ]] && log_info "Backup saved: $backup_dir"
    [[ "$did_restart" == "true" ]] && log_info "Restarted local arteld cleanly (instance_id: $post_instance_id)."
    [[ -n "$INSTALLED_SKILL_PATH" ]] && log_info "Skill installed: $INSTALLED_SKILL_PATH"
    if [[ "$in_path" == "false" ]]; then
      log_info "Note: $BIN_DIR is not in PATH. Add it or invoke $BIN_DIR/artel directly."
    fi
  fi
}

cmd_rollback() {
  require_safe_user_dir "$BIN_DIR" "bin-dir"
  canonicalize_bin_dir
  acquire_install_lock
  check_target_files_safe "$BIN_DIR" "${BINARIES[@]}"

  local bdir="${BACKUP_TARGET:-$(find_latest_backup)}"
  if [[ -z "$bdir" ]]; then
    die_err 1 "no_backup" "no valid backup directory found for $BIN_DIR" "pass --backup DIR"
  fi
  bdir="$(normalize_path "$bdir")"
  if [[ ! -d "$bdir" || -L "$bdir" ]]; then
    die_err 1 "no_backup" "backup directory not found or unsafe: $bdir" "pass --backup DIR"
  fi
  require_safe_user_dir "$bdir" "backup directory"
  VERIFIED_VERSION=""
  verify_staged_binaries "$bdir" ""
  local target_backup_ver="$VERIFIED_VERSION"

  local current_ver
  current_ver="$(read_binary_version "$BIN_DIR/artelctl" "artelctl")"

  probe_daemon_status
  local was_running=0 did_restart="false"
  local pre_instance_id="$DAEMON_INSTANCE_ID"
  local post_instance_id=""
  local daemon_data_dir="" daemon_token_arg=""
  if [[ "$DAEMON_STATE" == "ambiguous" ]]; then
    die_err 3 "daemon_ambiguous" "multiple local arteld processes detected; refusing rollback" ""
  elif [[ "$DAEMON_STATE" == "running" ]]; then
    was_running=1
    if [[ "$DO_RESTART" -ne 1 ]]; then
      die_err 3 "daemon_running" "local arteld is running; stop it or pass --restart --yes to roll back" ""
    fi
    if [[ "$DAEMON_LOCK_VERIFIED" -ne 1 || "$DAEMON_STATUS_OK" -ne 1 || -z "$DAEMON_PID" ]] || ! capture_daemon_invocation "$DAEMON_PID"; then
      die_err 3 "daemon_argv_unavailable" "arteld exclusive lock ownership, live status, and arguments could not be verified safely" "stop arteld manually and retry rollback"
    fi
    verify_restart_target_matches_bin_dir "$DAEMON_PID" "$current_ver"
    daemon_data_dir="$(resolve_daemon_data_dir)"
    daemon_token_arg="$(resolve_daemon_token_arg)"
    if daemon_uses_ephemeral_port; then
      POST_RESTART_CLEAR_ENDPOINT=1
    else
      POST_RESTART_CLEAR_ENDPOINT=0
    fi
    if [[ -z "$pre_instance_id" && -n "$daemon_token_arg" ]]; then
      probe_daemon_status "$daemon_token_arg" 0
      pre_instance_id="$DAEMON_INSTANCE_ID"
    fi
    if [[ -z "$pre_instance_id" ]]; then
      die_err 3 "instance_id_unavailable" "unable to verify running arteld database instance_id before rollback restart" "pass --token-file PATH or stop arteld manually"
    fi
    if [[ "$ASSUME_YES" -ne 1 ]]; then
      die_err 3 "restart_confirmation_required" "--restart in rollback requires explicit --yes after owner confirmation" ""
    fi
  fi

  # Save current binaries before rollback so failed rollback (running or stopped) can recover cleanly.
  if ! TMP_WORK="$(umask 077 && mktemp -d "${TMPDIR:-/tmp}/artel-rollback.XXXXXX" 2>/dev/null)"; then
    die_err 1 "filesystem_error" "failed to create temporary directory under ${TMPDIR:-/tmp}" ""
  fi
  local pre_rb_dir="$TMP_WORK/pre-rollback"
  local have_pre_rb=1 b
  if ! (umask 077 && mkdir "$pre_rb_dir") 2>/dev/null; then
    die_err 1 "filesystem_error" "failed to create pre-rollback staging directory" ""
  fi
  for b in "${BINARIES[@]}"; do
    if [[ -f "$BIN_DIR/$b" && ! -L "$BIN_DIR/$b" ]]; then
      if ! cp -p "$BIN_DIR/$b" "$pre_rb_dir/$b" 2>/dev/null; then
        die_err 1 "backup_failed" "failed to stage current binary $b before rollback" ""
      fi
    else
      have_pre_rb=0
    fi
  done

  # Stage all 4 backup files inside BIN_DIR BEFORE stopping arteld so unwritable/full BIN_DIR fails cleanly.
  if ! stage_binaries_into_bin_dir "$bdir"; then
    die_err 1 "rollback_stage_failed" "failed to stage rollback binaries inside $BIN_DIR; original binaries and daemon were not modified" "check write permissions and disk space on $BIN_DIR"
  fi

  if [[ "$was_running" -eq 1 ]]; then
    if ! pid_owns_active_owner_lock "$DAEMON_PID"; then
      die_err 3 "daemon_lock_changed" "arteld (pid $DAEMON_PID) no longer holds the exclusive owner.lock; aborting rollback before SIGTERM" ""
    fi
    if ! stop_local_arteld "$DAEMON_PID"; then
      die_err 1 "daemon_stop_failed" "arteld did not exit after SIGTERM" ""
    fi
  else
    acquire_owner_lock_for_stopped_publish
  fi

  if ! commit_staged_binaries || ! verify_installed_binaries_version "$target_backup_ver"; then
    if [[ "$was_running" -eq 1 && "$have_pre_rb" -eq 1 ]]; then
      if recover_previous_daemon_installation "$pre_rb_dir" "$current_ver" "$daemon_data_dir" "$pre_instance_id" "$daemon_token_arg" 0; then
        die_err 1 "rollback_verify_failed" "failed to restore and verify all 4 binaries from $bdir; recovered previous daemon" "" "true"
      fi
      local preserved=""
      preserved="$BACKUP_BASE/failed-rollback-$(date -u +%Y%m%dT%H%M%SZ)-$$"
      (umask 077 && cp -a "$pre_rb_dir" "$preserved") 2>/dev/null || preserved="$bdir"
      die_err 1 "rollback_and_recovery_failed" "rollback failed AND previous daemon recovery failed; pre-rollback copy preserved at $preserved" "" "false"
    fi
    if rollback_non_daemon_binaries "$pre_rb_dir"; then
      release_owner_lock_for_stopped_publish
      die_err 1 "rollback_verify_failed" "failed to restore and verify all 4 binaries from $bdir; restored prior target directory state" "" "true"
    fi
    release_owner_lock_for_stopped_publish
    local preserved=""
    preserved="$BACKUP_BASE/failed-rollback-$(date -u +%Y%m%dT%H%M%SZ)-$$"
    (umask 077 && cp -a "$pre_rb_dir" "$preserved") 2>/dev/null || preserved="$bdir"
    die_err 1 "rollback_and_recovery_failed" "failed to restore from $bdir AND failed to restore prior binaries; saved copy at $preserved" "" "false"
  fi
  release_owner_lock_for_stopped_publish

  if [[ "$was_running" -eq 1 ]]; then
    RESTARTED_CHILD_PID=""
    local rb_strip_obs=0
    if semver_at_least "$target_backup_ver" "0.8.6"; then
      rb_strip_obs=1
    fi
    if ! start_restarted_arteld "$BIN_DIR/arteld" "$rb_strip_obs"; then
      if [[ "$have_pre_rb" -eq 1 ]] && recover_previous_daemon_installation "$pre_rb_dir" "$current_ver" "$daemon_data_dir" "$pre_instance_id" "$daemon_token_arg" 0; then
        die_err 1 "daemon_restart_failed" "rolled-back arteld failed to start (if rolling back across a SQLite schema bump, restore a matching --data-dir backup); recovered previous binaries and daemon" "check arteld.log in $daemon_data_dir" "true"
      fi
      die_err 1 "daemon_restart_and_recovery_failed" "rolled-back arteld failed to start AND recovery failed" "inspect $BIN_DIR and $daemon_data_dir" "false"
    fi
    did_restart="true"
    probe_daemon_status "$daemon_token_arg" "$POST_RESTART_CLEAR_ENDPOINT"
    post_instance_id="$DAEMON_INSTANCE_ID"
    if [[ "$DAEMON_STATUS_OK" -ne 1 || -z "$post_instance_id" || "$post_instance_id" != "$pre_instance_id" ]]; then
      force_stop_child_pid "${RESTARTED_CHILD_PID:-}"
      if [[ "$have_pre_rb" -eq 1 ]] && recover_previous_daemon_installation "$pre_rb_dir" "$current_ver" "$daemon_data_dir" "$pre_instance_id" "$daemon_token_arg" 0; then
        die_err 1 "instance_id_mismatch" "restarted arteld after rollback failed instance_id check (${post_instance_id:-missing} != $pre_instance_id); recovered previous binaries and daemon" "" "true"
      fi
      die_err 1 "instance_id_mismatch_and_recovery_failed" "restarted arteld after rollback failed instance_id check AND recovery failed" "" "false"
    fi
  fi

  if [[ "$JSON_MODE" -eq 1 ]]; then
    printf '{"ok":true,"command":"rollback","restored_from":%s,"version":%s,"bin_dir":%s,"daemon_restarted":%s,"instance_id":%s}\n' \
      "$(json_str "$bdir")" "$(json_str "$target_backup_ver")" "$(json_str "$BIN_DIR")" "$did_restart" "$(json_str_or_null "$post_instance_id")"
  else
    log_info "Rolled back Artel in $BIN_DIR to $target_backup_ver from $bdir."
  fi
}

cmd_setup() {
  local artelctl_bin
  if ! artelctl_bin="$(find_artelctl_bin)"; then
    die_err 1 "artelctl_not_found" "artelctl not found in $BIN_DIR or PATH" "run install.sh install first"
  fi
  local args=()
  if [[ "${#SETUP_ARGS[@]}" -gt 0 ]]; then
    args=("${SETUP_ARGS[@]}")
  fi
  if [[ "$JSON_MODE" -eq 1 ]]; then
    local has_json=0 a
    if [[ "${#args[@]}" -gt 0 ]]; then
      for a in "${args[@]}"; do
        if [[ "$a" == "--json" || "$a" == "-json" || "$a" == "--json=true" ]]; then
          has_json=1
          break
        fi
      done
    fi
    if [[ "$has_json" -eq 0 ]]; then
      if [[ "${#args[@]}" -gt 0 ]]; then
        args=(--json "${args[@]}")
      else
        args=(--json)
      fi
    fi
  fi
  if [[ "${#args[@]}" -gt 0 ]]; then
    exec "$artelctl_bin" init "${args[@]}"
  fi
  exec "$artelctl_bin" init
}

cmd_install_skill() {
  if [[ -z "$SKILL_DIR" ]]; then
    die_usage "install-skill requires explicit --skill-dir DIR"
  fi
  if ! TMP_WORK="$(umask 077 && mktemp -d "${TMPDIR:-/tmp}/artel-skill.XXXXXX" 2>/dev/null)"; then
    die_err 1 "filesystem_error" "failed to create temporary directory under ${TMPDIR:-/tmp}" ""
  fi
  if [[ -n "$VERSION" ]]; then
    normalize_tag_into "$VERSION"
  fi
  install_skill_to_dir "$SKILL_DIR" "$SKILL_SOURCE"
  local changed_json="false"
  [[ "$INSTALLED_SKILL_CHANGED" -eq 1 ]] && changed_json="true"
  if [[ "$JSON_MODE" -eq 1 ]]; then
    printf '{"ok":true,"command":"install-skill","changed":%s,"skill_path":%s,"skill_backup":%s}\n' \
      "$changed_json" "$(json_str "$INSTALLED_SKILL_PATH")" "$(json_str_or_null "$INSTALLED_SKILL_BACKUP")"
  else
    log_info "Installed Artel skill to $INSTALLED_SKILL_PATH"
  fi
}

parse_args() {
  local pre_arg
  for pre_arg in "$@"; do
    [[ "$pre_arg" == "--" ]] && break
    if [[ "$pre_arg" == "--json" ]]; then
      JSON_MODE=1
      break
    fi
  done
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --json) JSON_MODE=1; shift ;;
      *) break ;;
    esac
  done
  if [[ $# -eq 0 ]]; then
    usage
    exit 0
  fi
  case "$1" in
    -h|--help)
      usage
      exit 0
      ;;
    --version)
      printf 'artel-install %s\n' "$SCRIPT_VERSION"
      exit 0
      ;;
    status|install|upgrade|setup|install-skill|rollback)
      CMD="$1"
      shift
      ;;
    *)
      die_usage "unknown command: $1 (expected: status|install|upgrade|setup|install-skill|rollback)"
      ;;
  esac

  while [[ $# -gt 0 ]]; do
    if [[ "$CMD" == "setup" ]]; then
      case "$1" in
        --bin-dir)
          [[ $# -ge 2 ]] || die_usage "--bin-dir requires a value"
          BIN_DIR="$2"; shift 2 ;;
        --)
          shift
          SETUP_ARGS+=("$@")
          break ;;
        *)
          SETUP_ARGS+=("$1"); shift ;;
      esac
      continue
    fi
    case "$1" in
      -h|--help) usage; exit 0 ;;
      --json) JSON_MODE=1; shift ;;
      --check-latest) CHECK_LATEST=1; shift ;;
      --restart) DO_RESTART=1; shift ;;
      --yes) ASSUME_YES=1; shift ;;
      --force) FORCE=1; shift ;;
      --bin-dir)
        [[ $# -ge 2 && -n "$2" ]] || die_usage "--bin-dir requires a non-empty value"
        BIN_DIR="$2"; shift 2 ;;
      --backup-dir)
        [[ $# -ge 2 && -n "$2" ]] || die_usage "--backup-dir requires a non-empty value"
        BACKUP_BASE="$2"; shift 2 ;;
      --backup)
        [[ $# -ge 2 && -n "$2" ]] || die_usage "--backup requires a non-empty value"
        BACKUP_TARGET="$2"; shift 2 ;;
      --repo)
        [[ $# -ge 2 && -n "$2" ]] || die_usage "--repo requires a non-empty value"
        REPO="$2"; shift 2 ;;
      --base-url)
        [[ $# -ge 2 && -n "$2" ]] || die_usage "--base-url requires a non-empty value"
        BASE_URL="$2"; shift 2 ;;
      --version)
        [[ $# -ge 2 && -n "$2" ]] || die_usage "--version requires a non-empty value"
        VERSION="$2"; shift 2 ;;
      --from-source)
        if [[ $# -ge 2 && "$2" != --* ]]; then
          [[ -n "$2" ]] || die_usage "--from-source requires a non-empty directory path when provided"
          FROM_SOURCE="$2"; shift 2
        else
          FROM_SOURCE="$(pwd)"; shift
        fi ;;
      --from-tarball)
        [[ $# -ge 2 && -n "$2" ]] || die_usage "--from-tarball requires a non-empty value"
        FROM_TARBALL="$2"; shift 2 ;;
      --sha256sums)
        [[ $# -ge 2 && -n "$2" ]] || die_usage "--sha256sums requires a non-empty value"
        SHA256SUMS_PATH="$2"; shift 2 ;;
      --skill-dir)
        [[ $# -ge 2 && -n "$2" ]] || die_usage "--skill-dir requires a non-empty value"
        SKILL_DIR="$2"; shift 2 ;;
      --skill-source)
        [[ $# -ge 2 && -n "$2" ]] || die_usage "--skill-source requires a non-empty value"
        SKILL_SOURCE="$2"; shift 2 ;;
      --endpoint)
        [[ $# -ge 2 && -n "$2" ]] || die_usage "--endpoint requires a non-empty value"
        ARTEL_ENDPOINT_ARG="$2"; shift 2 ;;
      --token-file)
        [[ $# -ge 2 && -n "$2" ]] || die_usage "--token-file requires a non-empty value"
        ARTEL_TOKEN_ARG="$2"; shift 2 ;;
      *)
        die_usage "unknown option: $1" ;;
    esac
  done

  BIN_DIR="$(normalize_path "$BIN_DIR")"
  BACKUP_BASE="$(normalize_path "$BACKUP_BASE")"
  OWNER_DIR="$(normalize_path "$OWNER_DIR")"
  INSTALL_LOCK_ROOT="$(normalize_path "$INSTALL_LOCK_ROOT")"
  [[ -n "$SKILL_DIR" ]] && SKILL_DIR="$(normalize_path "$SKILL_DIR")"
  [[ -n "$BACKUP_TARGET" ]] && BACKUP_TARGET="$(normalize_path "$BACKUP_TARGET")"
  [[ -n "$FROM_SOURCE" ]] && FROM_SOURCE="$(normalize_path "$FROM_SOURCE")"
  [[ -n "$FROM_TARBALL" ]] && FROM_TARBALL="$(normalize_path "$FROM_TARBALL")"
  [[ -n "$SHA256SUMS_PATH" ]] && SHA256SUMS_PATH="$(normalize_path "$SHA256SUMS_PATH")"
  [[ -n "$SKILL_SOURCE" ]] && SKILL_SOURCE="$(normalize_path "$SKILL_SOURCE")"

  if [[ -n "$FROM_SOURCE" && -n "$FROM_TARBALL" ]]; then
    die_usage "--from-source and --from-tarball are mutually exclusive"
  fi
  if [[ -n "$BASE_URL" ]]; then
    validate_download_url "$BASE_URL"
  fi
}

main() {
  parse_args "$@"
  case "$CMD" in
    status) cmd_status ;;
    install) cmd_install_or_upgrade "install" ;;
    upgrade) cmd_install_or_upgrade "upgrade" ;;
    setup) cmd_setup ;;
    install-skill) cmd_install_skill ;;
    rollback) cmd_rollback ;;
  esac
}

main "$@"

#!/usr/bin/env bash
set -euo pipefail
umask 077

# Top-level only: inside functions BASH_SOURCE[0] is "environment" under bash -c.
SCRIPT=${BASH_SOURCE[0]:-}

die() { printf '%s\n' "$*" >&2; exit 1; }

is_dji() {
  local device=$1
  while [[ "$device" != / && -d "$device" ]]; do
    if [[ -f "$device/idVendor" && -f "$device/idProduct" ]]; then
      [[ $(<"$device/idVendor") == 2c7c && $(<"$device/idProduct") == 0125 ]]
      return
    fi
    device=${device%/*}
  done
  return 1
}

protect_interfaces() {
  local iface device name status
  for iface in "${1:-/sys/class/net}"/*; do
    [[ -e "$iface/device" ]] || continue
    device=$(readlink -f "$iface/device")
    if ! is_dji "$device"; then continue; fi
    name=${iface##*/}
    ip link set dev "$name" down
    ip address flush dev "$name"
    networkctl reconfigure "$name"
    status=$(LC_ALL=C networkctl status "$name" --no-pager)
    if [[ "$status" != *'/etc/systemd/network/05-djisimbox-sms-only.network'* ]]; then
      ip link set dev "$name" down
      ip address flush dev "$name"
      die 'Another network rule overrides modem protection. Fix it before continuing.'
    fi
  done
}

lang=zh-CN

# say ZH EN: print the message in the selected language.
say() { if [[ $lang == en ]]; then printf '%s\n' "$2"; else printf '%s\n' "$1"; fi; }
fail() { say "$1" "$2" >&2; exit 1; }

usage() {
  printf '%s\n' \
    'Install or upgrade djisimbox with one command (Debian/Armbian, systemd-networkd):' \
    '  sudo bash -c "$(curl -fsSL https://raw.githubusercontent.com/samuelncui/djisimbox/main/install.sh)"' \
    'Rerunning the same command upgrades and keeps the configuration.' \
    'Re-enter the setup guide later (or: sudo djisimbox setup):' \
    '  sudo bash -c "$(curl -fsSL https://raw.githubusercontent.com/samuelncui/djisimbox/main/install.sh)" -- --setup' \
    '' \
    'Options:' \
    '  --setup            run the setup guide even if configured' \
    '  --no-setup         never run setup (first install: configure later with sudo djisimbox setup)' \
    '  --language VALUE   zh-CN or en (also the installer language)' \
    '  --token-file PATH  read the bot token from the first line of a file' \
    '  --api-file PATH    set up phone calls: TG_API_ID and TG_API_HASH of the calling account, from a file' \
    '  --route SIM=USERS  SIM is an ICCID, phone number or all; USERS are comma-separated Telegram user IDs or -; repeatable' \
    '  --yes              non-interactive setup' \
    '  --voice            also install the call-audio runtime (see docs/voice.md); kept on later upgrades' \
    'Setup options imply --setup. Pin a version: DJISIMBOX_VERSION=vX.Y.Z (default: newest release, prereleases included).' \
    'Non-interactive example:' \
    '  sudo bash -c "$(curl -fsSL https://raw.githubusercontent.com/samuelncui/djisimbox/main/install.sh)" -- --language en --token-file /root/bot-token --route all=123456789 --yes' \
    '' \
    '一条命令安装或升级 djisimbox（Debian/Armbian，systemd-networkd）：' \
    '  sudo bash -c "$(curl -fsSL https://raw.githubusercontent.com/samuelncui/djisimbox/main/install.sh)"' \
    '重复运行同一命令即升级，配置保持不变。' \
    '重新进入配置向导：在上面命令末尾加 -- --setup，或运行 sudo djisimbox setup。' \
    '选项：--setup 强制运行向导；--no-setup 不运行向导（首次安装后用 sudo djisimbox setup 配置）；' \
    '--language、--token-file、--api-file、--route、--yes 原样传给 setup（含 --setup 的效果）。' \
    '--voice 同时安装通话音频运行时（见 docs/voice.zh-CN.md），之后升级会保留。' \
    '指定版本：DJISIMBOX_VERSION=vX.Y.Z（默认最新发布，含预发布）。'
}

check_language() {
  [[ $1 == zh-CN || $1 == en ]] || die '--language must be zh-CN or en. / --language 只能是 zh-CN 或 en。'
}

SETUP_MODE=auto
SETUP_ARGS=()
OPT_LANG=''
CONF_DIR=/etc/djisimbox
BIN=/usr/local/bin/djisimbox
START=1
KEEP=0
YES=0
ASKED=0
VOICE=0
VOICE_DIR=/usr/local/lib/djisimbox/voice
VOICE_UNIT=/etc/systemd/system/djisimbox-adb.service
# The skill for AI agents that have calls made (docs/agent.md); agents link to it here.
SKILL_DIR=/usr/local/share/djisimbox/skills

# Validate the command line; fill SETUP_MODE, SETUP_ARGS (forwarded verbatim) and OPT_LANG.
parse_args() {
  local want=0 never=0 forwarded=0
  SETUP_MODE=auto SETUP_ARGS=() OPT_LANG='' YES=0 VOICE=0
  while (( $# )); do
    case $1 in
      --setup) want=1 ;;
      --no-setup) never=1 ;;
      --voice) VOICE=1 ;;
      --yes) forwarded=1 YES=1; SETUP_ARGS+=("$1") ;;
      --language|--token-file|--api-file|--route)
        (( $# >= 2 )) || die "Option $1 needs a value. / 选项 $1 需要一个值。"
        forwarded=1; SETUP_ARGS+=("$1" "$2")
        if [[ $1 == --language ]]; then check_language "$2"; OPT_LANG=$2; fi
        shift ;;
      --language=*|--token-file=*|--api-file=*|--route=*)
        forwarded=1; SETUP_ARGS+=("$1")
        if [[ $1 == --language=* ]]; then check_language "${1#*=}"; OPT_LANG=${1#*=}; fi ;;
      *) die "Unknown option '$1'. See --help. / 未知选项 '$1'，见 --help。" ;;
    esac
    shift
  done
  if (( never && (want || forwarded) )); then
    die '--no-setup cannot be combined with --setup or setup options. / --no-setup 不能与 --setup 或 setup 选项同用。'
  fi
  if (( never )); then SETUP_MODE=never; elif (( want || forwarded )); then SETUP_MODE=force; fi
}

machine_arch() {
  case $(uname -m) in
    aarch64) printf '%s\n' arm64 ;;
    x86_64) printf '%s\n' amd64 ;;
    *) return 1 ;;
  esac
}

# Print the packaged binary next to the script (release or dev layout), or fail.
find_binary() {
  local dir=$1 arch
  [[ -n $dir ]] || return 1
  if [[ -f "$dir/djisimbox" && -x "$dir/djisimbox" ]]; then printf '%s\n' "$dir/djisimbox"; return; fi
  arch=$(machine_arch) || return 1
  [[ -f "$dir/bin/djisimbox-linux-$arch" && -x "$dir/bin/djisimbox-linux-$arch" ]] || return 1
  printf '%s\n' "$dir/bin/djisimbox-linux-$arch"
}

BOOT_TMP=''

# Download, verify and run the release package's installer, then clean up.
bootstrap() {
  local arch tag asset url expected actual status=0
  command -v curl >/dev/null || die 'curl is required. / 需要 curl。'
  arch=$(machine_arch) || die 'Use a 64-bit ARM64 or amd64 system. / 仅支持 64 位 ARM64 或 amd64 系统。'
  tag=${DJISIMBOX_VERSION:-}
  if [[ -z $tag ]]; then
    tag=$(curl -fsSL --retry 3 'https://api.github.com/repos/samuelncui/djisimbox/releases?per_page=1' |
      grep -o '"tag_name"[[:space:]]*:[[:space:]]*"[^"]*"' |
      sed -n '1s/.*"\([^"]*\)"$/\1/p') ||
      die 'Could not find the latest release. / 无法获取最新版本。'
  fi
  [[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] ||
    die "Invalid release tag '$tag'. / 版本号无效：'$tag'。"
  printf 'Downloading djisimbox %s (%s) / 正在下载 djisimbox %s（%s）\n' "$tag" "$arch" "$tag" "$arch"

  BOOT_TMP=$(mktemp -d)
  trap 'rm -rf -- "$BOOT_TMP"' EXIT
  asset=djisimbox_linux_$arch.tar.gz
  url=https://github.com/samuelncui/djisimbox/releases/download/$tag
  curl -fsSL --retry 3 -o "$BOOT_TMP/$asset" "$url/$asset" ||
    die 'Download failed. / 下载失败。'
  curl -fsSL --retry 3 -o "$BOOT_TMP/SHA256SUMS" "$url/SHA256SUMS" ||
    die 'Download failed. / 下载失败。'

  expected=$(awk -v f="$asset" '$2 == f || $2 == "*" f { print $1; exit }' "$BOOT_TMP/SHA256SUMS")
  [[ -n $expected ]] || die 'No checksum for the package. / SHA256SUMS 中没有该安装包的校验值。'
  actual=$(sha256sum "$BOOT_TMP/$asset")
  actual=${actual%% *}
  [[ $actual == "$expected" ]] || die 'Checksum mismatch. / 校验和不匹配。'
  tar -xzf "$BOOT_TMP/$asset" -C "$BOOT_TMP" || die 'Cannot extract the package. / 无法解压安装包。'
  [[ -x "$BOOT_TMP/djisimbox/install.sh" ]] || die 'The package has no installer. / 安装包中没有 install.sh。'

  "$BOOT_TMP/djisimbox/install.sh" "$@" || status=$?
  rm -rf -- "$BOOT_TMP"
  trap - EXIT
  return "$status"
}

# Download the files a voice runtime manifest lists into a directory, verifying each SHA-256.
# Files that already match are kept; the manifest is installed last, after every file verified.
fetch_voice_runtime() {
  local manifest=$1 dir=$2 repo commit path base sha name actual
  repo=$(sed -n 's/^SOURCE_REPO=//p' "$manifest")
  commit=$(sed -n 's/^SOURCE_COMMIT=//p' "$manifest")
  path=$(sed -n 's/^SOURCE_PATH=//p' "$manifest")
  [[ -n $repo && -n $commit && -n $path ]] || die 'Invalid voice runtime manifest. / 通话运行时清单无效。'
  base=https://raw.githubusercontent.com/$repo/$commit/$path
  install -d -m 0755 "$dir"
  while read -r sha name _; do
    [[ $sha =~ ^[0-9a-f]{64}$ ]] || continue
    actual=''
    if [[ -f $dir/$name ]]; then actual=$(sha256sum "$dir/$name"); actual=${actual%% *}; fi
    if [[ $actual == "$sha" ]]; then continue; fi
    if ! curl -fsSL --retry 3 -o "$dir/.$name.part" "$base/$name"; then
      rm -f -- "$dir/.$name.part"
      die "Download failed: $name. / 下载失败：$name。"
    fi
    actual=$(sha256sum "$dir/.$name.part")
    actual=${actual%% *}
    if [[ $actual != "$sha" ]]; then
      rm -f -- "$dir/.$name.part"
      die "Checksum mismatch: $name. / 校验和不匹配：$name。"
    fi
    chmod 0644 "$dir/.$name.part"
    mv -f -- "$dir/.$name.part" "$dir/$name"
  done <"$manifest"
  install -m 0644 "$manifest" "$dir/runtime.manifest"
}

# Install call-audio provisioning: the runtime files and the ADB server djisimbox loads them through.
voice_step() {
  local package=$1
  say '正在安装通话音频运行时...' 'Installing the call-audio runtime...'
  # adb loads the runtime, and arecord and aplay carry the sound.
  if ! command -v adb >/dev/null || ! command -v arecord >/dev/null; then
    DEBIAN_FRONTEND=noninteractive apt-get -qq install --yes --no-install-recommends adb alsa-utils >/dev/null
  fi
  fetch_voice_runtime "$package/deploy/voice/runtime.manifest" "$VOICE_DIR"
  install -m 0644 "$package/deploy/systemd/djisimbox-adb.service" "$VOICE_UNIT"
  systemctl daemon-reload
  # The service owns the ADB server from now on; djisimbox loads the runtime through it.
  if ! systemctl is-active --quiet djisimbox-adb; then
    adb kill-server >/dev/null 2>&1 || true
  fi
  systemctl enable --quiet --now djisimbox-adb
}

# Set lang from an existing config.yaml, or ask once on a first install.
choose_language() {
  local config=$1 value answer=''
  if [[ -n $OPT_LANG ]]; then
    case $OPT_LANG in en) lang=en ;; *) lang=zh-CN ;; esac
    return
  fi
  if [[ -f $config ]]; then
    value=$(sed -n 's/^language:[[:space:]]*//p' "$config" | head -n1)
    value=${value%%#*}
    value=${value//[[:space:]\"\']/}
    case $value in
      en) lang=en ;;
      *) lang=zh-CN ;;
    esac
    return
  fi
  if (( YES )); then lang=zh-CN; return; fi
  ASKED=1
  printf 'Language / 语言: 1) 中文  2) English [1]: ' >&2
  read -r answer || true
  case $answer in
    2|en|EN|English) lang=en ;;
    *) lang=zh-CN ;;
  esac
}

# Print what a configuration file says this machine does; everything unless it says otherwise.
config_role() {
  local value=''
  if [[ -f $1 ]]; then value=$(sed -nE "s/^[\"']?role[\"']?[[:space:]]*:[[:space:]]*//p" "$1" | head -n1); fi
  value=${value%%#*}
  value=${value//[[:space:]\"\']/}
  printf '%s\n' "${value:-all}"
}

# Print the format version a configuration file declares.
config_format() { sed -n 's/^version:[[:space:]]*\([0-9]*\).*/\1/p' "$1"; }

# Set KEEP=1 when the installed configuration has the format this package reads; the
# packaged example shows which one that is. Any other format needs setup again.
check_config_format() {
  KEEP=0
  [[ -f $CONF_DIR/config.yaml ]] || return 0
  if [[ $(config_format "$CONF_DIR/config.yaml") == "$(config_format "$1/examples/config.yaml")" ]]; then
    KEEP=1
  else
    say '现有配置是其他版本的格式，这个版本不能直接使用，需要重新设置。' \
      'The existing configuration has another format, which this version cannot use; setup is needed again.'
  fi
}

# Decide whether to run `djisimbox setup`; set START=0 when the service must not start yet.
setup_step() {
  local have=$KEEP run=0
  local -a extra=()
  START=1
  if [[ $SETUP_MODE == force || ( $SETUP_MODE == auto && $have == 0 ) ]]; then run=1; fi
  if (( ! run )); then
    if (( have )); then
      say '已保留现有配置。更换 SIM 或接收人：sudo djisimbox setup' \
        'Configuration kept. To change SIMs or recipients: sudo djisimbox setup'
    else
      START=0
    fi
    return
  fi
  if (( ASKED )); then extra=(-language "$lang"); fi
  if ! "$BIN" setup ${SETUP_ARGS[@]+"${SETUP_ARGS[@]}"} ${extra[@]+"${extra[@]}"}; then
    # Setup writes files only after it succeeds, so an existing configuration is still intact.
    if (( have )); then
      say '配置未修改，继续使用原有配置。' 'Setup did not finish; the existing configuration is kept.'
      return
    fi
    fail '配置未完成，服务未启用。请重新运行安装命令。' \
      'Setup did not finish and the service was not enabled. Rerun the install command.'
  fi
}

# Give the service the files in a directory of its own that it cannot read, such as those copied there by root.
own_files() {
  local file
  for file in "$1"/*; do
    if [[ -f $file ]] && ! runuser -u djisimbox -- test -r "$file"; then chown djisimbox:djisimbox "$file"; fi
  done
}

# Keep the modems' network interfaces down, and install what the modems need.
modem_step() {
  local package=$1
  systemctl is-active --quiet systemd-networkd ||
    die 'systemd-networkd must already manage networking. / 需要 systemd-networkd 已在管理网络。'
  install -D -m 0644 "$package/deploy/networkd/05-djisimbox-sms-only.network" \
    /etc/systemd/network/05-djisimbox-sms-only.network
  networkctl reload
  protect_interfaces
  say '正在安装依赖包...' 'Installing required packages...'
  apt-get -qq update
  DEBIAN_FRONTEND=noninteractive apt-get -qq install --yes --no-install-recommends \
    ca-certificates curl modemmanager polkitd >/dev/null
  systemctl enable --now ModemManager
  udevadm trigger --action=change --subsystem-match=tty --sysname-match='ttyUSB*'
  udevadm settle --timeout=30
  install -m 0644 "$package/deploy/polkit/50-djisimbox.rules" /etc/polkit-1/rules.d/
}

main() {
  local arg
  for arg in "$@"; do
    if [[ $arg == --help || $arg == -h ]]; then usage; return; fi
  done
  parse_args "$@"
  [[ $EUID == 0 ]] || die 'Run as root, for example with sudo. / 请以 root 运行，例如使用 sudo。'

  local package='' binary role
  if [[ -f $SCRIPT ]]; then package=$(cd -- "$(dirname -- "$SCRIPT")" && pwd); fi
  if ! binary=$(find_binary "$package"); then
    bootstrap "$@"
    return
  fi

  [[ -f /etc/debian_version && -d /run/systemd/system ]] ||
    die 'Debian/Armbian with systemd is required. / 需要使用 systemd 的 Debian/Armbian。'
  choose_language "$CONF_DIR/config.yaml"
  say "正在安装 djisimbox $("$binary" version)" "Installing djisimbox $("$binary" version)"

  # The server of a split installation has no modems, and its network is none of our business.
  role=$(config_role "$CONF_DIR/config.yaml")
  if [[ $role != server ]]; then modem_step "$package"; fi

  if ! getent passwd djisimbox >/dev/null; then
    useradd --system --user-group --home-dir /nonexistent --no-create-home --shell /usr/sbin/nologin djisimbox
  fi
  install -d -m 0750 -o root -g djisimbox /etc/djisimbox
  own_files /etc/djisimbox
  own_files /var/lib/djisimbox
  install -m 0644 "$package/deploy/systemd/djisimbox.service" /etc/systemd/system/
  install -m 0644 "$package/deploy/systemd/journald@djisimbox.conf" /etc/systemd/
  install -d -m 0755 /etc/systemd/system/systemd-journald@djisimbox.service.d
  install -m 0644 "$package/deploy/systemd/journald-djisimbox-volatile.conf" \
    /etc/systemd/system/systemd-journald@djisimbox.service.d/50-volatile.conf
  systemctl daemon-reload
  if [[ $role != server ]] && { (( VOICE )) || [[ -f $VOICE_UNIT ]]; }; then voice_step "$package"; fi

  check_config_format "$package"
  if (( KEEP )); then
    "$binary" check >/dev/null ||
      fail '新版本没有通过检查，已保留正在运行的服务。' \
        'The new version failed its check; the running service is untouched.'
  fi
  install -D -m 0644 "$package/.agents/skills/placing-phone-calls/SKILL.md" \
    "$SKILL_DIR/placing-phone-calls/SKILL.md"
  if systemctl is-active --quiet djisimbox; then
    if (( KEEP )); then trap 'if (( $? != 0 )); then systemctl start djisimbox || true; fi' EXIT; fi
    systemctl stop djisimbox
  fi
  install -m 0755 "$binary" /usr/local/bin/djisimbox
  # Apply the log namespace settings while djisimbox is stopped; restarting it later would restart the service too.
  systemctl restart systemd-journald@djisimbox

  setup_step
  if (( ! START )); then
    say '安装完成，服务尚未启动。运行 sudo djisimbox setup 完成配置后服务才会启动。' \
      'Installed. The service starts after you run: sudo djisimbox setup'
    return
  fi

  runuser -u djisimbox -- /usr/local/bin/djisimbox check >/dev/null
  say '检查通过。' 'The check passed.'
  systemctl enable djisimbox
  # The setup guide may already have started the service with the new settings.
  if ! systemctl is-active --quiet djisimbox; then systemctl start djisimbox; fi
  sleep 3 # A service that cannot go on ends soon after it was started.
  systemctl is-active --quiet djisimbox ||
    fail 'djisimbox 服务未能启动，请查看：journalctl -u djisimbox' 'djisimbox failed to start. See: journalctl -u djisimbox'
  say '安装完成。给 SIM 发一条测试短信，确认 Telegram 收到。' \
    'Installed. Send a test SMS to the SIM and check Telegram.'
  trap - EXIT
}

if [[ ${BASH_SOURCE[0]:-$0} == "$0" ]]; then main "$@"; fi

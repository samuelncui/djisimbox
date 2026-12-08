#!/usr/bin/env bash
# Push the call-audio runtime into every connected DJI modem in ADB mode and load its drivers.
# Idempotent: modems that already run the runtime are skipped. Started by udev through
# djisimbox-voice-load.service; can also be run by hand.
#
# Requires a modem unlocked once for root ADB with the adb and uac usbcfg bits set
# (docs/voice.md), and the runtime files installed by `install.sh --voice`.
set -uo pipefail

DIR=${DJISIMBOX_VOICE_DIR:-/usr/local/lib/djisimbox/voice}
MANIFEST=$DIR/runtime.manifest
WAIT_ADB=${DJISIMBOX_VOICE_WAIT_ADB:-45}

log() { printf '%s\n' "$*"; }

[[ -r $MANIFEST ]] || { log "missing $MANIFEST"; exit 1; }
command -v adb >/dev/null || { log 'adb is not installed'; exit 1; }

KERNEL_RELEASE=$(sed -n 's/^KERNEL_RELEASE=//p' "$MANIFEST" | head -n1)
[[ -n $KERNEL_RELEASE ]] || { log 'manifest has no KERNEL_RELEASE'; exit 1; }

mapfile -t ENTRIES < <(grep -E '^[0-9a-f]{64}[[:space:]]' "$MANIFEST")
(( ${#ENTRIES[@]} )) || { log 'manifest lists no files'; exit 1; }
for entry in "${ENTRIES[@]}"; do
  read -r sha name _ <<<"$entry"
  [[ -f $DIR/$name ]] || { log "missing $DIR/$name; rerun install.sh --voice"; exit 1; }
  [[ $(sha256sum "$DIR/$name" | cut -d' ' -f1) == "$sha" ]] || { log "checksum mismatch: $DIR/$name"; exit 1; }
done

adb start-server >/dev/null 2>&1
for _ in $(seq 1 "$WAIT_ADB"); do
  adb devices -l 2>/dev/null | grep -q 'transport_id:' && break
  sleep 1
done

# DJI modems report no ADB serial number, so address each one by transport id.
load() {
  local tid=$1 entry sha name mode
  for entry in "${ENTRIES[@]}"; do
    read -r sha name mode <<<"$entry"
    adb -t "$tid" push "$DIR/$name" "/tmp/$name" >/dev/null 2>&1 || { log "transport $tid: push $name failed"; return 1; }
    adb -t "$tid" shell chmod "$mode" "/tmp/$name" >/dev/null 2>&1
    [[ $(adb -t "$tid" shell "sha256sum /tmp/$name" 2>/dev/null | cut -d' ' -f1) == "$sha" ]] ||
      { log "transport $tid: $name checksum mismatch in the modem"; return 1; }
  done
  adb -t "$tid" shell 'insmod /tmp/qdc507_aprv3.ko; insmod /tmp/qdc507_voice.ko' >/dev/null 2>&1
  for _ in $(seq 1 10); do
    adb -t "$tid" shell 'ls /dev/snd/pcmC0D4p' 2>/dev/null | grep -q pcmC0D4p && return 0
    sleep 1
  done
  log "transport $tid: no pcmC0D4p after loading"
  return 1
}

found=0 ready=0
# Read the device list on fd 3: adb shell would otherwise consume the loop's stdin.
while read -r -u 3 line; do
  [[ $line == *' device '* && $line =~ transport_id:([0-9]+) ]] || continue
  tid=${BASH_REMATCH[1]}
  found=$((found + 1))
  release=$(adb -t "$tid" shell uname -r 2>/dev/null | tr -d '\r\n')
  if [[ $release != "$KERNEL_RELEASE" ]]; then
    log "transport $tid: kernel '$release' is not $KERNEL_RELEASE, skipped"
    continue
  fi
  if adb -t "$tid" shell 'cat /proc/modules' 2>/dev/null | grep -q '^qdc507_voice '; then
    log "transport $tid: runtime already loaded"
    ready=$((ready + 1))
    continue
  fi
  if load "$tid"; then
    log "transport $tid: runtime loaded"
    ready=$((ready + 1))
  fi
done 3< <(adb devices -l 2>/dev/null)

log "modems in ADB mode: $found, ready: $ready"

# Call audio (experimental)

**English** · [简体中文](voice.zh-CN.md)

The DJI modem's firmware removes the standard commands that route call audio over USB, so opening its USB sound card records silence. The `--voice` option installs the missing piece: every time the modem is connected, the board loads a set of runtime files into it, after which the board can send and receive call audio through a USB sound card (8 kHz mono).

djisimbox itself does not yet answer, place or bridge calls; incoming calls still produce text notifications only. This step only prepares the audio path.

Verified on a modem with firmware `QDC507GLEFM21_01.001.01.005` attached to an Orange Pi Zero 2W (Armbian / Debian 13): VoLTE calls in both directions carry audio both ways. Other firmware needs its own testing.

## Prerequisite: unlock each modem once

Automatic loading only works on a modem that has been unlocked. As shipped, the modem exposes neither an ADB interface nor a USB audio interface; both have to be enabled once per modem through its AT port, and the change survives reboots. It rewrites the modem's firmware configuration and can leave the modem temporarily unable to enumerate; see [modem/unlock.md](https://github.com/samuelncui/djisimbox/blob/main/modem/unlock.md) in the repository for the unlock script and procedure.

To tell whether a modem is already unlocked: once connected, `adb devices` lists it and `aplay -l` shows a USB sound card for it.

## Where the runtime files come from

The three files needed (two modem kernel drivers and a bridge program) run on the Linux inside the modem. They have no published source and no clear redistribution terms, so they are **not in this repository and not in the release package**. The installer downloads them from the pinned upstream commit recorded in [`deploy/voice/runtime.manifest`](../deploy/voice/runtime.manifest) and checks every SHA-256, stopping if any file does not match. Deciding whether to use them is up to you.

## Install

Add `--voice` to the usual install command:

```sh
sudo bash -c "$(curl -fsSL https://raw.githubusercontent.com/samuelncui/djisimbox/main/install.sh)" -- --voice
```

Once installed, later runs of the plain install command keep it up to date; you do not have to pass the option again.

What it installs:

- the runtime files in `/usr/local/lib/djisimbox/voice/`;
- the loader at `/usr/local/sbin/djisimbox-voice-load`;
- a udev rule and `djisimbox-voice-load.service` that load the runtime when a modem appears.

The modem's `/tmp` is cleared on every modem reboot, so the runtime has to be loaded on every connection — which is what this automates. Loading is idempotent: a modem that already runs the runtime is skipped, and modems that are not unlocked or are a different model are ignored.

Check the result:

```sh
systemctl status djisimbox-voice-load
journalctl -u djisimbox-voice-load
```

On success each modem prints `runtime loaded` or `runtime already loaded`, and the last line counts the modems handled.

## Check audio both ways

Once the runtime is loaded, the board gains a USB sound card (`EG25G-QDC507` in `aplay -l`). Audio routing inside the modem has to be started **after each call connects** and stopped after it ends:

```sh
# After the call connects, start routing inside the modem
adb shell '/tmp/mavo-pcm-bridge.armv7 --voice-route-session &'

# Record six seconds of the other side
arecord -D plughw:CARD=QDC507 -f S16_LE -r 8000 -c 1 -d 6 /tmp/rx.wav

# Play something for the other side to hear (also 8 kHz mono)
aplay -D plughw:CARD=QDC507 /tmp/tx.wav

# After hanging up, turn routing off
adb shell '/tmp/mavo-pcm-bridge.armv7 --audio-disable'
```

The sound card may go silent after one use, so start routing again for every call. If audio stutters, add `--buffer-size=8192 --period-size=1024` to `arecord` and `aplay`.

## Remove

```sh
sudo systemctl disable --now djisimbox-voice-load
sudo rm /etc/udev/rules.d/95-djisimbox-voice.rules /etc/systemd/system/djisimbox-voice-load.service
sudo rm -rf /usr/local/lib/djisimbox/voice /usr/local/sbin/djisimbox-voice-load
sudo systemctl daemon-reload && sudo udevadm control --reload
```

The drivers loaded inside the modem disappear when the modem next reboots. SMS, MMS and incoming-call notifications are unaffected.

# DJI SIM Box

**English** · [简体中文](README.zh-CN.md)

Forward SMS messages, MMS notifications and incoming call text alerts from a USB cellular modem to Telegram, sent by a Telegram account dedicated to the box. Each SIM can have its own recipients, including multiple people. The program runs on a standalone Orange Pi Zero 2W connected over Wi-Fi.

**[Install](docs/install.md) · [Use and troubleshoot](docs/operations.md)**

Install or upgrade with one command on the board; a guide walks you through the language, signing in the Telegram account and the recipients for each SIM:

```sh
sudo bash -c "$(curl -fsSL https://raw.githubusercontent.com/samuelncui/djisimbox/main/install.sh)"
```

## What you need

- A Zero 2W, a microSD card running ARM64 Armbian / Debian 13 with systemd-networkd, a power supply, and a USB data cable.
- A first-generation DJI cellular modem and an activated SIM with its PIN lock disabled. Using several SIMs at once requires several modems.
- Wi-Fi with access to Telegram, SSH access to the board, and a separate Telegram account for the box with an API application from [my.telegram.org](https://my.telegram.org).

This is an early version. SMS, MMS notifications and call alerts have been verified with the setup above, including two modems with different SIMs running at the same time. Other modems, firmware, and carriers need testing.

## Before you use it

- The installer keeps the supported modem's cellular network interfaces down so Telegram uses Wi-Fi. SIM plans and roaming may still incur charges; check with your carrier.
- Without the optional call audio, calls produce text alerts only; make a test call to confirm alerts work. With [phone calls (experimental)](docs/voice.md) installed, calls to the SIM ring on Telegram, and you can call out and send SMS from the SIM by messaging the gateway account.
- MMS support forwards the notification only: sender, size and expiry. Downloading MMS content needs the SIM's cellular data, which stays off.
- The box signs in as a regular Telegram account through an unofficial client. Telegram may restrict such accounts; use a dedicated account, not your own, and keep its session file private.
- Read the [delivery and restart behavior](docs/operations.md#network-outages-restarts-and-sim-changes) before relying on notifications.

[Development](https://github.com/samuelncui/djisimbox/blob/main/.agents/README.md) · [MIT License](LICENSE)

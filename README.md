# DJI SIM Box

**English** · [简体中文](README.zh-CN.md)

Forward SMS messages, MMS notifications and incoming call text alerts from a USB cellular modem to Telegram through your bot, and reply or send SMS from the SIM with the bot's buttons and commands. Each SIM can have its own recipients, including multiple people. The program runs on a standalone Orange Pi Zero 2W connected over Wi-Fi.

**[Install](docs/install.md) · [Use and troubleshoot](docs/operations.md)**

Install or upgrade with one command on the board; a guide walks you through the language, the bot and the recipients for each SIM:

```sh
sudo bash -c "$(curl -fsSL https://raw.githubusercontent.com/samuelncui/djisimbox/main/install.sh)"
```

It installs the program for ARM64 or amd64 from the [latest release](https://github.com/samuelncui/djisimbox/releases) and checks its checksum; nothing is compiled on the board.

## What you need

- A Zero 2W, a microSD card running ARM64 Armbian / Debian 13 with systemd-networkd, a power supply, and a USB data cable.
- A first-generation DJI cellular modem, [converted once](docs/install.md#convert-the-modem) so that Linux recognizes it, and an activated SIM with its PIN lock disabled. Using several SIMs at once requires several modems.
- Wi-Fi with access to Telegram, SSH access to the board, and a Telegram bot from [@BotFather](https://t.me/BotFather).

This is an early version. SMS, MMS notifications and call alerts have been verified with the setup above, including two modems with different SIMs running at the same time. Other modems, firmware, and carriers need testing.

## Before you use it

- The installer keeps the supported modem's cellular network interfaces down so Telegram uses Wi-Fi. SIM plans and roaming may still incur charges; check with your carrier.
- Without the optional phone calls, calls produce text alerts only; make a test call to confirm alerts work. With [phone calls (experimental)](docs/voice.md) set up, calls to the SIM ring on Telegram and you can call out; they need a second, dedicated Telegram account that places the calls.
- Phone calls can be combined with an [AI assistant (experimental)](docs/assistant.md): it answers the calls by rules you wrote and passes them on to you if need be. It uses Google's Gemini, so the sound of the calls goes to Google, which charges by use. Your AI agent can also [have it make calls](docs/agent.md), each of which you approve first, unless you turn that off.
- The modems and the main program can be [on two machines (experimental)](docs/split.md), for example the board with the SIMs in one place and the main program where Telegram can be reached.
- MMS support forwards the notification only: sender, size and expiry. Downloading MMS content needs the SIM's cellular data, which stays off.
- For phone calls the box signs in as a regular Telegram account through an unofficial client. Telegram may restrict such accounts; use a dedicated account, not your own, and keep its session file private.
- Read the [delivery and restart behavior](docs/operations.md#network-outages-restarts-and-sim-changes) before relying on notifications.

[Development](https://github.com/samuelncui/djisimbox/blob/main/.agents/README.md) · [MIT License](LICENSE)

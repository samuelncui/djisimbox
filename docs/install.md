# Install on Zero 2W

**English** · [简体中文](install.zh-CN.md)

## Prepare

- A microSD card with ARM64 [Armbian](https://armbian.com/boards/orangepizero2w) (Debian 13), Wi-Fi that can reach Telegram, and SSH access to the board.
- An activated SIM with its PIN lock disabled. USB0 is for power; USB1 connects to the DJI cellular modem with a data cable.
- A Telegram bot: create one with [@BotFather](https://t.me/BotFather) and keep its token. Each recipient sends the bot any message, so the bot may write to them.
- Only for [phone calls (experimental)](voice.md): a separate Telegram account that places the calls, with two-step verification turned on. Sign in to [my.telegram.org](https://my.telegram.org) with it, create an application under API development tools, and keep the `api_id` and `api_hash`. Each recipient and the account add each other as contacts.

## Install

Connect to the board over SSH and run this one command:

```sh
sudo bash -c "$(curl -fsSL https://raw.githubusercontent.com/samuelncui/djisimbox/main/install.sh)"
```

It downloads the latest version, first turns off the DJI modem's USB network interfaces (no SIM data is used), installs the service, then starts the guide:

1. Choose a language (中文 or English); notifications use it too.
2. Paste the bot token; it is hidden.
3. Answer whether to set up phone calls. If yes, enter the account's `api_id` and `api_hash`, then sign in: the phone number, the login code Telegram sends to the account's app or by SMS, and the two-step verification password. They are used on the board only and not saved; the login is kept in `/var/lib/djisimbox/telegram-session.json`.
4. For each detected SIM, shown by its phone number, choose recipients: pick numbers from the people who recently wrote to the bot, or type user IDs.

You're done when it prints `Installed.` Send the SIM an SMS and the recipient gets a message from the bot, with buttons to reply:

```text
SMS
SIM: +8613800000000
From: 10000
Time: 2026-01-01T12:00:00Z

Test SMS
```

## Later

- **Upgrade**: run the same command again; your configuration is kept.
- **Add a SIM, change recipients or language, set up phone calls**: run `sudo djisimbox setup` to go through the guide again, or add `-- --setup` to the install command to upgrade and enter the guide.
- **Skip the guide (unattended)**: store the bot token as the first line of a file only root can read, give the language and recipients as options, and add `--yes` so nothing is asked:

  ```sh
  sudo bash -c "$(curl -fsSL https://raw.githubusercontent.com/samuelncui/djisimbox/main/install.sh)" -- \
    --language en --token-file /root/bot-token --route all=123456789 --yes
  ```

  `--route` can repeat, as `SIM=user IDs`: the SIM is an ICCID, a phone number or `all` (every SIM connected when the guide runs); separate user IDs with commas, or use `-` to stop forwarding that SIM. Without `--yes`, each option you give only skips its own question. To set up phone calls this way, add `--api-file` with a file of `TG_API_ID=...` and `TG_API_HASH=...` lines; the account must have signed in once interactively, because a login code has to be typed.
- **Upgrading from an earlier version**: if the service reports that the configuration needs setup, run `sudo djisimbox setup`; it keeps what still applies and asks for the rest.
- If a recipient is missing from the list, see [user ID help](operations.md#find-a-telegram-user-id); for status, logs and troubleshooting, see [everyday use](operations.md).

# Install on Zero 2W

**English** · [简体中文](install.zh-CN.md)

## Prepare

- A microSD card with ARM64 [Armbian](https://armbian.com/boards/orangepizero2w) (Debian 13), Wi-Fi that can reach Telegram, and SSH access to the board.
- An activated SIM with its PIN lock disabled. USB0 is for power; USB1 connects to the DJI cellular modem with a data cable.
- A separate Telegram account for the box, with two-step verification turned on: notifications come from it. Sign in to [my.telegram.org](https://my.telegram.org) with it, create an application under API development tools, and keep the `api_id` and `api_hash`.
- In Telegram, add each recipient as a contact of that account, and each recipient adds the account back.

## Install

Connect to the board over SSH and run this one command:

```sh
sudo bash -c "$(curl -fsSL https://raw.githubusercontent.com/samuelncui/djisimbox/main/install.sh)"
```

It downloads the latest version, first turns off the DJI modem's USB network interfaces (no SIM data is used), installs the service, then starts the guide:

1. Choose a language (中文 or English); notifications use it too.
2. Enter the account's `api_id` and `api_hash`; the hash is hidden.
3. Sign in: the phone number, the login code Telegram sends to the account's app or by SMS, and the two-step verification password. They are used on the board only and not saved; the login is kept in `/var/lib/djisimbox/telegram-session.json`.
4. For each detected SIM, shown by its phone number, choose recipients: pick numbers from the account's contacts, or type user IDs.

You're done when it prints `Installed.` Send the SIM an SMS and the recipient gets a message from the account:

```text
SMS
SIM: +8613800000000
From: 10000
Time: 2026-01-01T12:00:00Z

Test SMS
```

## Later

- **Upgrade**: run the same command again; your configuration is kept.
- **Add a SIM, change recipients or language**: run `sudo djisimbox setup` to go through the guide again, or add `-- --setup` to the install command to upgrade and enter the guide.
- **Phone calls (experimental)**: answer the SIM's calls on Telegram, call out and send SMS; see [phone calls](voice.md).
- **Skip the guide (unattended)**: works once the account is signed in, because a login code has to be typed. Store `TG_API_ID=...` and `TG_API_HASH=...` lines in a file only root can read, give the language and recipients as options, and add `--yes` so nothing is asked:

  ```sh
  sudo bash -c "$(curl -fsSL https://raw.githubusercontent.com/samuelncui/djisimbox/main/install.sh)" -- \
    --language en --api-file /root/telegram-api --route all=123456789 --yes
  ```

  `--route` can repeat, as `SIM=user IDs`: the SIM is an ICCID, a phone number or `all` (every SIM connected when the guide runs); separate user IDs with commas, or use `-` to stop forwarding that SIM. Without `--yes`, each option you give only skips its own question.
- **Upgrading from a version that used a bot**: the old configuration is not used. Run `sudo djisimbox setup` to sign in the account and choose recipients again.
- If a recipient is missing from the list, see [user ID help](operations.md#find-a-telegram-user-id); for status, logs and troubleshooting, see [everyday use](operations.md).

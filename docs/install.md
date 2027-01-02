# Install on Zero 2W

**English** · [简体中文](install.zh-CN.md)

## Prepare

- A microSD card with ARM64 [Armbian](https://armbian.com/boards/orangepizero2w) (Debian 13), Wi-Fi that can reach Telegram, and SSH access to the board.
- An activated SIM with its PIN lock disabled. USB0 is for power; USB1 connects to the DJI cellular modem with a data cable. For two modems, see [connect a second modem](#connect-a-second-modem).
- A Telegram bot: create one with [@BotFather](https://t.me/BotFather) and keep its token. Each recipient sends the bot any message, so the bot may write to them.
- Only for [phone calls (experimental)](voice.md): a separate Telegram account that places the calls, with two-step verification turned on. Sign in to [my.telegram.org](https://my.telegram.org) with it, create an application under API development tools, and keep the `api_id` and `api_hash`. Each recipient and the account add each other as contacts.

## Convert the modem

Linux does not recognize a DJI modem as shipped. Connect it and run `lsusb`:

- `2c7c:0125`: the modem is already converted; go on to the installation.
- `2ca3:4006`: the modem is in its factory state. Convert it once:

  1. Run the install command below with ` -- --no-setup` added at its end. This comes first because a converted modem also acts as a network card: the installer sets the rule that keeps that card off, so that no SIM data is used.
  2. Convert the modem with the tool described in [modem/unlock.md](https://github.com/samuelncui/djisimbox/blob/main/modem/unlock.md); the page and the tool are in Chinese. The tool shows what it will change, saves the present settings to a file, rewrites the modem's settings and restarts it. It can leave the modem temporarily missing from the USB list. The change survives restarts.
  3. Run `sudo djisimbox setup`, which is the guide described below.

## Install

Connect to the board over SSH and run this one command:

```sh
sudo bash -c "$(curl -fsSL https://raw.githubusercontent.com/samuelncui/djisimbox/main/install.sh)"
```

It downloads the latest version, first turns off the DJI modem's USB network interfaces (no SIM data is used), installs the service, then starts the guide:

1. Choose a language (中文 or English); notifications use it too.
2. Paste the bot token; it is hidden.
3. Answer whether to set up phone calls. They also need the [call audio](voice.md#install), which this command does not install. If yes, enter the account's `api_id` and `api_hash`, then sign in: the phone number, the login code Telegram sends to the account's app or by SMS, and the two-step verification password. They are used on the board only and not saved; the login is kept in `/var/lib/djisimbox/telegram-session.json`.
4. For each detected SIM, shown by its phone number, choose recipients: pick numbers from the people who recently wrote to the bot, or type user IDs. If someone is missing, have them write to the bot now and enter `r` to refresh the list.

You're done when it prints `Installed.` Send the SIM an SMS and the recipient gets a message from the bot, with buttons to reply. The first line names the sender and the SIM that received it:

```text
10000 → +8613800000000

Test SMS
```

When an SMS arrives late (5 minutes or more from the time it was received, for example after a network outage), the next line states the original time.

## Connect a second modem

As shipped, the Zero 2W's USB0 Type-C port only takes power and does not recognize devices. A device tree overlay turns it into a second host port, so each port carries one modem:

1. Install the overlay, then shut down:

   ```sh
   curl -fsSLO https://raw.githubusercontent.com/samuelncui/djisimbox/main/deploy/overlay/usb0-host.dts
   sudo armbian-add-overlay usb0-host.dts
   sudo poweroff
   ```

2. Power the board through the 5V and GND pins of its GPIO header, because both USB ports are now taken. These pins have no reverse-polarity protection: check the pinout in the [board manual](http://www.orangepi.org/orangepiwiki/index.php/Orange_Pi_Zero_2W), and use a supply that covers the board and both modems.
3. Connect the modems and start the board. `sudo mmcli -L` lists both; run `sudo djisimbox setup` to choose recipients for the second SIM.

To undo it, remove `usb0-host` from the `user_overlays` line of `/boot/armbianEnv.txt` and restart.

## Later

- **Upgrade**: run the same command again; your configuration is kept.
- **Add a SIM, change recipients or language, set up phone calls**: run `sudo djisimbox setup` to go through the guide again, or add `-- --setup` to the install command to upgrade and enter the guide.
- **Skip the guide (unattended)**: store the bot token as the first line of a file only root can read, give the language and recipients as options, and add `--yes` so nothing is asked:

  ```sh
  sudo bash -c "$(curl -fsSL https://raw.githubusercontent.com/samuelncui/djisimbox/main/install.sh)" -- \
    --language en --token-file /root/bot-token --route all=123456789 --yes
  ```

  `--route` can repeat, as `SIM=user IDs`: the SIM is an ICCID, a phone number as the guide shows it, or `all` (every SIM connected when the guide runs); separate user IDs with commas, or use `-` to stop forwarding that SIM. Without `--yes`, each option you give only skips its own question. To set up phone calls this way, add `--api-file` with a file of `TG_API_ID=...` and `TG_API_HASH=...` lines; the account must have signed in once interactively, because a login code has to be typed.
- **Upgrading from v0.2.0**: groups can no longer be recipients. If the configuration lists one, a negative number under `recipients`, the installer stops and the running version stays; remove that number and run the command again.
- **Upgrading from v0.1.0**: the configuration format changed, so the installer starts the guide. Have the bot token ready and choose the recipients again; the service starts once the guide is finished.
- If a recipient is missing from the list, see [user ID help](operations.md#find-a-telegram-user-id); for status, logs and troubleshooting, see [everyday use](operations.md).

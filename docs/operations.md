# Everyday use

**English** · [简体中文](operations.zh-CN.md)

## Change recipients or add a SIM

The easiest way is the guide: run `sudo djisimbox setup`. It lists the connected SIMs and the people who recently wrote to the bot, lets you choose recipients and the language, and restarts the service. It rewrites `/etc/djisimbox/config.yaml`, so comments you added by hand are not kept.

To edit by hand instead, open `/etc/djisimbox/config.yaml`. Each SIM has an entry in `routes`; that route's `recipients` lists the people the bot sends its notifications to, by their Telegram user ID; groups are not supported. People listed here can also use the bot's buttons and commands; with phone calls set up, the first person is the one rung for incoming calls. That person, and anyone else who wants to call through the bot, must be a contact of the phone-call account. This example sends the first SIM's notifications to two people and the second SIM's to another person. Replace all IDs. Comments start with `#`:

```yaml
version: 2
language: en   # notification language: en or zh-CN
routes:
  - iccid: "89000000000000000001"
    # name: Work SIM
    recipients:
      - "123456789"
      - "234567890"
  - iccid: "89000000000000000002"
    name: Spare SIM
    recipients:
      - "345678901"
```

Use each SIM's full ICCID, rather than its phone number or IMSI; routing matches only the ICCID. `name` is optional: without it, notifications show the SIM's phone number, or `ICCID 尾号 1234` (the last four ICCID digits) when the number is unknown. Many SIMs do not store their own number; for those, add `number: "+6581234567"` under the `iccid`, or let the guide ask for it. When phone calls are set up but one SIM should [only get text notices](voice.md#keep-a-sim-out-of-phone-calls), add `calls: false` under its `iccid`. A `name` must be 1-80 characters on one line. Find additional SIMs with `sudo mmcli -L`, use `sudo mmcli -m MODEM_ID` to find the SIM path, then read the ICCID with `sudo mmcli -i SIM_ID`; the modem and SIM IDs may differ. Several SIMs online at once require several modems, one SIM each; two modems together have been tested on hardware. For a new recipient, [find their user ID](#find-a-telegram-user-id) first.

Save and check the configuration, then restart if the check succeeds:

```sh
sudoedit /etc/djisimbox/config.yaml /etc/djisimbox/secrets.yaml
sudo -u djisimbox /usr/local/bin/djisimbox check
sudo systemctl restart djisimbox
```

If the service refuses to start after an edit, the error names the file and line number. Unknown or misspelled fields, duplicate keys, and extra YAML documents are rejected. Changes take effect only after the restart; there is no hot reload.

Send a test SMS to confirm the intended recipients receive it.

### Find a Telegram user ID

The guide lists the people who write to the bot while it runs, with their user IDs. Run `sudo djisimbox setup`, wait for the question about recipients, ask the person to send the bot any message, then enter `r` to refresh the list. Messages sent before the guide started are not listed when the service was running, because the service has already taken them; the guide pauses it.

To look one up by hand, open the person's chat in Telegram Web (web.telegram.org) signed in as anyone: the number after `#` in the address bar is their user ID. Notifications go only to the people in the configuration, and the bot can write to a person only after they have written to it.

### The bot

The token is kept in `/etc/djisimbox/secrets.yaml` as `telegram.bot_token`. To use another bot, run `sudo djisimbox setup --token-file PATH` with the new token on the first line of a file only root can read. The service takes the bot's messages and button taps; other programs may send through the same bot, but must not read its updates (`getUpdates` or a webhook).

### The phone-call account

Only with [phone calls](voice.md). The login is kept in `/var/lib/djisimbox/telegram-session.json`. The file is a complete login of the account: keep it private, and never use it on two machines at once. To move it to another machine, follow [split](split.md#if-it-already-runs-on-one-board). The box shows up in the account's active sessions in Telegram as `djisimbox`; ending that session there logs the box out.

To sign in again or switch to another account, stop the service, delete the session file, and run the guide:

```sh
sudo systemctl stop djisimbox
sudo rm /var/lib/djisimbox/telegram-session.json
sudo djisimbox setup
```

## View status and logs

```sh
sudo systemctl status djisimbox --no-pager
sudo -u djisimbox /usr/local/bin/djisimbox status
sudo journalctl --namespace=djisimbox -u djisimbox --no-pager -n 30
```

After successful delivery, `queue.Messages` should return to `0`. Check status and logs for modem, configuration, network, or delivery errors. For live logs, add `-f` to the `journalctl` command. Logs may disappear after a reboot; save them before troubleshooting and remove SIM IDs, messages and what was said in calls before sharing them publicly.

## No notifications

- **Modem missing:** Run `sudo mmcli -L`. If the list is empty, run `lsusb`: a modem shown as `2ca3:4006` is still in its factory state and must be [converted once](install.md#convert-the-modem). If it is not shown at all, check power and the USB data cable on USB1.
- **No SMS on the modem:** Use the number from `mmcli -L` in `sudo mmcli -m MODEM_ID` and `sudo mmcli -m MODEM_ID --messaging-list-sms`. Check that the SIM is ready and registered. If a new SMS still does not appear, test the SIM in a phone.
- **SMS present, but no Telegram notification:** Check status and logs, Wi-Fi access to Telegram, the configured ICCID and user ID, and that the recipient has written to the bot. `Telegram destination requires attention` in the log means Telegram refused that chat, often because the person never wrote to the bot or blocked it. `rate limited` means Telegram asked the bot to wait; delivery resumes on its own. After fixing the issue, check the configuration, restart the service, and send another test SMS.
- **Cellular interface protection fails:** Confirm systemd-networkd is active and the modem's USB identity is `2c7c:0125`, then run the install command again. Other hardware or network managers need their own interface protection setup.
- **SMS works, but call alerts do not:** The installer does not set up VoLTE. Call alerts require a real incoming-call test with each SIM, firmware, and carrier combination.
- **Alerts arrive, but calls do not ring on Telegram:** see the [phone calls check](voice.md#check).
- **Notifications arrive, but commands and buttons do nothing:** another program or a webhook may be receiving this bot's messages; the log then says so. Stop that program or remove the webhook, or use a bot of its own for djisimbox.

## Network outages, restarts, and SIM changes

Delivery is retried after a network outage. SMS messages are deleted from the modem only after all recipients receive them; modem storage may fill up during a long outage. A restart may resend messages that have not yet been deleted and lose pending call alerts; calls during downtime may also be missed.

A long SMS arrives in several parts. When some are still missing after a minute, the service has ModemManager disable and enable the modem once to read the stored messages again, because ModemManager sometimes misses a part that has arrived; a call in these few seconds may go without a notice. If some parts never arrive, it cannot be put together or forwarded. After an hour the bot tells the recipients once. The message is still forwarded if the rest arrives later; after 24 hours it is deleted from the modem to free its storage. If the SMS was sent more than a day ago, the bot says that it is part of an old SMS, and the part is deleted once that notice is delivered, without waiting for 24 hours. A restart of the service starts both waits again, so the notice may come twice.

Before changing a SIM, wait for `queue.Messages` to reach `0`, then use `sudo mmcli -m MODEM_ID --messaging-list-sms` to confirm the modem has no old SMS messages. Deal with any old messages first so they are not sent to the new SIM's recipients.

## Notice when a SIM is offline

When a SIM has not been able to receive SMS or calls for 5 minutes, the bot tells its recipients, and tells them again when it is back. The modem may be disconnected, the SIM taken out, or not on a carrier's network. Remove a SIM you no longer use from the configuration; otherwise the notice comes 5 minutes after every start of the service.

When the host itself has no power or no network, the bot cannot send this notice.

## Restart after a crash of the host

A host that runs unattended can use its hardware watchdog, which restarts it when the system hangs. Check that it has one (`/dev/watchdog0` exists), then run:

```sh
sudo mkdir -p /etc/systemd/system.conf.d
printf '[Manager]\nRuntimeWatchdogSec=15s\n' | sudo tee /etc/systemd/system.conf.d/watchdog.conf
sudo systemctl daemon-reexec
sudo journalctl -b -o cat | grep "hardware timeout"
```

The last command should show `Watchdog running with a hardware timeout of` and the seconds in effect; if it shows nothing, the hardware may not support that much, so try a smaller value. To turn it off, delete the file and run `sudo systemctl daemon-reexec` again. This is a setting of the whole host, so the installer leaves it alone.

## Upgrade or stop

Wait until `queue.Messages` is `0` and there is no call in progress, then run the install command again:

```sh
sudo bash -c "$(curl -fsSL https://raw.githubusercontent.com/samuelncui/djisimbox/main/install.sh)"
```

The installer preserves `/etc/djisimbox/config.yaml` and `/etc/djisimbox/secrets.yaml`, updates the program and service files, checks the setup, and restarts the service. Send a test SMS to confirm the upgrade.

To stop the service and disable startup at boot:

```sh
sudo systemctl disable --now djisimbox
```

Keep the cellular interface protection rule until you are ready to enable cellular data.

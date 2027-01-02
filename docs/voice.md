# Phone calls (experimental)

**English** · [简体中文](voice.zh-CN.md)

With call audio installed and a phone-call account set up, djisimbox works as a phone gateway: calls to the SIM ring on your Telegram, and you can call out from the SIM with the bot's buttons and commands. Bots cannot place Telegram calls, so the calls come from a separate, dedicated Telegram account (the phone-call account); the bot keeps sending the notices and takes the commands. The official Telegram app shows the calls like any Telegram call, with the system call screen on iPhone.

To set it up, [install the call audio](#install) with `--voice` first, then run `sudo djisimbox setup` and answer yes to phone calls; see [install](install.md#prepare) for the account it needs.

The modem's firmware removes the standard commands that route call audio over USB. The `--voice` option installs the missing piece: djisimbox loads a set of runtime files into each modem, after which the board exchanges call audio with the modem through a USB sound card (8 kHz mono).

Status: verified on an Orange Pi Zero 2W (Armbian / Debian 13) with modem firmware `QDC507GLEFM21_01.001.01.005` and `QDC507GLEFM21_01.001.02.001`, and with Telegram on an iPhone over Wi-Fi and mobile data. Other firmware and carriers need their own testing.

## How calls work

**Incoming call.** The bot sends a text notice with the caller's number and the SIM. At the same time the phone-call account calls the first person among that SIM's recipients on Telegram; now and then the call is there before the notice.

- Answer: djisimbox answers the SIM call and connects the audio.
- Decline: the SIM call is hung up, so the caller hears it end.
- No answer: the SIM call keeps ringing for the caller; when they hang up, the Telegram call stops.

When the SIM has the [AI assistant](assistant.md) set up, it answers first, and your Telegram rings only when it needs you.

While a call is connected, the bot shows a keypad: tap a key to send its tone, for menus, or Hang up to end the call. After every call the bot sends a call log message: answered (with duration), missed, declined or failed, or answered by the AI, with the number and the SIM. If the account cannot call you on Telegram at all, for example because you and the account have not added each other as contacts, the bot tells you why.

**Buttons and commands.** Notices and call logs that name a number carry two buttons: Call back, and Reply by SMS, which asks for the text. The commands are also in the menu next to the bot's input field. Only recipients configured for a SIM can use them; messages, taps and calls from anyone else are ignored.

| Command | What happens |
| --- | --- |
| `/call`, `/call NUMBER`, or just the number | The phone-call account calls you first; once you answer, it dials the number and plays a ringback tone until the other side picks up. `/call` alone, as the menu sends it, asks for the number: reply with it, share a contact, or tap a recent number |
| Share a contact from your address book | Same as `/call` with its number |
| Reply to a notice or call log | Reply `/call` to call that number back, or any other text to send it to that number as an SMS, from the same SIM |
| Call the phone-call account on Telegram | It calls back your last caller |
| Digits during a call | Keypad tones, like the keypad's buttons |
| `/hangup` | Ends the current call |
| `/sms`, `/sms NUMBER` | Sends an SMS in two messages: first the number, then the text as a reply to the bot's question, which shows the number. The bot replies with the result; if the carrier supports delivery reports, that reply changes to "The SMS was delivered" and the time it took once the other phone has it. Works without phone calls too |

When you are a recipient of several SIMs, the bot first asks which one to use; tap its button. It does not ask when only one can do it, and replies to a notice and the buttons under it always use the SIM the notice is about. To skip the question, put `@` and the SIM's name or the last four or more characters of its ICCID right after the command, for example `/call @Work SIM +6591234567` or `/sms @5678 +6591234567`. Any other message gets the list of commands.

## Keep a SIM out of phone calls

For example a roaming SIM, whose calls cost extra. Add `calls: false` under its `iccid` in `/etc/djisimbox/config.yaml`, then [check and restart](operations.md#change-recipients-or-add-a-sim):

- An incoming call gets only the bot's text notice. djisimbox neither answers nor hangs up, so the call rings until the caller gives up or the network ends it.
- Nobody can call out from the SIM, its notices have no Call back button, and calling the phone-call account does not call back its callers.
- SMS work as before.

Running the guide again keeps this setting. The SIM is not offered when you pick one for a call.

## Limits

- One call at a time, the most a Telegram account can hold. Another incoming call during a call gets only its text notice.
- The Telegram call screen shows the phone-call account, not the caller's number; the notice and the call log carry the number.
- When an iPhone's region is set to China, the Telegram app does not use the system call screen.
- Telegram calls cannot go through a proxy: the board needs direct access to Telegram, including UDP.
- Audio is 8 kHz, like an ordinary phone call.
- When a modem restarts or is plugged in, the service restarts to rebuild its queue, which ends a call in progress on any modem.
- Telegram watches accounts that use unofficial clients; keep the phone-call account dedicated to the box. If Telegram signs it out, phone calls stop and the bot tells the recipients, again after each restart of the service; SMS and notices go on. Run `sudo djisimbox setup` to sign in again or to turn phone calls off.

## Prerequisite: unlock each modem once

Automatic loading only works on a modem that has been unlocked. As shipped, the modem exposes neither an ADB interface nor a USB audio interface; both have to be enabled once per modem through its AT port, and the change survives reboots. The tool described in [modem/unlock.md](https://github.com/samuelncui/djisimbox/blob/main/modem/unlock.md) does this together with the [conversion](install.md#convert-the-modem). The page and the tool are in Chinese only. What to know before running it: it rewrites the modem's stored settings and restarts the modem, it can leave the modem temporarily unable to enumerate, it pauses ModemManager while it works, so no SMS arrive in that time, and it first lists its changes, asks for confirmation and saves the present settings to a file.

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
- `djisimbox-adb.service`, an ADB server running as root on the loopback port, through which djisimbox reaches the modems.

The modem's `/tmp` is cleared on every modem reboot. djisimbox checks every modem on start and every 15 seconds except during a call, and loads the runtime where it is missing; modems that are not unlocked, or run another kernel, are left alone.

## Check

```sh
sudo -u djisimbox /usr/local/bin/djisimbox check
sudo journalctl --namespace=djisimbox -u djisimbox --no-pager -n 50
```

In the `check` output, `call_audio` lists each modem with its `adb_transport` and `sound_card`, or an `error` explaining what is missing. The log shows `voice runtime loaded` when the runtime goes into a modem, and `call connected` / `call ended` for each call.

## Remove

```sh
sudo systemctl disable --now djisimbox-adb
sudo rm /etc/systemd/system/djisimbox-adb.service
sudo rm -rf /usr/local/lib/djisimbox/voice /var/lib/djisimbox-adb
sudo systemctl daemon-reload && sudo systemctl restart djisimbox
```

Incoming calls then produce text notices only. The drivers loaded inside the modems disappear when each modem next reboots. SMS, MMS and call notices are unaffected.

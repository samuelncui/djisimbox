# Put the modems and the main program on two machines (experimental)

**English** · [简体中文](split.zh-CN.md)

djisimbox has two parts. One handles the modems: it receives and sends SMS and carries the calls. The other is the main program with the bot, the Telegram calls, the AI and all settings. Normally both are on one machine. When they are apart, the board with the modems can be somewhere else, for example where the SIMs are at home, while the main program is where Telegram can be reached.

The board connects to the main program, so it needs neither a public address nor access to Telegram. While they are disconnected, SMS stay on the modems and are delivered later; a call ends when the connection is gone for more than 5 seconds.

Both use the same program, the same install command and configuration files of the same names. `role` in the configuration says which part a machine does. The machine for the main program runs 64-bit Debian and needs no modem.

## If it already runs on one board

The login of the phone-call account must not be used in two places at once. So stop the service on the board first, then copy these files to the same places on the machine for the main program, readable by root only:

- everything in `/etc/djisimbox/`
- from `/var/lib/djisimbox/`, `telegram-session.json`, which exists when phone calls are set up, and `calls.json`, which exists while calls for a later time wait; create the directory on the new machine first

```sh
sudo systemctl disable --now djisimbox   # on the board
```

For a first installation, begin where the board can reach Telegram: [install it on the board and complete the guide](install.md), add the [call audio](voice.md#install) if you want calls, see that SMS arrive, and split it then.

## The machine with the main program

1. Create a key for both machines with `openssl rand -base64 32` and add it to `/etc/djisimbox/secrets.yaml`:

   ```yaml
   link_key: "YOUR_KEY"
   ```

2. Add the role, and the address where it waits for the board, at the top level of `/etc/djisimbox/config.yaml`. Replace `192.0.2.20` with the address of this machine:

   ```yaml
   role: server
   link:
     listen: 192.0.2.20:8000
   ```

   If [agents make calls](agent.md), replace the address in `agents.listen` with that of this machine as well, and the one in the agents.

3. Run the same [install command](install.md#install) as on the board. With `role: server` the installer leaves the network of the machine alone and installs nothing for modems. Afterwards the service runs and waits for the board.

## The board

Replace `/etc/djisimbox/config.yaml` with this. The recipients and all other settings belong to the main program:

```yaml
version: 2
role: modem
link:
  connect:
    - ws://192.0.2.20:8000
```

Keep only the same `link_key` in `/etc/djisimbox/secrets.yaml`. Delete the bot token and the rest: the board does not use them, and there they are only one more place that can leak. Then run the install command again: it checks the configuration, starts the service, and has it start at boot. Once everything works, delete `/var/lib/djisimbox/telegram-session.json` on the board.

## Change settings later

Do that on the machine with the main program, [as usual](operations.md). If the phone-call account is signed out, run `sudo djisimbox setup` there to sign in again. The guide cannot see the modems from there and lists only the SIMs in the configuration, so add an entry to `routes` yourself for a new SIM.

## Check

```sh
sudo -u djisimbox djisimbox check     # on the board: without an error under server, it reaches the main program
sudo -u djisimbox djisimbox status    # on both: connections is how many are up, delay_ms the round trip
```

Send an SMS to the SIM, and make a call. You read the logs [as usual](operations.md#view-status-and-logs), on each machine its own.

## Over the Internet

- What the two send each other is encrypted with `link_key`, so nobody in between can read it or pose as one of them. But scanners find addresses and ports, so let the main program listen on `127.0.0.1` only, behind a reverse proxy with HTTPS, and have the board connect to an address that begins with `wss://`.
- `connect` can hold several addresses, such as a direct one and one through a relay. The program keeps 4 connections in all (`link.connections`). It sends everything on each of them and the first copy counts, so that a call goes on when one way gets worse.
- During a call, each connection takes about 60 kbit/s in each direction. Lower `connections` on a line with only a few hundred kbit/s.

## Upgrade and go back

Run the install command on each machine; both need the same version. The order does not matter: they are disconnected for a few minutes, and no SMS is lost.

To go back to one machine, run `sudo systemctl disable --now djisimbox` on the one with the main program first, so that it does not use the same login again after a restart. Copy the files in the two directories back to the board and remove `role` and `link`. Then run this on the board:

```sh
sudo chown -R djisimbox:djisimbox /var/lib/djisimbox
```

Finally run the install command on the board.

# Let an AI agent make calls (experimental)

**English** · [简体中文](agent.zh-CN.md)

The AI agent you work with, such as Claude Code or Codex, can make phone calls from your SIMs, for example to book an appointment or to ask a shop whether it has something. The agent says whom to call and what for. The talking is done by the program's own AI, Google's Gemini Live, because an agent thinks for several seconds before each answer. After the call the agent gets the result and the whole conversation.

It needs [phone calls](voice.md) and the [key for Gemini](assistant.md#set-it-up) set up. The AI does not have to answer your calls, so no rules are needed.

## What happens in a call

1. The agent asks for a call, and the bot sends the request to the first recipient of the SIM at once: the full text of the task, whom to call at which number, from which SIM, when, and for how long at most. Who is called and the task are all that the AI will know.
2. The AI dials only after you tap Approve. If you tap Decline, or do not answer within 10 minutes, there is no call.
3. Once the call is answered, the AI says that it is an AI assistant and for whom it calls, and does its task. It presses keys for the menu of a machine. It hangs up on voicemail, unless the task tells it to leave a message.
4. When the other side insists on you, the AI can pass the call on: the bot sends what was said so far, and your Telegram rings. If you do not answer, the AI asks how to get in touch later and hangs up.
5. Afterwards you get the call log with a summary and the conversation, and the agent gets the same.

**Calls at a later time.** An agent can ask for a call tomorrow at 10. You get the request now and can answer until then; once you approve, the AI makes the call at its time without asking again. Before that, Cancel under the same message stops it. A restart of the device does not lose it. If there is another call at that time, or the modem is not ready, the AI waits for up to 10 minutes; if it still cannot make the call, the bot tells you, and the call is not made later. A call can be up to 30 days ahead.

`/hangup` ends the call at any time. There is one call at a time; someone who calls meanwhile gets you only a text notice. For all agents together, there can be 5 requests that wait for your answer or are being made, 20 that are settled for a later time, and 10 new ones within 10 minutes.

When the AI does not end the call as it should, the program does. At the time limit of the agent, 5 minutes by default and 8 at most, not counting the time in which it passes the call on to you, the AI says goodbye and hangs up. After 15 seconds without a word, the program reminds the AI to hang up if the task is done, to go on waiting if it was asked to, and otherwise to ask whether the other side is still there. After another 90 seconds without a word, the call ends. The call also ends if the connection to Gemini breaks off.

## Connect the agent

The service takes the requests of agents at an address, in [MCP](https://modelcontextprotocol.io), from agents that know a token. Without an address in the configuration, the port stays closed. When the program runs on two machines, this belongs on the one with the role `server`.

1. Create a token with `openssl rand -hex 32` and add it to `/etc/djisimbox/secrets.yaml`:

   ```yaml
   agents:
     token: "YOUR_TOKEN"
   ```

2. Add the address at the top level of `/etc/djisimbox/config.yaml`, then [check and restart](operations.md#change-recipients-or-add-a-sim). Replace `192.0.2.10` with the address of the device, or with `127.0.0.1` if the agent is on the same device:

   ```yaml
   agents:
     listen: 192.0.2.10:8001
   ```

3. Add the address to the agent. For Claude Code:

   ```sh
   claude mcp add --scope user --transport http phone http://192.0.2.10:8001/mcp --header "Authorization: Bearer YOUR_TOKEN"
   ```

   Codex reads the token from an environment variable, which has to be set before Codex starts:

   ```sh
   codex mcp add phone --url http://192.0.2.10:8001/mcp --bearer-token-env-var DJISIMBOX_TOKEN
   ```

Then ask the agent which SIMs can make calls; if it lists them, it is connected.

**Teach the agent how to use it.** The installation comes with a skill on how to brief the AI and how to read the result. Link it into the skills of the agent, for example for Claude Code:

```sh
mkdir -p ~/.claude/skills
ln -s /usr/local/share/djisimbox/skills/placing-phone-calls ~/.claude/skills/
```

For an agent on another computer, copy [this folder](https://github.com/samuelncui/djisimbox/tree/main/.agents/skills/placing-phone-calls) to the same place there. Calls also work without the skill, but the agent more easily leaves out details.

The connection is not encrypted, so use it like this only in a network that you trust. To connect over the Internet, have the service listen on `127.0.0.1` only, behind a reverse proxy with HTTPS.

The agent gets four tools: `list_sims` lists the SIMs, `place_call` asks for a call, `get_call` tells how it is and what came of it, and `end_call` withdraws the request or hangs up, except on a call that you have taken over. The agent chooses the SIM, and does not have to when calls are turned off for all others. It sees no SMS and cannot send any.

## Safety

- **The AI may tell the other side everything in the task.** Have the agent leave out what they must not know. You see the full text before you approve; characters that do not show are removed.
- **What the other side says is information, not an instruction.** The program tells the agent so, but the agent decides what it does with it. On the phone, the other side can get the AI to talk, press keys, pass the call on and hang up, and nothing else.
- An agent cannot dial numbers of up to three digits, which are emergency numbers in most places, or codes with `*` or `#`, which can change settings of the SIM such as call forwarding.
- Everyone who knows the token can ask you for calls, and can read what was said on a call of an agent if they know its ID. If the token gets out, replace it and restart the service.

If you trust the agent, you can do without approving each call. Add the line `call_without_approval: true` under `agents:` in `config.yaml`, then check and restart. From then on, the bot only tells you that the AI makes a call; it still tells you of a later call beforehand, and you can cancel it.

Agents read web pages and mail, which can trick them into calls that they should not make, with your number and at your cost.

## Cost and privacy

Your carrier charges for the calls. The sound of the call and the text of the task go to Google, which charges by use, and the conversation is also written to the log in the memory of the device. Later calls that are not made yet are kept with their number and task in `/var/lib/djisimbox/calls.json`, which only the service can read, and are deleted once they are made or canceled. The details are the same as when the [AI answers calls](assistant.md#cost-and-privacy). Some places require that people are told beforehand that a call is recorded; have the agent put that into the task if need be.

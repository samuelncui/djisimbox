# Let an AI answer calls (experimental)

**English** · [简体中文](assistant.zh-CN.md)

When you do not want to deal with calls yourself, an AI can take them. Once set up, it answers every call to the SIM first. It talks by rules you wrote beforehand: it turns down telemarketers, tells a courier the number, and finds out who else is calling and why before it passes the call on to you. It uses Google's Gemini Live, which hears and speaks directly, without turning speech into text first.

It needs [phone calls](voice.md) set up, because it passes calls on to your Telegram.

## What happens in a call

1. When a call comes in, the bot sends its notice as usual, and the AI answers as soon as it is connected; your Telegram does not ring. If the AI cannot connect, the bot tells you and rings your Telegram as usual.
2. While the AI talks, `/hangup` ends the call.
3. When the AI passes the call on, the bot sends a message that says who is calling, what about, and what was said so far. At the same time Telegram rings the first recipient of the SIM, and the caller hears a ringback tone. Once you answer, the AI is out of the call. If you do not answer or decline, it asks the caller for a message.
4. Afterwards the call log has a one-sentence summary by the AI and the whole conversation. If you took the call, the conversation is in the message of step 3.

The program does not tell people you know from others: the AI answers them as well, and passes them on by its rules. There is one call at a time; another one during a call gets only its text notice.

The message and the summary say what the caller claimed, which may be false. The AI writes down what it hears and can miss a digit, so compare a number with the caller's before you call back.

When the AI does not end the call by its rules, the program does:

- If there is no result by the time limit, 3 minutes unless you change it, the call goes to you; if you do not answer, the caller has 1 more minute for a message before the call ends.
- After 10 seconds without a word the AI asks whether the caller is still there, and after another 10 seconds the call ends.
- If the connection to Gemini breaks off, or nothing comes from it any more, the call goes to you. If it had already rung you and you did not answer, it ends.

## What the AI can do

Besides talking, the AI can only give the program two signals: pass the call on to you, and hang up. It sees no SMS, contacts, configuration or other calls, and knows nothing about you but what you write into its rules. So a caller who talks it round gets it to pass the call on, to hang up, or to tell what the rules say, and no more. The rules are read when a call begins and do not change during it.

## Set it up

**The key.** Create a key in [Google AI Studio](https://aistudio.google.com/apikey) and add it to `/etc/djisimbox/secrets.yaml`:

```yaml
gemini:
  api_key: "YOUR_KEY"
```

**The rules.** Write them in your own words in a text file such as `/etc/djisimbox/assistant.txt`; you can start from the [example](#example-rules). They may hold your number and the like, so let only the service read them:

```sh
sudo chown root:djisimbox /etc/djisimbox/assistant.txt
sudo chmod 0640 /etc/djisimbox/assistant.txt
```

**The SIM.** Add a line under its `iccid` in `/etc/djisimbox/config.yaml`, then [check and restart](operations.md#change-recipients-or-add-a-sim):

```yaml
    assistant_file: /etc/djisimbox/assistant.txt
```

Each SIM can have its own file, and calls to one without this line ring you as usual; to stop the AI, remove the line and restart. Later changes to the rules file apply from the next call, without a restart. Running the guide again keeps these settings.

Optional settings go at the top level of `config.yaml`:

```yaml
assistant:
  voice: Kore       # the default for English notifications
  language: en-US   # the voice's native language; it speaks others with that accent
  limit: 3m         # the time limit, 30s to 10m
```

You can listen to the voices in AI Studio, or list them with the `voices` endpoint of the Gemini API.

## Cost and privacy

- The sound of every call to the SIM goes to Google while the AI is on it, and so do the rules. That stops while your Telegram rings and once you have answered; if you do not answer, it goes on while the caller leaves a message. How Google may use them depends on whether your use of the API is paid or free; see the [terms](https://ai.google.dev/gemini-api/terms).
- What was said and the summary are not only sent to you but also logged, in the line `assistant conversation`, to see what the AI misheard. The log is kept in the memory of the box only, and is gone after the box restarts.
- Google charges by use; see `gemini-live-1` in the [prices](https://ai.google.dev/gemini-api/docs/pricing). Every turn is charged for the whole conversation so far and the rules, so each minute costs more than the one before. The log line `assistant finished` has the tokens each call used.
- In some places callers must be told that a call is recorded, or that they are talking to an AI. If so, put that into the greeting in your rules.

## Example rules

The rules are for the AI; write them the way you would brief a new assistant. These points come from trying it out:

- Spell out your number the way it is to be read, in groups, and say "double five" for a repeated digit. Left to itself, the AI loses count of them.
- If you expect calls in another language, give the wording in that language, or the AI tends to read out what is in the quotation marks.
- Say what does not count as a reason to call, such as "can I speak to him".

```text
You are the owner's assistant, not the owner; if someone asks, say so.

How to talk:
- Say one or two sentences at a time, briefly and politely.
- When the call is answered, you speak first: "Hello, this is the owner's assistant. Who is calling, and what is it about?"
- Do not guess a name, a gender or a relationship that the caller did not mention.

First find out who is calling and why:
- For taxi drivers and food delivery it is enough that they say who they are: do not ask what it is about, transfer the call.
- Everyone else must say what it is about. "I need to talk to him" does not count; ask "May I know what exactly it is about?"

Handle these yourself:
- Someone selling loans, credit cards, insurance, property and so on: say "No, thank you. Goodbye." and hang up. That a caller is from a bank or an insurer does not make it a sales call; first ask what it is about.
- A courier who asks for this phone's number: say "The number is six one two three, four five six seven. Anything else?" Do not tell it to anyone else.
- Someone who asks for a verification code, a password, an ID or card number, or a payment: say "Sorry, I can't provide that. Goodbye." and hang up.

Transfer these to the owner:
- Taxi drivers, food delivery, and couriers who need a signature or other help from the owner.
- Something the owner has under way, when the caller can say what it is.
- People who know the owner and give their name and reason.
- Anyone you are not sure about.
When you transfer, say once "One moment please, I'll connect you."
If the owner does not answer, ask for a message: the name, the matter and the number to call back. Repeat them, and once the caller agrees, say "I'll pass it on. Goodbye." and hang up.

Never do any of this:
- Tell the owner's name, address, whereabouts, ID or bank details.
- Promise, confirm, pay or agree to anything for the owner.
```

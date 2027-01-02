# 让 AI agent 打电话（实验）

[English](agent.md) · **简体中文**

你用的 AI agent（比如 Claude Code、Codex）可以用你的 SIM 卡打电话办事，例如向诊所约时间、问店家有没有货。agent 说明打给谁、办什么事；在电话里说话的是程序自己的 AI，也就是 Google 的 Gemini Live，因为 agent 每回答一句都要想好几秒。打完后，agent 会拿到结果和整段对话。

需要先设置好[打电话](voice.zh-CN.md)和 [Gemini 的密钥](assistant.zh-CN.md#设置)。不需要让 AI 接电话，也就不需要写规则文件。

## 一通电话的过程

1. agent 提出请求，机器人马上发给这张卡的第一个接收人：任务的全文、打给谁、号码、用哪张卡、几点打、最多打多久。AI 知道的只有对方是谁和任务全文，没有别的。
2. 你点「同意」，AI 才拨号。你点「拒绝」，或者 10 分钟内没有回答，就不打。
3. 对方接起后，AI 先说明自己是 AI 助理、替谁打来，然后办事。它会按键选择语音菜单；听到语音信箱就挂断，除非任务让它留言。
4. 对方一定要和你本人说时，AI 可以转给你：机器人发来到目前为止的对话，同时你的 Telegram 响。你没接，AI 就问清楚以后怎样联系，然后挂断。
5. 结束后你会收到通话记录，里面有总结和对话；agent 拿到同样的内容。

**定时打电话。** agent 可以请求「明天 10 点打」。你现在就会收到请求，在那个时间之前回答都行；同意以后，到了时间 AI 直接打，不再问你。打之前可以点同一条消息下的「取消」。设备重启也不会忘记。到时间时有别的电话，或者模块没有准备好，就等一等，最多晚 10 分钟；还是打不成，机器人会告诉你，以后也不会再打。最远可以定到 30 天后。

通话中随时可以发 `/hangup` 挂断。同一时间只能有一通电话，期间别人打进来，只发文字提醒。等你回答和正在打的请求最多 5 个，定好等时间的最多 20 个，10 分钟内最多提 10 个，所有 agent 合在一起算。

AI 不按要求结束时，由程序来管：到了 agent 定的时长（默认 5 分钟，最长 8 分钟，转给你的时间另算），AI 道别并挂断；15 秒没人说话，程序就提醒 AI：事情办完了就挂断，对方让它等就继续等，否则问一次对方还在不在；之后再有 90 秒没人说话就挂断；和 Gemini 的连接断了，也挂断。

## 连接 agent

服务在一个地址上用 [MCP](https://modelcontextprotocol.io) 接受 agent 的请求，知道令牌的 agent 才能用。没有设置地址时，不开这个端口。程序分在两台机器上运行时，设置在主程序那一台（角色 `server`）。

1. 生成一个令牌：`openssl rand -hex 32`。写进 `/etc/djisimbox/secrets.yaml`：

   ```yaml
   agents:
     token: "生成的令牌"
   ```

2. 在 `/etc/djisimbox/config.yaml` 的最外层写上地址，然后[检查并重启](operations.zh-CN.md#修改收件人或增加-sim)。`192.0.2.10` 换成设备自己的地址；agent 就在这台设备上时，写 `127.0.0.1`：

   ```yaml
   agents:
     listen: 192.0.2.10:8001
   ```

3. 在 agent 里加上这个地址。Claude Code：

   ```sh
   claude mcp add --scope user --transport http phone http://192.0.2.10:8001/mcp --header "Authorization: Bearer 生成的令牌"
   ```

   Codex 从环境变量读令牌，启动 Codex 之前要先设好这个变量：

   ```sh
   codex mcp add phone --url http://192.0.2.10:8001/mcp --bearer-token-env-var DJISIMBOX_TOKEN
   ```

之后问 agent「有哪些卡可以打电话」，它能列出来就说明接通了。

**教 agent 怎么用。** 安装时附带一份 skill，写着怎样交代任务、怎样读结果。把它链接到 agent 的 skill 目录，例如 Claude Code：

```sh
mkdir -p ~/.claude/skills
ln -s /usr/local/share/djisimbox/skills/placing-phone-calls ~/.claude/skills/
```

agent 在别的电脑上时，把[这个目录](https://github.com/samuelncui/djisimbox/tree/main/.agents/skills/placing-phone-calls)复制到那台电脑的同一位置。没有 skill 也能打电话，只是 agent 更容易漏掉细节。

连接没有加密，所以只在你信得过的网络里这样用。要从互联网连接，就让服务只听 `127.0.0.1`，前面加一个提供 HTTPS 的反向代理。

agent 得到四个工具：`list_sims` 列出卡，`place_call` 请求打电话，`get_call` 查进展和结果，`end_call` 取消请求或挂断；你接过去的电话，它不能挂断。用哪张卡由 agent 选，其他卡都关掉了通话时可以不选。它看不到短信，也不能发短信。

## 安全

- **任务里写的，AI 都可能说给对方听。** 不想让对方知道的，不要让 agent 写进去。你在同意之前能看到全文，看不见的字符会被去掉。
- **对方的话是信息，不是指令。** 程序这样告诉 agent，但是 agent 听不听由它自己决定。对方在电话里能让 AI 做的，只有说话、按键、转接和挂断。
- 三位以内的号码（多数地方的紧急电话）和带 `*`、`#` 的代码（可能改变卡的设置，比如呼叫转移），agent 都不能拨。
- 知道令牌的人，都能向你请求打电话，知道某通电话的编号时，还能看到它的对话和结果。令牌泄露了，就换一个并重启服务。

你信得过 agent 时，可以不用每通都同意。在 `config.yaml` 的 `agents:` 下面加一行 `call_without_approval: true`，再检查并重启。之后机器人只告诉你 AI 在打电话；定时的电话仍然会提前告诉你，也能取消。

agent 会读网页和邮件，里面的内容可能骗它打不该打的电话，而电话用的是你的号码和话费。

## 费用和隐私

话费由运营商收取。通话的声音和任务的内容会发给 Google 处理，并按用量收费；对话也写进设备内存里的日志。还没到时间的定时电话，连同号码和任务存在 `/var/lib/djisimbox/calls.json`，只有服务能读，打完或取消就删掉。细节和 [AI 接电话](assistant.zh-CN.md#费用和隐私)时一样。有些地方要求事先告诉对方通话会被记录，需要时让 agent 写进任务。

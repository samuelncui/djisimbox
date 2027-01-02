# 打电话（实验）

[English](voice.md) · **简体中文**

装上通话音频、设置好打电话账号后，djisimbox 就是一个电话网关：打到这张 SIM 的电话会在你的 Telegram 上响，你也可以用机器人的按钮和命令，用这张卡打出去。机器人不能打 Telegram 电话，所以电话由另一个专门的 Telegram 账号（打电话账号）打给你；通知和命令仍然走机器人。官方 Telegram App 把这些电话当普通的 Telegram 通话，iPhone 上是系统来电界面。

设置方法：先用 `--voice` [装上通话音频](#安装)，再运行 `sudo djisimbox setup`，在问到打电话时选是；需要的账号见[安装准备](install.zh-CN.md#准备)。

DJI 模块的固件关掉了"通话声音走 USB"的标准指令。`--voice` 装的就是补上这一块的部分：djisimbox 往每个模块里加载一组运行时文件，之后板子就能通过一块 USB 声卡和模块收发通话声音（8 kHz 单声道）。

现状：已在 Orange Pi Zero 2W（Armbian / Debian 13）上，用固件为 `QDC507GLEFM21_01.001.01.005` 和 `QDC507GLEFM21_01.001.02.001` 的模块验证，手机端用 iPhone 上的 Telegram，Wi-Fi 和蜂窝数据都试过。其他固件和运营商需要自己验证。

## 电话怎么接通

**有人打进来。** 机器人发来文字提醒，写着来电号码和哪张卡；同时打电话账号用 Telegram 打给这张卡接收人里的第一个人，偶尔电话会比提醒先到。

- 接听：djisimbox 接起这通电话，接通双方的声音。
- 拒接：挂断这通电话，对方会听到挂断。
- 没接：手机来电继续响给对方听；对方挂断后，Telegram 那边也停止呼叫。

给这张卡设置了 [AI 助理](assistant.zh-CN.md)时，来电由它先接，需要你时才打到你的 Telegram。

通话接通期间，机器人会弹出一个拨号盘：点数字发送按键音（用于语音菜单），点「挂断」结束通话。每通电话结束后机器人会再发一条通话记录：已接通（含时长）、未接、已拒接、未能接通或 AI 接听，带号码和卡。如果打电话账号根本打不通你的 Telegram，比如你们没有互加联系人，机器人会告诉你原因。

**按钮和命令。** 带号码的提醒和通话记录下面有两个按钮：「回拨」，以及「回短信」（会提示你输入内容）。输入框旁的菜单里也有命令。只有配置里这张卡的接收人能用；其他人的消息、点击和来电一律忽略。

| 命令 | 效果 |
| --- | --- |
| `/call`、`/call 号码`，或直接发号码 | 打电话账号先打给你，你接起后再拨出，对方接通前放回铃音。只发 `/call`（菜单里点的就是这样）会问你号码：回复号码、分享联系人，或点最近联系过的号码 |
| 分享通讯录里的联系人 | 等于 `/call` 这个号码 |
| 回复提醒或通话记录 | 回复 `/call` 即回拨其中的号码；回复其他文字即把文字作为短信发给这个号码；都用同一张卡 |
| 用 Telegram 直接打给打电话账号 | 回拨最近一个来电 |
| 通话中发数字 | 按键音，和拨号盘按钮一样 |
| `/hangup` | 挂断当前通话 |
| `/sms`、`/sms 号码` | 分两条消息发短信：先发号码，再回复机器人的提问写内容，提问里会显示号码。之后机器人回复发送结果；运营商支持送达回执时，对方手机收到后，这条回复会改成「短信已送达」和用时。没设置打电话也能用 |

你是几张卡的接收人时，机器人会先问用哪张卡，点按钮选；只有一张能用时不问。回复提醒、点提醒下的按钮，一律用收到它的那张卡。也可以跳过提问，在命令后面紧跟 `@` 加卡名，或 ICCID 末尾至少四位，例如 `/call @工作卡 +6591234567`、`/sms @5678 +6591234567`。发其他内容会收到命令说明。

## 某张卡不打电话

比如漫游中的卡，接打电话都要另外收费。在 `/etc/djisimbox/config.yaml` 里这张卡的 `iccid` 下加一行 `calls: false`，[检查并重启](operations.zh-CN.md#修改收件人或增加-sim)后：

- 有人打进来时，只有机器人的文字提醒。djisimbox 不接听也不挂断，电话一直响到对方挂断或网络超时。
- 不能用这张卡打出去，它的提醒下面没有「回拨」按钮，用 Telegram 打给打电话账号也不会回拨它的来电。
- 短信照常收发。

再次运行引导会保留这个设置。打电话选卡时不会列出这张卡。

## 限制

- 同一时间只能有一通电话，这是一个 Telegram 账号的上限。通话中再有来电，只发文字提醒。
- Telegram 来电界面显示的是打电话账号，不是来电号码；号码在提醒和通话记录里。
- iPhone 的地区设成中国时，Telegram App 不使用系统来电界面。
- Telegram 通话不能走代理：板子要能直连 Telegram，包括 UDP。
- 声音是 8 kHz，和普通电话一样。
- 模块重启或插入时，服务会重启以重建队列，正在进行的通话（不论在哪个模块上）会断开。
- Telegram 会重点关注用非官方客户端登录的账号；打电话账号请专门给盒子用。账号被 Telegram 登出时，打电话停用，机器人会通知收件人，服务每次重启后会再通知一次；短信和提醒照常。运行 `sudo djisimbox setup` 可以重新登录，或者关掉打电话。

## 前提：模块要先解锁一次

自动加载只对已经解锁过的模块有效。模块出厂状态下既没有 ADB 接口，也没有 USB 声卡接口，需要先通过 AT 口打开这两项，每个模块做一次，之后重启仍然有效。[modem/unlock.md](https://github.com/samuelncui/djisimbox/blob/main/modem/unlock.md) 里的工具会连同[转换](install.zh-CN.md#转换模块)一起完成。运行前要知道：它会改写模块里保存的设置并让模块重启，有让模块暂时枚举不出来的风险；运行期间会暂停 ModemManager，这段时间收不到短信；它会先列出改动、请你确认，并把现有设置存成文件。

判断模块是否已经解锁：接上之后 `lsusb -d 2c7c:0125 -v | grep -c bInterfaceClass` 多出 ADB 和音频接口，`adb devices` 能看到它，并且 `aplay -l` 列出一块 USB 声卡。

## 运行时文件来自哪里

需要的三个文件（两个模块内核驱动和一个桥接程序）运行在模块内部的 Linux 上。它们没有公开源码，也没有明确的再分发许可，因此**不在本项目里，也不在发布包里**。安装器从 [`deploy/voice/runtime.manifest`](../deploy/voice/runtime.manifest) 记录的上游公开仓库固定提交下载，逐个核对 SHA-256，不一致就停止安装。是否使用这些文件请自行判断。

## 安装

在正常的安装命令后面加 `--voice`：

```sh
sudo bash -c "$(curl -fsSL https://raw.githubusercontent.com/samuelncui/djisimbox/main/install.sh)" -- --voice
```

装好之后，以后再运行不带 `--voice` 的安装命令也会一并升级这部分，不会掉。

装了什么：

- 运行时文件到 `/usr/local/lib/djisimbox/voice/`；
- `djisimbox-adb.service`：以 root 运行、只监听本机回环端口的 ADB 服务端，djisimbox 通过它访问模块。

模块内部的 `/tmp` 每次重启都会清空。djisimbox 启动时和之后每 15 秒检查一遍所有模块（通话期间不查），哪个缺运行时就加载；没解锁的模块和内核不符的模块不动。

## 检查

```sh
sudo -u djisimbox /usr/local/bin/djisimbox check
sudo journalctl --namespace=djisimbox -u djisimbox --no-pager -n 50
```

`check` 输出里的 `call_audio` 列出每个模块的 `adb_transport` 和 `sound_card`，缺什么则在 `error` 里说明。日志里，运行时加载进模块时出现 `voice runtime loaded`，每通电话有 `call connected` 和 `call ended`。

## 停用

```sh
sudo systemctl disable --now djisimbox-adb
sudo rm /etc/systemd/system/djisimbox-adb.service
sudo rm -rf /usr/local/lib/djisimbox/voice /var/lib/djisimbox-adb
sudo systemctl daemon-reload && sudo systemctl restart djisimbox
```

之后来电只发文字提醒。模块里加载的驱动在各模块下次重启后自动消失。短信、彩信和来电提醒不受影响。

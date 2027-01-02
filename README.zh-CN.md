# DJI SIM Box

[English](README.md) · **简体中文**

把 USB 蜂窝模块收到的短信、彩信通知和来电文字提醒通过你的 Telegram 机器人转发，还能用机器人的按钮和命令回短信、用这张卡发短信。每张 SIM 可指定不同收件人，也可同时发给多人。程序在 Orange Pi Zero 2W 上独立运行，通过 Wi-Fi 联网。

**[开始安装](docs/install.zh-CN.md) · [日常使用与排错](docs/operations.zh-CN.md)**

在板子上用一条命令安装或升级，引导会带你选语言、填机器人令牌、给每张卡选收件人：

```sh
sudo bash -c "$(curl -fsSL https://raw.githubusercontent.com/samuelncui/djisimbox/main/install.sh)"
```

它从[最新发布版](https://github.com/samuelncui/djisimbox/releases)下载 ARM64 或 amd64 的程序并核对校验值，不需要在板子上编译。

## 准备什么

- Zero 2W、装有 ARM64 Armbian / Debian 13 且使用 systemd-networkd 的 microSD 卡、供电和 USB 数据线。
- DJI 第一代蜂窝模块和已激活、关闭 PIN 锁的 SIM；模块要先[转换一次](docs/install.zh-CN.md#转换模块)，Linux 才认得它。多张卡同时在线需要多个模块。
- 能访问 Telegram 的 Wi-Fi、板子的 SSH 登录方式，以及一个在 [@BotFather](https://t.me/BotFather) 建好的 Telegram 机器人。

当前为早期版本，以上组合已验证短信、彩信通知和来电提醒，包括两个模块（各插一张卡）同时运行。其他模块、固件或运营商组合需自行测试。

## 使用前了解

- 安装器会关闭受支持模块的蜂窝网口，让 Telegram 走 Wi-Fi。SIM 套餐和漫游仍可能产生费用，请向运营商确认。
- 不设置可选的打电话功能时，来电只发文字提醒，能否收到提醒需要实际拨入测试。设置好[打电话（实验）](docs/voice.zh-CN.md)后，打到这张 SIM 的电话会在 Telegram 上响，也能用这张卡打出去；这需要另一个专门用来打电话的 Telegram 账号。
- 打电话可以再加一个 [AI 助理（实验）](docs/assistant.zh-CN.md)：来电由它按你写的规则先接，有必要再转给你。它用 Google 的 Gemini，通话的声音会发给 Google，并按用量收费。你的 AI agent 也可以[请它打电话办事](docs/agent.zh-CN.md)，每通都先由你同意，也可以改成不用同意。
- 模块和主程序可以[分在两台机器上（实验）](docs/split.zh-CN.md)，比如插着卡的板子放在一个地方，主程序放在能访问 Telegram 的地方。
- 彩信只转发通知：发件人、大小和有效期。下载彩信内容需要这张卡的蜂窝数据，而蜂窝数据保持关闭。
- 打电话时，盒子以普通 Telegram 账号的身份、通过非官方客户端登录，Telegram 可能限制这类账号。请用专门的账号，不要用你自己的，并妥善保管它的会话文件。
- 正式使用前，了解[断网、重启与换卡时的投递行为](docs/operations.zh-CN.md#断网重启与换卡)。

[开发资料](https://github.com/samuelncui/djisimbox/blob/main/.agents/README.md) · [MIT License](LICENSE)

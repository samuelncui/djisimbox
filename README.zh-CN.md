# DJI SIM Box

[English](README.md) · **简体中文**

把 USB 蜂窝模块收到的短信、彩信通知和来电文字提醒转发到 Telegram，由盒子专用的一个 Telegram 账号发出。每张 SIM 可指定不同收件人，也可同时发给多人。程序在 Orange Pi Zero 2W 上独立运行，通过 Wi-Fi 联网。

**[开始安装](docs/install.zh-CN.md) · [日常使用与排错](docs/operations.zh-CN.md)**

在板子上用一条命令安装或升级，引导会带你选语言、登录 Telegram 账号、给每张卡选收件人：

```sh
sudo bash -c "$(curl -fsSL https://raw.githubusercontent.com/samuelncui/djisimbox/main/install.sh)"
```

## 准备什么

- Zero 2W、装有 ARM64 Armbian / Debian 13 且使用 systemd-networkd 的 microSD 卡、供电和 USB 数据线。
- DJI 第一代蜂窝模块和已激活、关闭 PIN 锁的 SIM；多张卡同时在线需要多个模块。
- 能访问 Telegram 的 Wi-Fi、板子的 SSH 登录方式，以及一个给盒子专用的 Telegram 账号，并在 [my.telegram.org](https://my.telegram.org) 为它建好 API 应用。

当前为早期版本，以上组合已验证短信、彩信通知和来电提醒，包括两个模块（各插一张卡）同时运行。其他模块、固件或运营商组合需自行测试。

## 使用前了解

- 安装器会关闭受支持模块的蜂窝网口，让 Telegram 走 Wi-Fi。SIM 套餐和漫游仍可能产生费用，请向运营商确认。
- 不装可选的通话音频时，来电只发文字提醒，能否收到提醒需要实际拨入测试。装上[打电话（实验）](docs/voice.zh-CN.md)后，打到这张 SIM 的电话会在 Telegram 上响，也可以给网关账号发消息，用这张卡打电话、发短信。
- 彩信只转发通知：发件人、大小和有效期。下载彩信内容需要这张卡的蜂窝数据，而蜂窝数据保持关闭。
- 盒子以普通 Telegram 账号的身份、通过非官方客户端登录，Telegram 可能限制这类账号。请用专门的账号，不要用你自己的，并妥善保管它的会话文件。
- 正式使用前，了解[断网、重启与换卡时的投递行为](docs/operations.zh-CN.md#断网重启与换卡)。

[开发资料](https://github.com/samuelncui/djisimbox/blob/main/.agents/README.md) · [MIT License](LICENSE)

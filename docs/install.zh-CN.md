# 安装到 Zero 2W

[English](install.md) · **简体中文**

## 准备

- microSD 卡装好 ARM64 [Armbian](https://armbian.com/boards/orangepizero2w)（Debian 13），配置能访问 Telegram 的 Wi-Fi，并能 SSH 登录板子。
- SIM 已激活且关闭 PIN 锁。USB0 接电源，USB1 用数据线连接 DJI 蜂窝模块。要接两个模块，见[接第二个模块](#接第二个模块)。
- 一个 Telegram 机器人：在 [@BotFather](https://t.me/BotFather) 创建，记下令牌。每位收件人先给机器人发任意一条消息，机器人才能给他们发消息。
- 只有[打电话（实验）](voice.zh-CN.md)需要：另一个专门用来打电话的 Telegram 账号，并开启两步验证。用它登录 [my.telegram.org](https://my.telegram.org)，在 API development tools 里建一个应用，记下 `api_id` 和 `api_hash`。每位收件人和这个账号互加联系人。

## 转换模块

出厂状态的 DJI 模块，Linux 认不出来。接上模块，运行 `lsusb`：

- `2c7c:0125`：已经转换过，直接安装。
- `2ca3:4006`：还是出厂状态，要转换一次：

  1. 先运行下面的安装命令，在末尾加上 ` -- --no-setup`。要先做这一步，是因为转换后的模块同时是一块网卡：安装器会设好规则让这块网卡保持关闭，不走 SIM 流量。
  2. 用 [modem/unlock.md](https://github.com/samuelncui/djisimbox/blob/main/modem/unlock.md) 里的工具转换模块。工具会先列出要改什么、把现有设置存成文件，再改写模块的设置并让它重启。这一步有让模块暂时枚举不出来的风险。转换后重启仍然有效。
  3. 运行 `sudo djisimbox setup`，进入下面说的引导。

## 安装

SSH 登录板子，运行这一条命令：

```sh
sudo bash -c "$(curl -fsSL https://raw.githubusercontent.com/samuelncui/djisimbox/main/install.sh)"
```

它会下载最新版本，先关闭 DJI 模块的 USB 网口（不走 SIM 流量），装好服务，然后进入引导：

1. 选择语言（中文或 English），通知文字也用这种语言。
2. 粘贴机器人令牌（不会显示）。
3. 回答是否设置打电话。打电话还需要[通话音频](voice.zh-CN.md#安装)，这条命令不会装。选是的话，输入这个账号的 `api_id` 和 `api_hash`，然后登录：手机号、Telegram 发到该账号 App 或短信里的验证码，以及两步验证密码。它们只在板子上使用、不会保存；登录状态保存在 `/var/lib/djisimbox/telegram-session.json`。
4. 列出识别到的每张 SIM（显示电话号码），给每张卡选收件人：从最近给机器人发过消息的人里选编号，或直接输入用户编号。列表里少了谁，请他现在给机器人发一条消息，再输入 `r` 刷新。

看到 `安装完成` 就好了。给 SIM 发一条短信，收件人会收到机器人发来的消息，下面带回复按钮。第一行是发件人和收到短信的卡：

```text
10000 → +8613800000000

测试短信
```

短信晚到时（和收到的时间相差 5 分钟以上，比如断网后补发），下面多一行原来的时间。

## 接第二个模块

Zero 2W 的 USB0（Type-C）出厂时只能供电，插上设备不会被识别。加一个设备树 overlay 可以把它变成第二个主机口，两个口各接一个模块：

1. 安装 overlay，然后关机：

   ```sh
   curl -fsSLO https://raw.githubusercontent.com/samuelncui/djisimbox/main/deploy/overlay/usb0-host.dts
   sudo armbian-add-overlay usb0-host.dts
   sudo poweroff
   ```

2. 两个 USB 口都被占用，所以改从 GPIO 排针的 5V 和 GND 供电。这两个引脚没有防反接保护：先在[板卡手册](http://www.orangepi.org/orangepiwiki/index.php/Orange_Pi_Zero_2W)里核对引脚位置，并使用能同时带动板子和两个模块的电源。
3. 接好两个模块后开机。`sudo mmcli -L` 会列出两个模块；运行 `sudo djisimbox setup` 给第二张卡选收件人。

要还原，从 `/boot/armbianEnv.txt` 的 `user_overlays` 一行里删掉 `usb0-host`，然后重启。

## 以后

- **升级**：再运行一次上面那条命令，配置会保留。
- **加卡、改收件人或语言、设置打电话**：运行 `sudo djisimbox setup` 重新走一遍引导；也可以在安装命令后加 `-- --setup`，升级的同时进入引导。
- **跳过引导（无人值守）**：把机器人令牌写在一个只有 root 能读的文件第一行，用选项直接给出语言和收件人，加 `--yes` 后不再提问：

  ```sh
  sudo bash -c "$(curl -fsSL https://raw.githubusercontent.com/samuelncui/djisimbox/main/install.sh)" -- \
    --language zh-CN --token-file /root/bot-token --route all=123456789 --yes
  ```

  `--route` 可以重复，写法是 `卡=用户编号`：卡可以是 ICCID、引导里显示的电话号码或 `all`（运行引导时已连接的所有卡），多个用户编号用逗号分隔，`-` 表示停止转发这张卡。只给部分选项、不加 `--yes` 时，只跳过对应的问题。要用这种方式设置打电话，再加 `--api-file`，文件里写 `TG_API_ID=...` 和 `TG_API_HASH=...` 两行；这个账号必须先交互登录过一次，因为登录时要输入验证码。
- **从 v0.2.0 升级**：收件人不再支持群组。配置的 `recipients` 里如果有群组（负数），安装器会停下，正在运行的版本不受影响；删掉这个编号，再运行一次命令。
- **从 v0.1.0 升级**：配置格式变了，安装器会进入引导。请准备好机器人令牌，并重新选择收件人；完成引导后服务才会启动。
- 列表里没有收件人，见[用户编号帮助](operations.zh-CN.md#取得-telegram-用户编号)；查看状态、日志或排查问题，见[日常使用](operations.zh-CN.md)。

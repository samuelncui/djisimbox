# 通话音频（实验）

[English](voice.md) · **简体中文**

DJI 模块的固件关掉了"通话声音走 USB"的标准指令，直接打开 USB 声卡只能录到静音。`--voice` 选项装的是补上这条声音通道的部分：模块每次接入时，板子自动往模块里加载一组运行时文件，之后板子就能通过一块 USB 声卡收发通话双方的声音（8 kHz 单声道）。

djisimbox 本身还不会接听、拨打或转接电话，来电仍然只发文字提醒。这一步只是把声音通道准备好。

已验证：固件 `QDC507GLEFM21_01.001.01.005` 的模块，接在 Orange Pi Zero 2W（Armbian / Debian 13）上，VoLTE 来电与拨出都能双向通话。其他固件需要自己验证。

## 前提：模块要先解锁一次

自动加载只对已经解锁过的模块有效。模块出厂状态下既没有 ADB 接口，也没有 USB 声卡接口，需要先通过 AT 口打开这两项，每个模块做一次，之后重启仍然有效。这一步会改动模块固件的配置，有让模块暂时枚举不出来的风险；统一解锁脚本与详细说明见仓库中的 [modem/unlock.md](https://github.com/samuelncui/djisimbox/blob/main/modem/unlock.md)。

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
- 加载脚本到 `/usr/local/sbin/djisimbox-voice-load`；
- udev 规则和 `djisimbox-voice-load.service`，模块一接入就触发加载。

模块内部的 `/tmp` 每次重启都会清空，所以每次接入都要重新加载一遍，这正是要自动化的原因。加载是幂等的：已经加载过的模块会跳过，没解锁的模块和其他型号会被忽略。

查看结果：

```sh
systemctl status djisimbox-voice-load
journalctl -u djisimbox-voice-load
```

成功时每个模块会打印 `runtime loaded` 或 `runtime already loaded`，最后一行是本次处理的模块数。

## 验证双向声音

运行时加载之后，板子上会多出一块 USB 声卡（`aplay -l` 里的 `EG25G-QDC507`）。模块内的声音路由要在**每通电话接通后**单独启动一次，挂断后关掉：

```sh
# 接通后，在模块里启动声音路由（card 号按 aplay -l 的实际结果替换）
adb shell '/tmp/mavo-pcm-bridge.armv7 --voice-route-session &'

# 录 6 秒对方的声音
arecord -D plughw:CARD=QDC507 -f S16_LE -r 8000 -c 1 -d 6 /tmp/rx.wav

# 放一段声音给对方听（同样是 8 kHz 单声道）
aplay -D plughw:CARD=QDC507 /tmp/tx.wav

# 挂断后关掉路由
adb shell '/tmp/mavo-pcm-bridge.armv7 --audio-disable'
```

这块声卡被读写过一次之后可能变哑，所以每通电话都要重新启动一次路由。录音断断续续时，给 `arecord`/`aplay` 加 `--buffer-size=8192 --period-size=1024`。

## 停用

```sh
sudo systemctl disable --now djisimbox-voice-load
sudo rm /etc/udev/rules.d/95-djisimbox-voice.rules /etc/systemd/system/djisimbox-voice-load.service
sudo rm -rf /usr/local/lib/djisimbox/voice /usr/local/sbin/djisimbox-voice-load
sudo systemctl daemon-reload && sudo udevadm control --reload
```

模块里加载的驱动在模块下次重启后自动消失。短信、彩信和来电提醒不受影响。

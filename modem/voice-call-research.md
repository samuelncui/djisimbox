# 通话方案：选型与结论

说明 SIM 卡的电话为什么经 Telegram 接到手机，以及模块取音和 Telegram 通话中需要知道的事实。用法见 [docs/voice.zh-CN.md](../docs/voice.zh-CN.md)，程序结构见 [.agents/architecture.md](../.agents/architecture.md)。

## 方案

电话分两段：模块把通话声音交给主机，主机再接到用户的手机。

- **模块到主机**：在模块里运行音频桥接程序，主机通过模块的 USB 声卡读写 8 kHz 单声道声音。呼叫控制和短信都走 ModemManager。
- **主机到手机**：一个 Telegram 用户账号给用户打一对一通话，手机上用官方 Telegram App 接听。机器人不能通话，只负责消息和命令。

| 方案 | 来电界面 | 需要什么 | 没有采用的原因 |
| --- | --- | --- | --- |
| **Telegram 用户账号（采用）** | 系统来电界面，显示账号名 | 一个专用 Telegram 账号 | — |
| 商业 SIP App | 系统来电界面，显示号码 | SIP 服务器能从公网访问，因为推送由厂商服务器代为注册 | 要把 SIP 端口开放到公网 |
| 自建 SIP 和推送 | 系统来电界面，显示号码 | Asterisk、Flexisip、自行签名的 iOS App | 要长期维护 App 签名和推送证书 |
| 网页软电话 | 没有铃声，只有一条消息 | 手机能访问的网页 | 容易漏接 |
| 运营商呼叫转移 | 普通来电 | 无 | 不能用这张卡拨出 |
| Wi-Fi 通话（只用 SIM 鉴权） | 取决于前端 | 运营商开放接入点 | 部分运营商没有公开的接入点 |
| 换用标准 EC25/EG25 模块 | 取决于前端 | 另购模块 | 不适用于 DJI 模块 |

iOS 只允许 App 通过 CallKit 显示来电，后台 App 必须由该 App 自己证书签发的 VoIP 推送唤醒。所以选择哪种方案，关键在于由谁来发这条推送；官方 Telegram App 由 Telegram 发。

## 模块取音

- DJI 固件去掉了 `AT+QPCMV` 的设置能力，这是 Quectel 标准的"通话声音走 USB"指令。只打开 USB 声卡时，通话中录到的是静音。
- 可行的做法是启用模块的 ADB 和 USB 声卡（[unlock.md](unlock.md)，每个模块一次），再加载三个运行时文件。文件来源、版本、支持的内核和校验值见 [runtime.manifest](../deploy/voice/runtime.manifest)，程序什么时候加载它们见[通话音频](../.agents/architecture.md#通话音频与电话网关实验)。
- 桥接程序要在一个保持打开的 ADB 会话里运行整通电话：放到后台启动时，ADB 会话一结束它就退出，电话接通但没有声音。
- 结束时在模块内给它发 SIGTERM，它会恢复音频路由。直接断开 ADB 会话会留下未恢复的路由。
- 每通电话重建一次路由。
- 不要给 DJI 模块刷标准 EG25 固件，公开资料中有因此无法启动的记录。

参考项目：[dji-voice-go](https://github.com/iniwex5/dji-voice-go)、[CellBridge](https://github.com/mccding/CellBridge)（均为 MIT）、[DJOneHubNative 的模块研究](https://github.com/cr-zhichen/DJOneHubNative/blob/main/docs/MODULE_RESEARCH.md)（非商业许可，只作参考）、[mdd-sim-gateway](https://github.com/MddIdd/mdd-sim-gateway/pull/158)。

## Telegram 通话

- 使用 [gotd/td](https://github.com/gotd/td) 的登录与信令、[pion](https://github.com/pion/webrtc) 的媒体传输和纯 Go 的 Opus，主程序不需要 cgo。gotd 的通话包需要按官方客户端的行为修正，改动见 [internal/tgcalls/README](../internal/tgcalls/README)。
- 双方能直连时走直连，否则走 Telegram 下发的标准 TURN 中继。没有实现 Telegram 自有的 reflector 中继。
- 通话媒体不支持代理。主机所在网络要能直接访问 Telegram，包括 UDP；否则需要能转发 UDP 的透明代理。
- 来电界面显示的是打电话账号的名字，协议里没有主叫号码字段，所以号码由机器人的提醒给出。
- iPhone 的地区设为中国大陆时，Telegram 不使用系统来电界面。
- 非官方客户端登录的账号可能被限制。应使用专用账号，会话文件等同于账号的完整登录。

## 许可边界

模块运行时包含没有公开源码的内核驱动，因此不放进仓库和发布包，由安装器从固定的上游提交下载并校验。

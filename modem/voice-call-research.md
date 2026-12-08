# 通话功能调研（2026-12-07）

目标：SIM 卡留在盒子里，用户在手机上能接听、拨打这张卡的电话。本文只有调研结论，还没有在本机硬件上做任何实验。"已确认"指有公开资料或本机命令结果支持；"未验证"指只有别人的说法或推断。

## 结论

整件事分两段，难点在第一段。

1. **模块到主机的通话声音**：DJI 模块的固件把标准的取声音指令裁掉了，但已有多个项目用"解锁模块 ADB + 往模块里装语音运行时"的办法拿到了声音，其中一个声称在 ARM64 Linux + 联通卡上实机通过。这一步要改模块配置，并且依赖三个不公开源码的文件，是整个方案能不能做的前提。
2. **主机到用户手机**：用一个 Telegram 用户账号打电话是可行的，有现成的库和参考项目；也可以用 SIP 软电话 App。两者共用第一段，可以先做一个、以后再加另一个。

建议顺序：先在一个模块上验证第一段（能录到对方声音、对方能听到播放的声音），通过后再做 Telegram 账号这一段。

## 第一段：模块的通话声音

### 已确认

- 这版固件上 `AT+QPCMV`（Quectel 标准的"通话声音走 USB"指令）只能查询、不能设置，各种写法都返回 `ERROR`；单独打开 USB 声卡后，通话中录到的全是零。多个来源一致：[mdd-sim-gateway PR #158](https://github.com/MddIdd/mdd-sim-gateway/pull/158)（2026-09-25，固件 `01.001.02.001`）、[DJOneHubNative 的模块研究](https://github.com/cr-zhichen/DJOneHubNative/blob/main/docs/MODULE_RESEARCH.md)、[Wuming 的拆解文章](https://wuming.si/blog/4088/)。
- 绕过办法（[dji-voice-go](https://github.com/iniwex5/dji-voice-go)、[CellBridge](https://github.com/mccding/CellBridge)、DJOneHub 系列的做法一致）：
  1. 用 `AT+QADBKEY?` 取 8 位挑战码，按公开算法算出应答后提交，解锁模块的 root ADB。只需做一次，重启后仍有效。
  2. 用 `AT+QCFG="usbcfg"` 打开 ADB 和 USB 声卡两个开关，模块重启后主机多出一个 ADB 接口和一块 USB 声卡。这个设置也是持久的。
  3. 模块每次开机后，通过 ADB 推送三个文件到模块内存盘并加载：`qdc507_aprv3.ko`、`qdc507_voice.ko`（内核模块）、`mavo-pcm-bridge.armv7`（桥接程序）。
  4. 每通电话接通后在模块里启动桥接程序（`--voice-route-session`），挂断后停掉。主机这边就是读写那块 USB 声卡，8 kHz 单声道。
- 运行时只支持模块内核 `3.18.44`（dji-voice-go 的代码里写死检查）。
- 三个运行时文件不在任何公开仓库里，两个内核模块没有公开源码。上游是 [moluncn/mavo](https://github.com/moluncn/mavo) 的固定提交 `0443dfdaf8aec086fd76ba2ee9152fd908114524`，路径 `Resources/ModuleVoice/`（已记录于 [runtime.manifest](../deploy/voice/runtime.manifest)），都是模块内部 Linux 用的 ARM 32 位文件：
  - `qdc507_aprv3.ko` → `3d82d3dec4f1e323201bba87156df9d41438e08314097353f2607f9117211d4a`
  - `qdc507_voice.ko` → `ed3821682d5309969a01c764192c83feff9669c61ef237c69475cd1619cf296c`
  - `mavo-pcm-bridge.armv7` → `88d47c15e61d1428a59c821fed804c2e6490e82859a085062f21966b58d167fc`
  - 注意：dji-voice-go 代码里记的哈希是旧的、对不上上游，以上面自算的为准。运行时版本 `qdc507-3.18.44-voice-20260712.5`，声卡名 `mdm9607-tomtom-i2s-snd-card`。
- 风险提示（来源同上）：`usbcfg` 里的 USB ID 写错会让模块"消失"，按原 ID 重写可恢复；**不要刷标准 EG25 固件**，有变砖记录。

### 未验证

- 常见固件版本包含 `01.001.01.005` 和 `01.001.02.001`，解锁后均需用 `uname -r` 确认模块内核是否为 `3.18.44`。
- 真实通话双向可听：CellBridge 的 README 说 2026-09-06 在 ARM64 Linux（飞牛 NAS）+ 联通卡上实机测试通过，这是最接近的开源组合；DJOneHubNative 的作者自己写明"双方实际可听仍待验证"。跨境漫游下走 VoLTE 的双向通话仍需按实际运营商与固件组合实测确认。
- CellBridge 记录的两个现象：USB 声卡被读写过一次后会变成无声，所以它每通电话前都重建一次桥接；通话中有 3～7 秒卡顿，加了缓冲后解决。

### 对现有程序的影响

- ModemManager 仍可负责短信和通话控制（它的 Voice 接口有拨号、接听、挂断、发送按键音），不需要像 CellBridge 那样独占 AT 口。
- 模块的 USB 组合变了以后要重新确认：蜂窝网口仍被 USB ID 规则关住、收发 0 字节。
- 主机要装 `adb`，并且保证只有本程序在用它。
- 通话按运营商的漫游语音资费计费，和主机流量无关。

## 第二段：怎么送到手机

| 方案 | 来电时手机怎么响 | 拨出怎么操作 | 需要什么 | 主要问题 |
| --- | --- | --- | --- | --- |
| **A. Telegram 用户账号** | Telegram 来电，和别人打给你一样 | 给这个账号发号码，它回拨给你并同时拨出 | 另一个 Telegram 账号（不是 bot）、`api_id`/`api_hash`、登录会话文件 | 没有拨号盘，按键音要靠发消息；非官方客户端登录用户账号有被限制的可能 |
| **B. SIP 软电话 App** | App 来电（iOS 要靠推送服务唤醒） | App 里直接拨号，有拨号盘和通话记录 | 手机装 App；手机和盒子之间要有 Tailscale/WireGuard，或把 SIP 暴露到公网 | iOS 的来电推送依赖第三方服务；多一个 App 和一条隧道 |
| C. 网页软电话 + bot 消息 | 只有一条 Telegram 消息，点链接进网页接听 | 网页上拨号 | 一个能从手机访问的网页 | 来电没有铃声，容易漏接；Telegram 内嵌网页能否用麦克风没有可靠资料 |

### A. Telegram 用户账号

- Bot 不能打电话，必须是用户账号。盒子里的 SIM 自己的号码就可以注册这个账号（验证码短信由盒子收），也可以另找号码；每张卡一个账号的话，来电显示的就是"哪张卡"。
- 库：[ntgcalls](https://github.com/pytgcalls/ntgcalls)，支持一对一通话，可直接喂原始音频。已用 PyPI 核对：稳定版 3.0.7，有 Linux ARM64 的安装包（板子可以直接装）；4.0 还在测试版。
- 可靠性：2026-09 有人报告拨出的通话四到五成连不上（[ntgcalls #70](https://github.com/pytgcalls/ntgcalls/issues/70)），维护者三天内修复，报告人复测 10/10 接通。修复在 3.0.0 正式版之前，3.0.7 应该已包含，要自己实测确认。
- 参考实现：[foobar26/tg2sip](https://github.com/foobar26/tg2sip)（Python，ntgcalls + Pyrogram + PJSIP），把 SIP 电话和 Telegram 一对一通话互相桥接，2026-11-27 还在发版。它只测过 x86，同一时间只支持一通电话。
- 流程设想：
  - 来电：模块振铃 → 账号呼叫用户，同时 bot 照旧发一条带来电号码的消息 → 用户接起后再接听蜂窝来电并接通声音；用户拒接或超时则不接听，照旧发未接提醒。
  - 去电：用户给账号发号码 → 账号呼叫用户 → 用户接起后拨出 → 接通声音。
  - 按键音：通话中给账号发数字，程序转成按键音发出。
- 风险：会话文件等同于账号的完整登录，要按密钥保管；Telegram 对自动化的用户账号没有保证，可能限制或封号；+86 号码能否顺利收到注册验证码没有核实。

### B. SIP 软电话

- CellBridge 就是这条路：Go 写的网关，自带一个最小的 SIP 服务，iPhone 上用 YakPhone，来电时网关请求 YakPhone 的推送服务把 App 唤醒，手机和网关之间走 Tailscale。MIT 许可，同一种模块、联通卡。
- 好处是体验接近原生电话：拨号盘、按键音、通话记录都有。
- 它直接占用 AT 口，和 ModemManager 冲突，默认只管一个模块；适合拿来**临时验证第一段的声音**，不适合直接和现有程序并存。

## 已排除

- **Wi-Fi 通话（只用 SIM 做鉴权、声音全走软件）**：[mdd-sim-gateway](https://github.com/MddIdd/mdd-sim-gateway) 是这个思路，可以完全绕开模块的声音问题。但联通的 Wi-Fi 通话只有个别省份小范围试点；本机查询 `epdg.epc.mnc001.mcc460.pub.3gppnetwork.org`（以及移动、电信对应的域名）都没有 DNS 记录，公网上没有可用的接入点。
- **运营商呼叫转移**：只能转来电，不能用这张卡拨出，国际转接按分钟计费。
- **换标准固件的模块**（标准 EC25/EG25 + asterisk-chan-quectel）：成熟、不用解锁，留作第一段失败时的备选；它在联通漫游下能否注册 VoLTE 同样没有验证。

## 开源范围

本项目是公开的 MIT 仓库。DJOneHub 系列是"非商业"许可，代码不能抄进来；dji-voice-go 和 CellBridge 是 MIT，可以参考。三个运行时文件没有再分发依据，不能放进仓库或发行包，只能让用户自己取得后放到指定位置。

## 操作流程与实机进度（已独立成文）

- 模块一次性四项解锁步骤与统一脚本见 [unlock.md](unlock.md)。
- 运行时自动加载与单通通话手动验证命令见 [../docs/voice.zh-CN.md](../docs/voice.zh-CN.md)。

---

# 完整通话方案调研（2026-12-09，iPhone 侧为重点）

目标：板子上的 SIM 卡能接电话、打电话、收短信、发短信；iPhone 上要"像真电话一样"。

## 一、iPhone 这一侧的硬约束（决定整个架构）

1. **iOS 不允许把来电塞进自带"电话"App。** 第三方来电只能由某个 App 通过 **CallKit** 显示系统级来电界面。所以"原生响铃"= 某个装在手机上的 App 在用 CallKit。
2. **App 在后台是睡着的**，来电必须靠 **PushKit VoIP 推送**唤醒。iOS 13 起 Apple 强制：收到 VoIP 推送后必须立刻向 CallKit 报告来电，否则系统杀掉 App。
3. **推送必须用那个 App 自己的证书签名。** 这一条决定了可选路线 —— 关键问题不是"用哪个 SIP 客户端"，而是**谁来发这条推送**。

由此只有三条路：

| 路线 | iPhone 侧 | 谁发推送 | 要暴露 Asterisk 到公网吗 | 成本 |
| --- | --- | --- | --- | --- |
| A Telegram | 官方 Telegram App | Telegram 自己 | 不需要 | 0 |
| B 商业 SIP 客户端 | Groundwire 等 | 厂商云（Acrobits SIPIS） | **需要** | 约 $10 一次性 |
| C 自建推送 | 自编译 Linphone | 自建 Flexisip（跑在板子上） | 不需要 | Apple 开发者 $99/年 |

### 路线 B 的致命问题（已查实）

Acrobits 的推送不是手机直连 PBX，而是他们的 **SIPIS 服务器代替你的账号注册到你的 PBX**，来电时再发推送。所以 **PBX 必须能从公网访问**，并且要放行 Acrobits 的 IP 段。他们的 FAQ 明确说：如果你的 SIP 账号需要 VPN 才能连，就只能退回"多任务保活"方案（不可靠）。FreePBX 论坛有人试 OpenVPN，推送失败，原因正是 SIPIS 没有你的 VPN 证书、无法代注册。

→ 结论：路线 B 要把 SIP 端口开到公网。SIP 是被扫描攻击最密集的服务之一，这个代价不小。

### 路线 C 为什么能避开暴露（关键洞察）

推送**只负责把 App 叫醒**，之后 SIP 信令和语音可以走别的通道。Flexisip 的"push gateway"模式可以跑在板子上，坐在 Asterisk 前面：来电时它扣住 INVITE，**向外**连 Apple 的推送服务发 PushKit，手机醒来后**通过 Tailscale** 连回板子应答。整条链路没有任何入向端口暴露在公网。

代价：Linphone 官方 App 的推送证书不可能给你，所以必须用自己的 bundle ID 和 VoIP 推送证书（App ID 以 `.voip` 结尾）自己编译一份 Linphone，需要 Apple 开发者账号，且要定期重新签名。

## 二、模块这一侧（已查实，有现成的成熟方案）

1. **UAC 是 Quectel 官方推荐的路线。** 官方论坛说老的"串口 PCM 语音"已经不再维护，推荐改用 UAC（模块枚举成 USB 声卡）。我们现在走的正是 UAC。
2. **`asterisk-chan-quectel` 已经支持 UAC。** `IchthysMaranatha` 这个 fork 有 `quec_uac=1` 选项，有人报告在 **EG25-G + Asterisk 22** 上双向语音稳定可用。它自带呼叫控制、短信收发、来电号码、多模块支持 —— 等于把 SIM 变成 Asterisk 的一条普通线路。
3. **我遇到的"声卡用过一次就哑"是这个社区的已知问题**，他们的修法是挂断时发 `AT+QPCMV=0` 把 PCM 会话关掉。这和我现在每通电话用 `--audio-disable` 回滚路由是同一个思路 —— 说明我的做法方向对。
4. **唯一的拦路石**：chan_quectel 的 UAC 模式靠 `AT+QPCMV=1,2` / `AT+QPCMV=0` 开关音频路由，而**我们这版固件把 QPCMV 整个禁掉了**。我没找到任何"QPCMV 不可用但 chan_quectel 还能走 UAC"的现成做法。
   → 需要改 chan_quectel：把它调用 QPCMV 的那两处换成调用我们的桥接程序（`--voice-route-session` / `--audio-disable`）。改动位置明确、范围小，但必须做。
5. 另一条已查实的事实：`AT+QCFG="usbcfg"` 是持久的，而音频路由只在模块本次开机有效、每次启动要重下 —— 和我们看到的"模块重启后要重新加载运行时"完全一致。

## 三、推荐方案

```
iPhone：自编译 Linphone（自己的 bundle ID + VoIP 推送证书）+ Tailscale 常开
   ↑ PushKit（板子 → Apple → iPhone，纯出向）
   ↕ SIP 信令 / RTP 走 Tailscale
板子：Flexisip（推送网关）→ Asterisk → chan_quectel（UAC，需打补丁）→ 模块 → SIM
                                      └→ 短信收发
短信：继续用现有的 djisimbox Telegram 转发（收），再加一个发送命令
```

理由：原生 CallKit 来电、iOS 原生通话记录、可以从通讯录直接拨号、在外面用蜂窝也能接；全链路没有入向暴露，语音不经过第三方；模块侧用维护中的驱动而不是我手搓的脚本。

**分阶段，每一阶段单独可用：**

- **阶段 1：板子上跑 Asterisk + chan_quectel（打补丁）。** 先用局域网里的桌面软电话测（App 在前台不需要推送），把"SIM 当成一条 SIP 线路"这件事打通，短信收发也一起落到这里。这一阶段和前端选哪个无关，是共同基础。
- **阶段 2：决定 iPhone 的唤醒机制。** 走路线 C（自建 Flexisip + 自编译 Linphone），或先用路线 A 过渡。
- **阶段 3：收尾。** 两个模块、两张卡的路由；短信发送；通话记录。

## 四、务实的备选：路线 A（Telegram）

> 本节是初版判断，完整路径、更正和对比见第八节，以第八节为准。

如果不想掏 Apple 开发者账号、也不想编译 App：板子跑 TDLib（信令）+ ntgcalls（媒体，LGPL-3.0），用一个 Telegram 账号做前端。打进来的电话 → Telegram 呼叫你的账号 → iPhone 上**照样是原生来电界面**（Telegram 官方 iOS 客户端里有 `CallKitIntegration.swift`，确实接了 CallKit）。要打电话就给它发个号码，它回拨你同时拨出。

优点：零成本、零暴露、不用 Asterisk、在任何网络下都能用。
缺点：它是"一通 Telegram 通话"而不是"一通电话"，没有 iOS 原生通话记录；依赖 Telegram，且用户账号跑自动化有 ToS 风险。

## 五、下一步要验证的（按顺序，都很便宜）

1. 读 chan_quectel 源码，确认它调用 QPCMV 的位置，以及能不能干净地替换成我们的桥接程序。**这是整个方案成不成的关键。**
2. 在板子上装 Asterisk + 打补丁的 chan_quectel，用局域网软电话打通一通真实电话。
3. 确认 Flexisip 能跑在这块板子上（ARM64、内存占用），以及它和 Asterisk 的对接。
4. 自编译 Linphone 的 iOS 流程核实一遍（找到的那篇实践记录是 Android 的，iOS 的证书和 `.voip` App ID 细节要单独确认）。

## 六、尚未证实的部分（不要当结论用）

- Groundwire 必须公网可达：来自 Acrobits 官方 FAQ 和论坛报告，没有自己实测。
- Flexisip + 自编译客户端：找到的实践记录是 Android 的；iOS 侧的证书流程需要单独确认。
- chan_quectel 在 EG25-G 上 UAC 可用：社区报告，不是实测；而且那些人的固件没有禁用 QPCMV。


## 七、"现成 App + 免费"路线的查实结果（2026-12-09 第二轮）

前提拆分（用户的思路，正确）：**响铃用现成 App，拨号不必在那个 App 里** —— 拨号可以走 Telegram bot、网页或 iOS 快捷指令。这样 iPhone 侧不用编译、不用开发者账号。

### 已排除：官方 Linphone 配自己的 SIP 服务器

Linphone 开发者明确说不会把他们的推送标识给第三方，官方 App 只对 sip.linphone.org 账号收推送。要么 fork 自己签名，要么用他们托管的 Flexisip 推送网关（那就不是自建了）。
邮件列表里有人提过"把来电转发到一个 sip.linphone.org 地址，让推送打在那个账号上"，**没有任何确认**，当成未验证。

### 候选：Siperb Mobile（免费 App + 免费推送 + CallKit）

读了他们的 KB。确实的部分：
- iOS 用 **PushKit**，唤醒后"surfaces a native CallKit call interface"。
- **免费档就包含推送**："Siperb is free for personal use"、"£0 free forever"，功能表里 Mobile Push Notifications 是勾选。英国公司 SIPERB (LTD)。
- 媒体：关掉转码时"audio flows directly between the device and your PBX"；开转码则走他们的 RTPEngine，"the media will flow over our network"。

**问题：他们自己的文档互相矛盾，而且证据偏向"需要公网暴露"。**
- 推送页面说 INVITE 是出向的："Your PBX sends the SIP INVITE to Siperb's proxy."
- 但 Connections 和 Asterisk 页面描述的是反方向：连接类型叫 "Outbound Registration"，"Siperb will attempt to register the softphone with your Asterisk server via UDP"，并且"you are required to open your firewall to accept registration messages from our SBC"。
- 推送页面的配置步骤是"enter your PBX's SIP credentials: host, extension number, and password" —— 这是 Acrobits SIPIS 的同一个模型（他们代替你注册）。
- 还有一句："Your PBX must accept SIP registration from Siperb's proxy IP addresses."
- 有一个 "Inbound Registration" 模式号称不用开端口（REGISTER 从你网内发出），但**没有任何页面说它和推送兼容**，而且 Connections 页面说"Calls are only routed via connections if you are using Proxy Registration Mode"。

→ 结论：大概率和 Groundwire 撞同一道墙（Asterisk 要公网可达），另外还要把 PBX 分机的凭据交给第三方，开转码时语音也过他们的网络。
→ **一个便宜的实验可以推翻这个结论**：免费注册一个、按 Asterisk 那篇加一个 Connection，看它实际往哪个方向连。如果推送页面说的"PBX 出向发 INVITE"是真的，这条路就成立且免费。

### 推荐（免费路线）：Telegram 做前端

完整路径、可行性和与其他方案的对比见下面第八节，以第八节为准。

### 拨号界面（和选哪条路无关）

- Telegram bot 发号码，最省事，和现有的短信 bot 同一个入口；
- 板子上开一个小页面 + iOS 快捷指令放到桌面，经 Tailscale 访问，一键"拨给某人"；
- 两个可以同时存在。

## 八、Telegram 用户账号方案：完整路径与可行性（2026-12-09 第三轮）

结论：**可行，而且每一段都有已确认的现成部件，没有已知的硬拦路石。** 剩下的未知都要靠实测：账号风控、板子上的 CPU 与稳定性、网络（见下）。

### 链路分段与现状

| 环节 | 做法 | 现状 |
| --- | --- | --- |
| 模块声音 | 运行时自动加载；每通电话接通后启路由、挂断后关 | 已在一个模块上双向实测通过；第二个模块已解锁、运行时已加载，尚未打过电话 |
| 呼叫控制 | ModemManager 的 Voice/Call 接口：来电、接听、挂断、拨号、按键音 | djisimbox 已经只读监听来电；接听/拨号接口现成，本机未调用过 |
| Telegram 信令 | 一个 Telegram **用户账号**（bot 不能打电话） | 现成库，见下 |
| Telegram 媒体 | ntgcalls 一对一通话 | 现成，见下 |
| 声音对接 | ntgcalls 直接开 ALSA 声卡，或程序自己读写声卡、每 10 ms 喂一帧 | 两种都有现成接口 |
| 编排 | 来电/去电状态机，两边挂断联动，每通电话重建模块路由 | 要写，主要工作量 |
| 网络 | MTProto 可以走代理；通话媒体不支持代理 | 板子能直连 Telegram 就没问题；不能直连要透明代理（见下） |

### Telegram 一侧（已用源码、PyPI 核对，ntgcalls v3.0.7、py-tgcalls 3.0.1）

- **一对一通话两个方向都支持**（v1.2.0 起）：`create_p2p_call` / `init_exchange` / `exchange_keys` / `connect_p2p`；py-tgcalls 的 `play(user_id, ...)` 对方未呼叫时是拨出，有来电时是接听（`methods/internal/connect_call.py`）。最新稳定版 ntgcalls 3.0.7（2026-11-12），py-tgcalls 3.0.1（2026-11-15）。
- **实时双向原始声音**：
  - 发：`MediaSource::External` + `send_external_frame`（py-tgcalls `send_frame`）；
  - 收：`on_frames` 回调拿到对方解码后的 PCM；
  - 帧长固定 10 ms、16 位（`audio_sink.cpp`）。接收端会重采样到你设定的采样率；发送端 8 kHz 没有被拒绝的代码，但没人实测过，**稳妥做法是自己重采样到 48 kHz**（tg2sip 就是 48 kHz 单声道，已跑通）。
  - 另有 `MediaSource::Device`：Linux 上有 PulseAudio 用 PulseAudio，否则直接 `snd_pcm_open` 打开 ALSA 设备（`alsa_device_module.cpp`）——理论上可以直接把模块声卡交给它，连搬运代码都不用写。能否传 `plughw:CARD=QDC507` 这种设备名、以及和"每通电话先启路由"的时序配合，要实测；不行就退回 External。
- **ARM64**：PyPI 有 `manylinux_2_28_aarch64` 轮子（板子 Debian 13 满足），GitHub release 也有 arm64 动态/静态库。
- **Go**：ntgcalls 仓库 `examples/go` 用 cgo 包了 C 接口，含发起/接听一对一通话，MTProto 用 `mtgo`。主程序现在是无 cgo 的静态编译，用 Go 意味着这个组件要单独带 cgo 和动态库。
- **MTProto 客户端**：py-tgcalls 3.0.1 只认 `pyrogram`（实际是 `pyrogrammod` 分支）和 `telethon`；原版 Pyrogram 已归档（最后发版 2023-04），Hydrogram 支持已于 2026-06 移除。选 **Telethon**（1.46.0，2026-11-17）或 PyrogramMod。
- **参考实现** tg2sip：SIP↔Telegram 双向都支持，48 kHz、10 ms 帧经 `send_external_frame` 发、`on_frames` 收；限制是同一时间只处理一通电话，Dockerfile 只考虑了 x86。

### iPhone 一侧（已从 Telegram iOS 源码 `CallKitIntegration.swift` 确认）

- `isAvailable` 在 `Locale.current.regionCode == "cn"` 时返回 false：**iPhone 地区设成中国就没有系统来电界面**，只剩普通通知。
- 来电界面显示 `displayTitle`，即这个网关账号在你 Telegram 里显示的名字，**不是真实来电号码**。号码靠同时到达的来电提醒消息（djisimbox 已经在发）。每通电话前把网关账号改名成来电号码，理论上能让来电界面直接显示号码，未验证（你的 Telegram 里若把它存成联系人，本地名字会盖过去）。
- 源码没有关掉 `includesCallsInRecents`，按默认会进系统"电话"App 的最近通话，显示为网关账号（以实机为准）。第七节写的"没有 iOS 原生通话记录"不准确。从最近通话点回去，是给网关账号打 Telegram 电话——可以约定成"回拨最近一个来电"。

### 网络（关键前提）

- ntgcalls 的通话媒体**不支持任何代理**（3.0.7 与 4.0 beta 源码里都没有）；它会走 UDP，也会用 Telegram 中继的 TCP 作为后备。对方在蜂窝网络时常常不允许 P2P，只走中继。
- 板子能直连 Telegram：没有问题。
- 板子放在不能直连 Telegram 的网络里：现在规划的"本机 HTTP 代理"只够信令，不够通话。需要 **TUN 模式的透明代理**，把发往 Telegram 地址段的 UDP 和 TCP 都转出去，出口节点要支持 UDP。这一条不满足，方案在那个部署下不成立。

### 流程设计

- **来电**：模块振铃 → 网关账号呼叫你，同时照旧发来电提醒（带号码）→ 你接起 → 接听蜂窝来电 → 启模块路由 → 声音接通。你拒接或超时 → 不接听，照旧是未接提醒。任何一边挂断 → 挂另一边、关路由。
- **去电**：给网关账号（或现有 bot）发 `/call 号码`（快捷指令也能发）→ 网关呼叫你 → 你接起 → 拨出 → 接通。等待接通期间你听到的回铃音，取决于模块是否转出网络的早期媒体，不转就由程序自己放回铃音。
- **按键音**：通话中发数字消息 → ModemManager 发 DTMF。
- **两张卡**：一个 Telegram 账号同一时间只能有一通电话。两张卡各配一个网关账号（来电界面直接区分是哪张卡），或者共用一个账号、第二通来电只发提醒。
- **短信**：收继续走 djisimbox；发短信加一个命令（ModemManager Messaging 接口）。

### 与其他方案对比

| | Telegram 用户账号 | 自建 SIP（Asterisk + Flexisip + 自编译 Linphone） | 商业 SIP App（Groundwire；Siperb 待实验） | 运营商呼叫转移 |
| --- | --- | --- | --- | --- |
| 来电界面 | 系统来电界面（经 Telegram），显示网关账号名 | 系统来电界面，显示真实号码 | 同左 | 真正的电话 |
| 拨出 | 发号码，网关回拨你 | App 拨号盘、通讯录 | App 拨号盘 | 不能用这张卡拨出 |
| 费用 | 0 | Apple 开发者 $99/年 | 约 $10 一次性 / 免费 | 国际转接按分钟计费 |
| 公网暴露 | 无 | 无（走 Tailscale） | SIP 要开到公网（Siperb 未定） | 无 |
| 和现有 djisimbox 的关系 | 并存：都经 ModemManager | chan_quectel 直接打开 AT 口，和 ModemManager 抢口，短信也得改走 Asterisk | 同左 | 无关 |
| 模块侧拦路石 | 无，直接用已验证的声音链路 | chan_quectel 依赖被禁的 QPCMV，要打补丁 | 同左 | 无 |
| 主要风险 | 账号被限制或封；依赖 Telegram 与其网络可达 | iOS 编译、签名、证书的长期维护 | 分机凭据交给第三方 | 费用 |

### 风险细节

- 账号风控：多个第三方库的文档转述 Telegram 的说法——用非官方客户端注册或登录的账号会被自动"观察"，没有违规也可能被封；2026-04 起 Telegram 还会在对方资料页标注"使用非官方客户端"。缓解：在官方 App 里注册并正常使用一段时间后再交给程序登录；调用量很低（只在有电话时）。会话文件等于账号的完整登录，按密钥保管。
- 注册号码：可以用盒子里那张 SIM 的号码，验证码短信由 djisimbox 转发过来；能否顺利收到要试。

### 实施顺序（每一步都能单独验证）

1. **Telegram 一侧的最小原型**（不碰模块）：板子上用 Telethon + py-tgcalls 呼叫你的账号，放一段测试音、录你的声音。验证 ARM64 包、CPU、网络和 iPhone 来电界面。
2. **接上模块**：一通真实来电走完"振铃 → Telegram 呼叫 → 接听 → 双向声音 → 挂断联动"。先试 Device 模式，不行用 External。
3. **去电、按键音、拒接/超时回退**，以及两张卡的路由。
4. **产品化**：常驻 systemd 服务、安装器选项、公开文档；到这一步再决定用 Python 还是 Go（cgo）。

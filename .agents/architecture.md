# 架构与投递语义

DJI SIM Box 独立运行在 Linux 主机上。USB modem 与 ModemManager 负责蜂窝接收和协议处理，Go 进程通过系统 D-Bus 读取事件，经主机网络向 Telegram 投递；运行时无需共享文件系统或远端数据库。

```mermaid
flowchart LR
    M["USB modem：保留短信原件"] --> MM["ModemManager / system D-Bus"]
    MM --> A["Linux 主机上的 Go 进程"]
    A <--> Q["有界 RAM 队列"]
    A --> W["主机网络"] --> T["按 ICCID 选择的 Telegram 目标"]
    T --> ACK["全部目标的全部分段成功"] --> D["删除 modem 短信原件"]
```

## 组件与事实归属

| 组件 | 职责 |
| --- | --- |
| `internal/modem` | 发现 modem/SIM，接收完整短信、彩信通知（WAP Push 中的 M-Notification.ind，只取发件人、主题、大小和有效期）和被动来电事件，确认原件释放；ModemManager 负责协议与多段短信组装。通话控制（拨号、接听、挂断、按键音、读取状态、删除已结束通话）供电话网关使用。 |
| `internal/voice` | 按 USB 设备路径把模块配对到 ADB transport 与主机声卡；启停模块内声音路由；用 `arecord`/`aplay` 读写 8 kHz 单声道 PCM。 |
| `internal/assistant` | 用 Gemini Live（WebSocket）和来电的人对话：固定的开头说明加机主写的规则，8 kHz 声音进、24 kHz 声音降到 8 kHz 出；把模型的转接、挂断信号和「说了再见却没发信号」统一成事件。来意还没问的转接在这里就退回去。不决定电话怎么处理。 |
| `internal/config` | 严格 YAML（拒绝未知字段、重复键和多余文档）、私有凭据（必需的机器人令牌、可选的打电话账号 API 凭据）、会话文件位置和 ICCID 到收件人（Telegram 用户编号，不支持群组和频道）的显式映射。ICCID 第七位起可以有字母 A–F，统一成大写，与 ModemManager 一致。SIM 在消息里用电话号码标记：配置了 `name` 用 `name`，否则用 SIM 报告的本机号码，SIM 报不出来时用路由里配置的 `number`，都没有才用 ICCID 尾号（`config.Route.Label`）；回复消息时按这个标记找回 SIM，所以几张卡重名时在名字后加上 ICCID 尾号；很多 SIM 不存本机号码，引导会为这类卡询问号码。 |
| `internal/queue` | 来源身份、首次分配的收件人、有序分段、容量、重试和完成状态，全部保存在内存。 |
| `internal/telegram` | 纯文本格式（中文/英文，由配置的 `language` 选择）、Unicode 安全分段，以及通知下的按钮和从通知读回号码；机器人（Bot API）发消息、带按钮、长轮询接收私聊消息和按钮点击，收不到更新时写日志；可选的打电话用户账号（MTProto，gotd/td）保持常驻连接承载通话，断开后自行重连；有界请求和脱敏错误分类；为引导提供机器人最近聊天列表和账号登录。 |
| `internal/tgcalls` | Telegram 一对一通话（tgcalls V2 信令 + pion 传输），拷自 gotd/td v0.179.0 并按 tgcalls 行为修正，只协商音频；改动见包内 `README`。 |
| `internal/setup` | `djisimbox setup` 交互引导：选语言、机器人令牌，可选的打电话账号（API 凭据与登录，验证码与两步验证密码只在本进程使用），等所有模块启动完、从最近给机器人发过消息的人中为每张已连接 SIM 选收件人（读取期间暂停服务，以免服务先取走这些消息；`r` 刷新列表），指出没有 SIM 或还是出厂状态的模块，生成带注释的配置并原子写入；会话文件交给服务用户。安装器首次安装时调用。 |
| `internal/app` | 协调接收、独立投递循环，以及机器人轮询、打电话账号连接和电话网关等任务，网络等待不阻塞接收。 |
| `cmd/djisimbox` | 生命周期、tmpfs 检查、单实例锁及私有状态 socket。 |

主要的直接 Go 依赖为 `github.com/godbus/dbus/v5`、`go.yaml.in/yaml/v3`、`github.com/gotd/td` 和 `github.com/coder/websocket`，完整列表见 `go.mod`/`go.sum`；程序没有短信数据库。唯一写盘的运行状态是打电话账号的会话文件（默认 `/var/lib/djisimbox/telegram-session.json`，由 systemd `StateDirectory` 提供），每次连上 Telegram 都会重写，用整体替换（`internal/atomicfile`），断电时不会写坏。

## 短信生命周期

1. 先订阅事件，再读取启动快照；modem 事件、投递完成会触发重新核对，另有每分钟兜底检查。新短信事件几乎立即触发核对，只读短信；其他事件等 200 毫秒，合并成批的属性变化。
2. 读取接收 SIM 的 ICCID。未知身份或没有路由的通知不选收件人，短信原件保留。
3. 只接纳完整的入站 SMS-DELIVER 文本和彩信通知。彩信内容需经 SIM 的蜂窝数据从运营商服务器下载，程序不下载。未完成的多段短信等待缺失分段，从本进程首次看到它不完整起，满 1 分钟让 ModemManager 停用再启用模块一次，重新列出存着的短信（ModemManager 1.24.0 读上一段时会丢掉下一段的到达通知，见 `internal/modem/messages.go` 的 `rereadAfter`；这样会重建所有短信对象，所以要等模块上没有待投递的短信、没有通话、也没有正在发送的短信），满 1 小时通知收件人一次，满 24 小时仍不完整则删除（ModemManager 不提供已收分段的文本；短信时间戳是网络收下它的时间，迟到的短信可能仍在到达，所以不用它计时；例外是通知时发送时间已超过一天的，通知会说它是旧短信的残留，送达后就删除：网络把一段送了两次时，ModemManager 拼好短信并删除后，多出的那段仍留在模块里，下次重新列出短信时看起来像一条新的不完整短信）；外发与其他二进制对象留在 modem；送达回执读完即删。
4. 首次接纳时固定收件人和文本分段。第一行写「对方 → 卡」，来电和彩信在前面加上名称；时间要到发送时才决定写不写：与当前时间相差 5 分钟以上才加一行（`telegram.AddTime`），因为 Telegram 自己显示发送时间，只有断网或停机后补发的才需要。目标之间独立推进，同一条通知在各目标内按分段顺序发送。
5. 网络错误、超时和限流退避重试，间隔最长 15 秒，重试的短信排在后来的前面；Telegram 完全没有回应时，换别的消息也发不出去，所以整个账号一起等。Telegram 永久失败保留原件并等待修复。`FLOOD_WAIT` 按整个账号暂停发送，单个聊天另有间隔；筛选受节流的目标后再限制每批数量，让其他收件人继续投递。
6. 全部目标的全部分段成功后，请求删除 modem 原件。删除成功，或之后同一 modem、SIM 与 D-Bus owner 的有效快照证实原件已消失，才释放队列。删除响应丢失时，先在 RAM 中保留待确认状态。

来源键包含主机启动身份、ModemManager 的唯一 D-Bus owner、modem/消息对象路径及 SIM。它只区分对象生命周期，不按号码、时间或正文做全局去重。未知时间保持缺失。

每个 modem 存有短信期间需固定 SIM：短信接口没有历史接收 ICCID。换卡前排空原件，避免把旧短信归给新卡。多个同时在线 modem 可各自固定 SIM，仍需完成硬件验收。

重启清空内存投递记录；未删除原件会重新读取，可能再次发给已成功的目标。丢失 Telegram 响应、ModemManager 更换 owner 也可能导致重复。该行为依赖 modem 保留原件，无法保证只投递一次或无限等待断网。modem 消失、SIM 身份变化或 ModemManager owner 变化会让进程退出，由 systemd 重启并重建队列；ModemManager 停着时进程照常运行，等它回来。

## 来电通知

通过 [Voice](https://www.freedesktop.org/software/ModemManager/doc/latest/ModemManager/gdbus-org.freedesktop.ModemManager1.Modem.Voice.html) 的 `Calls` 和 [Call](https://www.freedesktop.org/software/ModemManager/doc/latest/ModemManager/gdbus-org.freedesktop.ModemManager1.Call.html) 只读属性，明确观察到入站响铃或呼叫等待时生成通知。通知复用 SIM 路由、内存预算与重试；号码缺失时显示未知，时间取首次本地观察，后续属性变化不改写该条通知。

ModemManager 可能先报响铃、随后才补上号码，所以来电要等那 200 毫秒再读。

成功确认仅改变 RAM，通知本身不控制呼叫；来电结束后从 ModemManager 的列表里删除，否则会一直留到它重启，每次核对都要再读一遍。已确认的活动呼叫保留去重状态，终止或确认消失后释放。已入队通知可在响铃结束后继续投递，短信与来电读取失败各自处理。

来电没有可恢复原件。停机、未观察到的短呼叫、满队列拒绝后呼叫结束或进程重启都可能丢失通知；响铃中重启可能重复。接听、拨打与声音见[电话网关](#电话网关)。

## 内存、日志与主机保护

默认最多 10000 条活动通知及 16 MiB 逻辑内容预算。预算包含原文、元数据、渲染分段和固定开销，不是 Go 堆内存上限。队列满时短信留在 modem；实际可用容量还受 modem 存储限制。

运行锁和 socket 位于 tmpfs `/run/djisimbox`；程序拒绝其他文件系统，不创建队列快照或重试文件。状态 socket 为 `0600`，只提供数量与预算。静态配置、凭据和 binary 是安装文件。

systemd 单元使用专用账户、只读系统目录、无 capabilities、禁用服务 swap 和 core dump。日志命名空间使用容量受限的 volatile journal，关闭转发，配套 drop-in 清除持久 `LogsDirectory`。这些约束覆盖本服务及其日志；主机系统与 modem 固件仍有各自的存储行为。

部署阶段先保护蜂窝主机网口。networkd 按 USB `2c7c:0125` 保持接口关闭并阻止地址配置；应用同时检查该身份和 ModemManager 报告的网口。程序不会创建或连接数据 bearer，必要的 modem 启用用于接收注册。Polkit 授予专用账户 `Messaging` 和 `Device.Control` 权限，粒度大于程序实际使用的接收、原件删除与模块启用操作。

主机保护无法限制固件内部 IMS 流量，不能作为免漫游费用保证。[ModemManager 的 LTE 连接说明](https://modemmanager.org/docs/modemmanager/ip-connectivity-setup-in-lte-modems/)区分模块注册、初始 bearer 与主机数据路径。

## 通话音频与电话网关（实验）

模块固件移除了 `AT+QPCMV`/`AT+QDAI`，通话音频无法用标准方式接到 USB。`install.sh --voice` 安装的部分补上这条通道：程序把三个运行时文件推进模块并加载驱动，之后主机获得一块 8 kHz 单声道 USB 声卡。由于运行时文件没有公开源码和再分发许可，仓库只在 `deploy/voice/runtime.manifest` 记录来源提交与 SHA-256，由安装器下载并校验；安装前提（模块需先完成一次性解锁）见[打电话](../docs/voice.zh-CN.md)，具体解锁脚本与操作说明见 [modem/unlock.md](../modem/unlock.md)。

事实归属：模块内核版本和驱动加载状态由模块自身报告，程序（`internal/voice`）只读取不缓存。模块、ADB transport 与主机声卡按 ModemManager 报告的 USB 设备路径配对，每通电话现查。模块 `/tmp` 随模块重启清空，所以网关启动时和之后每 15 秒检查每个模块（通话期间不查，免得和通话声音争用 USB），缺运行时就加载（本地与模块内两次 SHA-256 校验，跳过未解锁模块与不匹配的内核）。ADB 服务端需要 root 访问模块的 USB 接口，由 `djisimbox-adb.service` 常驻、只监听回环端口；djisimbox 以服务用户身份连接它。每通电话接通后启动模块内声音路由、挂断后关闭，声卡用 `arecord`/`aplay` 读写。

已知限制：模块重新枚举时服务按原有设计重启以重建内存队列，正在进行的通话会断开。

### 电话网关

电话网关是 djisimbox 的一部分：同一个程序、同一个服务、同一份配置，不做独立工具。它把 SIM 卡的电话接到用户的 Telegram：来电时呼叫用户，接通后桥接模块声卡与 Telegram 通话；拨出由用户通过机器人触发。

分工：**机器人**负责所有文字消息和操作——短信、彩信、来电提醒、通话记录都由它发，命令、按钮点击和回复都发给它；**用户账号**只负责打 Telegram 电话（机器人不能通话）。理由：按钮、命令菜单只有机器人能用；自动发消息交给机器人是 Telegram 认可的方式，用户账号只在通话时活动，被风控的风险更低；只要短信的人可以不配用户账号（此时网关只处理不需要通话的命令，如 `/sms`、回短信）。其他程序可以用同一个机器人发消息，但不能读取更新：djisimbox 独占 `getUpdates`。实现全程纯 Go（gotd/td 做信令与一对一通话、pion 做传输、go-opus 做编解码），主程序保持无 cgo 的静态编译。方案对比与结论见 [modem/voice-call-research.md](../modem/voice-call-research.md)；通话代码在 `internal/tgcalls`、`internal/voice` 与 `internal/gateway`。

已定的行为：

- 一个账号同时只能有一通 Telegram 通话，所以同一时间只处理一通电话；忙时其他来电只发文字提醒。
- 来电时机器人发带号码的文字提醒，用户账号同时呼叫这张卡路由里的第一个收件人，不等提醒送达，所以偶尔电话先到。Telegram 通话没有主叫号码字段，来电界面显示的是打电话账号；不靠改账号名显示号码。
- 可选的打电话账号不影响短信：断网时客户端几秒内自行重试，恢复后接着用；其他暂时性错误隔 5 秒到 1 分钟重建连接，间隔逐步拉长。被 Telegram 拒绝（登出、封禁）时只停用打电话，由机器人通知每位收件人，其余任务照常；服务每次启动都会重新检查，仍被拒绝就再通知一次。重新登录走 `djisimbox setup`，它会重启服务。
- 打不通收件人的 Telegram 时把原因告诉他（没有互加联系人、隐私设置、账号登出或离线、声音连不上），来电记为未能接通；通话中再有 Telegram 来电一律拒接，不影响当前通话。
- 路由里写了 `calls: false` 的卡不参与打电话：来电只发文字提醒，不接听、不挂断，也不占用通话；不能用它拨出或回拨，通知下只有「回短信」。它的来电同样取代「最近一个来电」，让回拨落空，而不是拨给更早的人。
- 收件人拒接则挂断手机来电；未接时不接听，对方挂断时一并取消 Telegram 呼叫。每通电话结束发一条通话记录（已接/未接/已拒、号码、卡、时长）。
- 拨出：收件人给机器人发 `/call 号码` 或直接发号码，打电话账号先呼叫他，接起后才拨出并放回铃音。收件人直接打给打电话账号，表示回拨最近一个来电。
- 带号码的通知和通话记录下有「回拨」「回短信」按钮（没配打电话时只有「回短信」）；「回短信」用强制回复提示输入内容。分享通讯录联系人等于 `/call` 这个号码。回复通知：回复 `/call` 即回拨，回复其他文字即作为短信发给这个号码，都用通知里那张卡。号码和卡从按钮所在或被回复的消息文字里读回（`telegram.ParseHeader`），不在本地另存映射，服务重启后照样可用。
- 发起电话或短信而没有指定卡时，如果这个人有几张卡能用，先用按钮问用哪张，不替他选；只有一张时不问。打电话只列出没有关掉通话的卡。按钮带着 ICCID，号码写在提问里，点击时再核对这张卡是不是他的。
- 问号码时，先用按钮列出这个人最近联系过的最多 5 个号码（拨出、接听和发过短信的，不含只收到短信的），再发强制回复的提问；Telegram 不允许一条消息两者都有。列表只在内存里，每人一份，重启后清空。
- 命令缺参数时用强制回复提问，不回说明：`/call` 问号码，`/sms` 先问号码再问内容（菜单里点命令只会发出命令本身）。提问的消息写着标题和卡，回复时据此读回要做什么（`telegram.ParseHeader` 的 `Ask`），同样不存本地状态。
- 通话接通期间机器人发一个拨号盘（0–9、`*`、`#`、挂断），通话结束后收起；输入框旁的命令菜单在启动时设置。
- 通话不等机器人，也不等声音路由关闭：接通后立即传声音，拨号盘在后台发送；一方挂断后，或者声音打不开时，立即同时结束 SIM 和 Telegram 两边，收起拨号盘和通话记录放在最后。声音路由要关完才处理下一通电话，因为关闭时按程序名结束模块里的程序。
- 模块送来的对方声音通常很小，大小也随线路变，所以每帧先过自适应放大（`internal/voice/leveler.go`）再给 Telegram 或 AI：思路和限值取自 WebRTC 的 AGC2，只在有人说话时加大，底噪和倍数都有上限；没有回声消除，所以倍数不能太大。太小的声音会让 AI 漏掉开头几个字。日志里的 `sim_loudest`、`sim_noise`、`sim_rms` 都是放大之前的，`sim_gain` 是最后的倍数。
- Telegram 一侧的声音先进播放队列（`internal/gateway/playout.go`），队列长度就是通话延迟，也是网络抖动时的余量。包来迟时先播静音，队列因此变长；连续 5～10 秒都用不到的部分，在说话停顿时去掉，所以抖动频繁的网络会保留余量。按 RTP 序号识别丢包，用 Opus 自带的补偿填上，已经当静音播掉的不再补，免得增加延迟。
- 路由里写了 `assistant_file` 的卡，来电一律由 AI 先接，不响收件人的 Telegram，也不分熟人。先连 Gemini，连上才接起 SIM，所以连不上时还能照平时那样响收件人。
- AI 接听期间由 `internal/gateway/desk.go` 管：播放、转接时的回铃音、时间上限、没人说话、断线。模型只能发转接和挂断两个信号，用错了、不用、说到一半停下，都由这里兜底。通知模型的话走文字通道，来电的人只有声音，冒充不了。转接时不再把声音发给模型；用户接起后线路不断，直接换成 Telegram 一侧，走和平时一样的桥接。
- 「有没有人在说话」看 Gemini 的 `voiceActivity`，不看识别出的文字：文字要等一句话说完才来。
- 对方挂断后再等最多 2 秒，因为最后一句的文字在话说完之后才来，而人往往留完言就挂。有对话的通话记录可能是留言的唯一一份，所以在后台一直重发到 Telegram 收下为止；重启会丢。
- 模型没有断线、却不再有任何反应时，当作断线处理，转给收件人。
- 对话文字和 AI 的总结发给收件人，也写进日志（`assistant conversation`），用来查听错了什么；这是唯一写进日志的通信内容，短信和彩信的正文仍然不写。`assistant finished` 有时长、结束原因、用量和对方声音的音量，用来分辨「没人说话」和「没有声音」。
- 每 30 秒检查一次配置里的卡是否连上网络，连续 5 分钟收不到时告诉收件人，恢复后再说一次（`internal/gateway/watch.go`）。状态只在内存里，模块拔掉会让服务重启，所以从重启后重新计时。
- 一分钟前的消息，以及服务启动时或断网超过一分钟后等待中的按钮点击，都不执行，避免停机期间发的命令事后突然生效。消息的先后按 Telegram 应答里的时间算，因为没有时钟电池的板子开机时本机时间偏慢；点击不带时间，只能整批跳过。
- 通话中发纯数字消息即按键音，`/hangup` 挂断。`/sms` 分两条消息：先号码，再回复提问写内容。不支持一行写完，因为号码里可以有空格，无法可靠区分号码和内容。发短信等 ModemManager 给出结果；它每个分段最多等 5 分钟，久未出结果时先告诉用户别重发；只有明确被拒绝才说没发出，其余错误一律说不确定，避免用户重发。发送时一律请求送达回执（`internal/modem/reports.go`）：送达后修改原来那条「已发送」，暂时送不到或没送到则另发一条。回执按模块和网络给的编号对应短信，只存在内存里，所以重启前发出的短信不再有结果；运营商不返回回执时，就停在「已发送」。在命令后加 `@卡名`（取最长的匹配，可含空格）或 ICCID 末尾至少四位可以指定卡。
- 只有配置里的收件人能下命令、点按钮、打给打电话账号；其他人的消息、点击和来电一律忽略。
- 网关只协商音频，对方开的视频不接收。

## 源码构建与验证

使用 Go 1.27+；运行与硬件接口面向 Linux。测试所用 `dbus-daemon` 应在执行环境可用，D-Bus 合约测试启动隔离 daemon，不连接真实硬件。

在源码根目录执行：

```sh
go test -race -count=1 ./...
go vet ./...
go mod verify
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o bin/djisimbox-linux-arm64 ./cmd/djisimbox
```

交叉编译可在开发机完成，目标主机仅需运行依赖。安装时以 `bin/djisimbox-linux-arm64` 作为 binary 来源，部署文件沿用[安装指南](../docs/install.zh-CN.md)。版本注入、发布包 allowlist 与 CI 见[发布流程](releasing.md)。

维护的自动化测试覆盖路由隔离、容量、Unicode、重试、公平调度、完成与原件释放、错误脱敏、私有状态、真实隔离 D-Bus 信号及 daemon 更换。硬件兼容范围见[用户文档](../README.zh-CN.md)。协议依据另见 [Messaging/SMS API](https://www.freedesktop.org/software/ModemManager/doc/latest/ModemManager/gdbus-org.freedesktop.ModemManager1.Modem.Messaging.html)、[Telegram messages.sendMessage](https://core.telegram.org/method/messages.sendMessage) 和 [volatile journal](https://www.freedesktop.org/software/systemd/man/latest/journald.conf.html)。

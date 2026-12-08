# DJI 4G 模块（QDC507）工具与技术资料

本目录集中存放 DJI 第一代蜂窝模块（BAIWANG EG25G-QDC507，高通 MDM9607 平台）的可开源脚本、解锁指南与技术调研。整体目录导航与文件归属见 [../AGENTS.md](../AGENTS.md)。

## 模块工具与文档（本目录）

| 文件 | 单一职责 |
| --- | --- |
| [unlock.md](unlock.md) | **唯一解锁指南**：网络（USB ID/ECM）、4G/漫游、VoLTE/IMS、声音（QADBKEY/ADB/UAC）四项解锁规范与验收项 |
| [scripts/dji-modem-unlock.py](scripts/dji-modem-unlock.py) | **统一解锁 CLI**：带中文 `--help` 引导的 `status` 扫描与 `unlock` 一键解锁工具（零外部 Python 依赖） |
| [volte-research.md](volte-research.md) | **VoLTE / MBN 专项研究**：QDC507 IMS、MBN profile 行为、公开固件线索与实验边界 |
| [voice-call-research.md](voice-call-research.md) | **通话方案调研**：模块取音架构、iPhone/SIP 推送与 Telegram 前端方案对比、开源许可边界 |

## 仓库其他模块相关部署件

- **主机蜂窝网口保护规则**：[../deploy/networkd/05-djisimbox-sms-only.network](../deploy/networkd/05-djisimbox-sms-only.network)（按 `2c7c:0125` 锁定 `always-down`）
- **通话音频自动加载**：[../deploy/voice/load.sh](../deploy/voice/load.sh)、[../deploy/voice/runtime.manifest](../deploy/voice/runtime.manifest)、[../deploy/udev/95-djisimbox-voice.rules](../deploy/udev/95-djisimbox-voice.rules)、[../deploy/systemd/djisimbox-voice-load.service](../deploy/systemd/djisimbox-voice-load.service)
- **面向用户的安装与验证说明**：[../docs/voice.zh-CN.md](../docs/voice.zh-CN.md) / [../docs/voice.md](../docs/voice.md)
- **Go 服务端架构边界**：[../.agents/architecture.md](../.agents/architecture.md)

本机私有设备台账与无再分发许可的第三方内核运行时备份不在开源目录中，仅留存在本地忽略目录 `.local/modem/`。

# Development guide

开发资料索引：[.agents/README.md](.agents/README.md) · 4G 模块工具与资料：[modem/README.md](modem/README.md) · 用户文档：[English](README.md) · [简体中文](README.zh-CN.md)。

## 文档与目录导航（单一事实源）

每份文档只负责一个主题，不在多处重复同一套步骤或结论；需要引用时给出相对路径链接。

| 主题 | 权威位置 | 职责范围 |
| --- | --- | --- |
| 项目入口与硬件范围 | [README.md](README.md) / [README.zh-CN.md](README.zh-CN.md) | 产品能力、支持硬件范围与使用前须知 |
| 安装与升级 | [docs/install.md](docs/install.md) / [docs/install.zh-CN.md](docs/install.zh-CN.md) | Zero 2W 安装命令、交互引导与无人值守参数 |
| 日常使用与排错 | [docs/operations.md](docs/operations.md) / [docs/operations.zh-CN.md](docs/operations.zh-CN.md) | 改路由、查状态/日志、断网/换卡边界、停用 |
| 通话音频通道（公开部分） | [docs/voice.md](docs/voice.md) / [docs/voice.zh-CN.md](docs/voice.zh-CN.md) | `--voice` 安装、驱动加载验证、声音测试与停用 |
| **4G 模块工具与资料（开源）** | [modem/README.md](modem/README.md) | QDC507 解锁脚本（`modem/scripts/`）、解锁指南（`modem/unlock.md`）、VoLTE 与通话方案调研 |
| Go 架构与开发验证 | [.agents/architecture.md](.agents/architecture.md) | 组件职责、短信/来电生命周期、内存/安全约束、Go 测试 |
| 构建、CI 与发布 | [.agents/releasing.md](.agents/releasing.md) | CI 门禁、运行包 allowlist（`scripts/build-release.py`）、标签发布 |
| 公开部署件 | `deploy/` & `install.sh` | systemd、networkd、polkit 与 `--voice` 的 ADB 服务（运行时由程序自己加载） |
| 本地私有资产（不入库） | `.local/README.md`（若工作区存在） | 本机模块台账与第三方运行时备份（`.local/modem/`）、主板运维记录（`.local/board/`） |

## 新增与变更归属规则

| 新增或修改的内容 | 应放位置 | 同步与约束 |
| --- | --- | --- |
| 面向用户的安装、运维、通话音频使用说明 | `docs/`（中英双语成对维护） | 新增文件需同步加入 `scripts/build-release.py` 的 `SOURCE_FILES` |
| **4G 模块（QDC507）** 通用脚本、解锁指南、VoLTE/通话技术调研 | `modem/`（详见 [modem/README.md](modem/README.md)） | 可开源通用内容放这里；禁止包含真实 IMEI、ICCID、IP 或个人凭据 |
| Go 服务架构、状态机、测试或发布流程说明 | `.agents/` | 只记录公开规范，不写本机设备实例数据 |
| 系统服务单元、udev/networkd/polkit 规则、公开加载脚本 | `deploy/` & `install.sh` | 新增/改名需同步更新 `install.sh` 与 `scripts/build-release.py` |
| **本机私有台账与不可再分发二进制** | `.local/modem/` | 仅留本地（`.gitignore` 已忽略）：真实模块台账（`inventory.md`）与第三方 `.ko`/桥接备份（`runtime/`） |
| **主板/主机（Zero 2W）** 硬件记录、USB0/Armbian 补丁、远程接入、健康巡检、安装验收记录 | `.local/board/` | 仅留本地；禁止提交真实 IP、IMEI、ICCID、token 或个人凭据 |

## 编写与维护原则

1. **单一职责、单一事实源**：一件事只在一个权威文档写全；其他文档只需说明“某事见 `<相对路径>`”。
2. **公私边界**：公开仓库（`README*`、`docs/`、`modem/`、`.agents/`、`deploy/`、`scripts/`）只保留通用代码、可开源工具与公开调研；实机硬件台账、本机 IP/IMEI/ICCID 与无再分发许可的二进制一律留在 `.local/`。

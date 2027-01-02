# Development guide

开发资料索引：[.agents/README.md](.agents/README.md) · 4G 模块工具与资料：[modem/README.md](modem/README.md) · 用户文档：[English](README.md) · [简体中文](README.zh-CN.md)。

## 仓库里放什么

1. **只放可公开、与环境无关的内容。** 代码、测试、文档、提交说明和发布说明，对任何使用者都应成立。真实的设备标识、电话号码、账号、姓名、地址、主机路径、日志和调试经过都不属于这里。
2. **示例和测试数据从一开始就用编造的占位值**，例如 `+6591234567`、`123456789`、`89000000000000000001`。不要照抄在设备、日志或配置里看到的值，也不要在真实值上改几位。
3. **没有再分发许可的文件不入库**，由安装器从固定来源下载并校验。
4. **软件面向所有受支持的环境。** 不为某一台测试机器写分支、常数或迁移；从没在发布版里出现过的状态不写兼容代码。

有意义的改动在验证后推送到 `main`。用户安装的二进制来自 GitHub Release，由标签触发构建，不提交进仓库；`main` 上的 `install.sh` 要能安装最新的 Release。

机器人发给用户的文字按 STE100 的写法：一句只说一件事，先说发生了什么，再说用户要不要做什么；同一样东西始终用同一个名字，例如「模块」「打电话账号」；不写用户看不懂的原因。这些文字按语言放在表里，中英文都要写：`internal/gateway/commands.go`、`internal/telegram/format.go`、`internal/setup/text.go`；说给 AI 听的在 `internal/assistant/phrases.go`。

提交前运行 `scripts/check.sh`（文档、安装器、代码和测试，不需要设备），再通读完整 diff 和提交说明，逐个确认值和描述的来源。`scripts/check-secrets.sh` 只能发现已知格式的密钥，不能代替阅读。

## 文档与目录

每份文档只负责一个主题；需要引用时给出相对路径链接，不重复步骤或结论。

| 主题 | 位置 | 约束 |
| --- | --- | --- |
| 产品能力、支持范围与使用前须知 | [README.md](README.md) / [README.zh-CN.md](README.zh-CN.md) | 中英成对维护 |
| 安装与升级 | [docs/install.md](docs/install.md) / [docs/install.zh-CN.md](docs/install.zh-CN.md) | 同上；`docs/` 新增文件要加入 `scripts/build-release.py` 的 `SOURCE_FILES` |
| 日常使用与排错 | [docs/operations.md](docs/operations.md) / [docs/operations.zh-CN.md](docs/operations.zh-CN.md) | 同上 |
| 打电话 | [docs/voice.md](docs/voice.md) / [docs/voice.zh-CN.md](docs/voice.zh-CN.md) | 同上 |
| 让 AI 接电话 | [docs/assistant.md](docs/assistant.md) / [docs/assistant.zh-CN.md](docs/assistant.zh-CN.md) | 同上 |
| 模块和主程序分在两台机器 | [docs/split.md](docs/split.md) / [docs/split.zh-CN.md](docs/split.zh-CN.md) | 同上 |
| 教 AI agent 请求电话的 skill | [.agents/skills/placing-phone-calls/SKILL.md](.agents/skills/placing-phone-calls/SKILL.md) | 随运行包安装；工具本身的说明写在 `internal/agent` |
| 让 AI agent 打电话 | [docs/agent.md](docs/agent.md) / [docs/agent.zh-CN.md](docs/agent.zh-CN.md) | 同上 |
| 4G 模块（QDC507）脚本、解锁、VoLTE 与通话选型 | [modem/README.md](modem/README.md) | 只写通用结论和它的依据 |
| Go 架构与开发验证 | [.agents/architecture.md](.agents/architecture.md) | |
| 构建、CI 与发布 | [.agents/releasing.md](.agents/releasing.md) | |
| 系统部署件 | `deploy/` 与 `install.sh` | 新增或改名要同步 `install.sh` 与 `scripts/build-release.py` |

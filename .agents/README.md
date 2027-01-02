# 开发资料索引

仓库总导航与文件归属规则见 [../AGENTS.md](../AGENTS.md)。本目录放面向维护者的架构与发布文档，以及仓库提供的 skill：

- [架构与源码构建](architecture.md)：组件职责、短信与来电生命周期、内存/安全边界、Go 验证命令。
- [skill：请 AI 打电话](skills/placing-phone-calls/SKILL.md)：随运行包安装，给用户的 AI agent 用，也适用于在本仓库里工作的 agent。
- [构建与发布](releasing.md)：CI 检查、运行包 allowlist（`scripts/build-release.py`）、标签发布与本地复现。

面向用户的安装与操作文档见 [../docs/install.zh-CN.md](../docs/install.zh-CN.md)。

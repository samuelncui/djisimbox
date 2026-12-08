# QDC507 模块解锁规范与工具（唯一事实源）

本文档是 DJI 4G 模块（QDC507）解锁方法与工具使用的唯一权威说明；VoLTE/MBN 深度背景见 [volte-research.md](volte-research.md)，公开安装与自动加载见 [../docs/voice.zh-CN.md](../docs/voice.zh-CN.md)。

## 四项解锁内容

| 维度 | 目标 AT 配置 | 作用 |
| --- | --- | --- |
| **1. 网络（USB 身份与免驱网卡）** | 原厂 `2ca3:4006` 自动绑定 `option` 串口驱动；`AT+QCFG="usbnet",1`；`usbcfg` VID/PID 设为 `0x2C7C,0x0125` | 切换为标准 ECM 网卡并暴露兼容移远 EC25 的 USB 身份（同时受 [05-djisimbox-sms-only.network](../deploy/networkd/05-djisimbox-sms-only.network) 保护） |
| **2. 4G 与漫游** | `AT+QCFG="nwscanmode",3`（可选 `0` 自动或 `keep`）；`AT+QCFG="roamservice",255` | 锁定 LTE/4G 搜网制式并允许漫游服务 |
| **3. VoLTE / IMS** | `AT+QCFG="ims",1`；可选关闭 `AutoSel` 并指定 `--mbn <profile>`（如 `ROW_Generic_3GPP`） | 开启模块 IMS 覆盖；MBN 选择风险与限制见 [volte-research.md](volte-research.md) |
| **4. 声音（Root ADB + USB 声卡）** | `AT+QADBKEY?` → `openssl passwd -1 -salt <challenge> SH_adb_quectel` 取末尾 `$` 后前 **15** 位 → `AT+QADBKEY="<resp>"`；`usbcfg` 打开 `adb=1, uac=1` | 解锁模块内部 Linux（3.18.44）Root ADB 与 UAC USB 声卡，使 djisimbox 可自动加载驱动 |

> 安全约束：`QADBKEY` 挑战应答不得在日志、屏幕输出、备份文件或公开仓库中打印明文；改错 `usbcfg` 的 VID/PID 可能使模块暂时无法枚举（按原 ID 重写恢复）；**禁止刷入标准 EG25 固件**（有变砖记录）。

## 统一工具：[dji-modem-unlock.py](scripts/dji-modem-unlock.py)

脚本零外部 Python 依赖（仅用标准库与 `openssl`、`adb`、`aplay`、`ip`、`systemctl`）。

```sh
# 查看完整中文帮助与参数说明
sudo ./scripts/dji-modem-unlock.py --help
sudo ./scripts/dji-modem-unlock.py unlock --help

# 只读扫描所有已接入模块（自动为未绑定驱动的 2ca3:4006 注册 option1/new_id）
sudo ./scripts/dji-modem-unlock.py status

# 预演指定模块（支持完整 IMEI、尾号或 --port /dev/ttyUSBx）
sudo ./scripts/dji-modem-unlock.py unlock --imei 1234 --dry-run

# 执行四项解锁（自动暂停/恢复 ModemManager、保存基线 JSON 备份、AT+CFUN=1,1 重启并验收）
sudo ./scripts/dji-modem-unlock.py unlock --imei 1234 --yes

# 批量解锁当前连接的所有模块
sudo ./scripts/dji-modem-unlock.py unlock --all --yes
```

## 解锁后验收检查项

1. `dji-modem-unlock.py status` 显示 `usbcfg=0x2c7c:0x0125 bits=1,1,1,1,1,1,1 (adb=1, uac=1)`、`usbnet=1`、`nwscanmode=3`、`roamservice=255`、`ims=1,*`。
2. `adb devices -l` 可见对应 USB 路径，且 `adb -t <tid> shell 'id; uname -r'` 为 `uid=0(root)`、`3.18.44`。
3. `aplay -l` 出现对应数量 `EG25G-QDC507` 声卡，且 djisimbox 日志出现 `voice runtime loaded`（`djisimbox check` 的 `call_audio` 列出该模块的 ADB transport 与声卡），说明 `qdc507_aprv3` 与 `qdc507_voice` 已加载。
4. `ip -br link` 与 `ip route` 确认所有蜂窝 `enx*` 网口保持 `DOWN`，默认路由仅走 `wlan0`。

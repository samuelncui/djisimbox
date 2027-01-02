# 日常使用

[English](operations.md) · **简体中文**

## 修改收件人或增加 SIM

最简单的方法是引导：运行 `sudo djisimbox setup`。它会列出已连接的 SIM 和最近给机器人发过消息的人，让你选择收件人和语言，并重启服务。它会重新生成 `/etc/djisimbox/config.yaml`，手写的注释不会保留。

也可以手动编辑 `/etc/djisimbox/config.yaml`。每张 SIM 在 `routes` 中占一项；该项的 `recipients` 列出机器人要发通知的人，填他们的 Telegram 用户编号；不支持群组。列在这里的人也能用机器人的按钮和命令；设置了打电话时，来电只打给其中第一个人；他和其他要用机器人打电话的人，都必须是打电话账号的联系人。下面示例把第一张卡发给两人，第二张卡发给另一人，所有编号都需替换。注释以 `#` 开头：

```yaml
version: 2
language: zh-CN   # 通知语言：zh-CN 或 en
routes:
  - iccid: "89000000000000000001"
    # name: 工作卡
    recipients:
      - "123456789"
      - "234567890"
  - iccid: "89000000000000000002"
    name: 备用卡
    recipients:
      - "345678901"
```

使用 SIM 的完整 ICCID，不要填电话号码或 IMSI；路由只按 ICCID 匹配。`name` 可省略：省略时通知显示 SIM 卡的电话号码；号码未知时显示 `ICCID 尾号 1234`（ICCID 末四位）。很多 SIM 卡里没有存本机号码，这时在 `iccid` 下加一行 `number: "+6581234567"`，或者让引导问你。设置了打电话、但某张卡[只要文字提醒](voice.zh-CN.md#某张卡不打电话)时，在它的 `iccid` 下加一行 `calls: false`。填写 `name` 时须为单行 1–80 个字符。增加 SIM 时，用 `sudo mmcli -L` 找到模块，再用 `sudo mmcli -m MODEM_ID` 找到 SIM 路径，最后用 `sudo mmcli -i SIM_ID` 读取 ICCID；模块和 SIM 的编号可能不同。多张卡同时在线需要多个模块（每个模块一张卡），两个模块同时运行已实机验证。新增收件人前，先[取得用户编号](#取得-telegram-用户编号)。

保存并检查，成功后重启生效：

```sh
sudoedit /etc/djisimbox/config.yaml /etc/djisimbox/secrets.yaml
sudo -u djisimbox /usr/local/bin/djisimbox check
sudo systemctl restart djisimbox
```

修改后服务无法启动时，错误信息会指出文件名和行号。未知或拼错的字段、重复的键、多余的 YAML 文档都会被拒绝。修改只在重启后生效，没有热加载。

发送测试短信，确认指定收件人能收到。

### 取得 Telegram 用户编号

引导会列出在它运行期间给机器人发消息的人及其用户编号。运行 `sudo djisimbox setup`，等它问到收件人时，请这个人给机器人发任意一条消息，再输入 `r` 刷新列表。如果服务一直在运行，引导开始之前发的消息已经被服务取走，不会列出来；引导期间服务是暂停的。

也可以手工查：用任意账号在 Telegram 网页版（web.telegram.org）打开与这个人的聊天，地址栏 `#` 后的数字就是他的用户编号。通知只发给配置里写明的人，而且对方给机器人发过消息后，机器人才能给他发消息。

### 机器人

令牌保存在 `/etc/djisimbox/secrets.yaml` 的 `telegram.bot_token`。要换一个机器人，把新令牌写在一个只有 root 能读的文件第一行，运行 `sudo djisimbox setup --token-file 文件路径`。服务会接收这个机器人的消息和按钮点击；其他程序可以用同一个机器人发消息，但不能读取它的更新（`getUpdates` 或 webhook）。

### 打电话账号

只有设置了[打电话](voice.zh-CN.md)才有。登录状态保存在 `/var/lib/djisimbox/telegram-session.json`。这个文件等同于账号的完整登录：要保密，绝不能在两台机器上同时使用。要搬到另一台机器，见[分开运行](split.zh-CN.md#已经在一台板子上用着)。在 Telegram 的"设备"列表里，盒子显示为 `djisimbox`；在那里结束这个会话，盒子就会被登出。

要重新登录或换一个账号，先停止服务、删掉会话文件，再运行引导：

```sh
sudo systemctl stop djisimbox
sudo rm /var/lib/djisimbox/telegram-session.json
sudo djisimbox setup
```

## 查看状态和日志

```sh
sudo systemctl status djisimbox --no-pager
sudo -u djisimbox /usr/local/bin/djisimbox status
sudo journalctl --namespace=djisimbox -u djisimbox --no-pager -n 30
```

正常投递后，`queue.Messages` 应回到 `0`。从状态和日志检查模块、配置、网络或投递错误；查看实时日志时，在 `journalctl` 命令中加 `-f`。日志重启后可能消失，排错前先保存；公开前去掉 SIM 编号、消息和通话内容等私人信息。

## 没有收到通知

- **找不到模块**：运行 `sudo mmcli -L`。列表为空时运行 `lsusb`：显示 `2ca3:4006` 的模块还是出厂状态，要先[转换一次](install.zh-CN.md#转换模块)；完全没有显示时，检查供电和 USB1 上的数据线。
- **模块没有短信**：将 `mmcli -L` 显示的编号填入 `sudo mmcli -m MODEM_ID` 和 `sudo mmcli -m MODEM_ID --messaging-list-sms`，确认 SIM 就绪并已注册网络。新发短信仍未出现时，把 SIM 放进手机测试。
- **模块有短信，Telegram 没有**：检查状态、日志、Wi-Fi 能否访问 Telegram、配置中的 ICCID 和用户编号，以及收件人是否给机器人发过消息。日志里出现 `Telegram destination requires attention` 表示 Telegram 拒绝发往这个聊天，常见原因是对方从没给机器人发过消息或屏蔽了它；出现 `rate limited` 表示 Telegram 要求机器人等待，之后会自动继续投递。修正后检查配置并重启服务，再发测试短信。
- **蜂窝网口保护失败**：确认 systemd-networkd 正在运行、模块 USB 身份为 `2c7c:0125`，再运行一次安装命令。其他硬件或网络管理器需另行配置网口保护。
- **短信正常，来电没有通知**：安装器不会配置 VoLTE。每种 SIM、固件和运营商组合都需实际拨入测试。
- **有来电提醒，但 Telegram 不响**：见[打电话的检查方法](voice.zh-CN.md#检查)。
- **能收到通知，但命令和按钮没反应**：可能有别的程序或 webhook 在接收这个机器人的消息，这时日志里会写明。停掉那个程序或删除 webhook，或者给 djisimbox 单独建一个机器人。

## 断网、重启与换卡

断网后会重试，短信在所有收件人收到后才从模块删除；长期断网可能用满模块存储。重启可能重复转发尚未删除的短信，也可能丢失待发来电提醒；停机期间的来电也可能漏报。

长短信分成几段到达。1 分钟后还不全，服务会让 ModemManager 把模块停用再启用一次，重新读取存着的短信，因为 ModemManager 有时会漏掉已经到达的分段；这几秒钟里打来的电话可能没有提醒。如果有分段一直没到，这条短信就拼不起来，也无法转发。等了 1 小时还没到齐，机器人会告诉收件人一次；之后到齐了照常转发，等满 24 小时仍不全就从模块删除，腾出存储。如果短信的发送时间已经超过一天，机器人会说明这是旧短信的一部分，通知送到后就删除，不再等满 24 小时。服务重启后会重新计时，也可能再通知一次。

换 SIM 前先等 `queue.Messages` 变为 `0`，再用 `sudo mmcli -m MODEM_ID --messaging-list-sms` 确认模块没有旧短信；有旧短信时先处理，避免发给新卡的收件人。

## 掉线提醒

一张卡连续 5 分钟收不到短信和电话时，机器人会告诉它的收件人，恢复后再说一次。原因可能是模块断开、卡被取出，或者没有连上运营商的网络。不再使用的卡要从配置里删掉，否则服务每次启动 5 分钟后都会提醒。

主机断电或断网时，机器人发不出这条提醒。

## 死机后自动重启

长期无人看管的主机，可以打开硬件看门狗：系统卡死时由硬件强制重启。先确认主机有看门狗（`/dev/watchdog0` 存在），再运行：

```sh
sudo mkdir -p /etc/systemd/system.conf.d
printf '[Manager]\nRuntimeWatchdogSec=15s\n' | sudo tee /etc/systemd/system.conf.d/watchdog.conf
sudo systemctl daemon-reexec
sudo journalctl -b -o cat | grep "hardware timeout"
```

最后一条命令应显示 `Watchdog running with a hardware timeout of`，后面是实际生效的秒数；没有显示时，硬件可能不支持这么长的时间，改用更小的值再试。要关闭，删掉这个文件，再运行一次 `sudo systemctl daemon-reexec`。这是整台主机的设置，安装器不会改它。

## 升级或停用

等 `queue.Messages` 为 `0` 且没有来电后，再运行一次安装命令：

```sh
sudo bash -c "$(curl -fsSL https://raw.githubusercontent.com/samuelncui/djisimbox/main/install.sh)"
```

安装器会保留 `/etc/djisimbox/config.yaml` 和 `/etc/djisimbox/secrets.yaml`，更新程序和服务文件，检查后重启服务。最后发送测试短信确认升级成功。

停止服务并取消开机启动：

```sh
sudo systemctl disable --now djisimbox
```

保留蜂窝网口保护规则，直到你准备启用蜂窝数据。

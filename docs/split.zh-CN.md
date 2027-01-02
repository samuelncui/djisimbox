# 把模块和主程序放在两台机器上（实验）

[English](split.md) · **简体中文**

djisimbox 有两部分：一部分管模块，收发短信、接通电话；另一部分是主程序，管机器人、Telegram 电话、AI 和所有设置。平时它们在同一台机器上。分开以后，插着模块的板子可以放在别处，比如模块在国内，主程序在能访问 Telegram 的地方。

板子主动连主程序，所以板子那边不需要公网地址，也不需要能访问 Telegram。两边断线时，短信留在模块里，恢复后再送；进行中的电话断开超过 5 秒就挂断。

两边用同一个程序、同一条安装命令和同名的配置文件，配置里的 `role` 说明这台机器做哪部分。主程序那台用 64 位的 Debian，不需要模块。

## 已经在一台板子上用着

打电话账号的登录不能同时在两处使用，所以先停掉板子上的服务，再把这些文件原样复制到主程序那台机器的相同位置，只让 root 能读：

- `/etc/djisimbox/` 下的全部文件
- `/var/lib/djisimbox/` 下的 `telegram-session.json`（设置了打电话才有）和 `calls.json`（有还没到时间的定时电话才有）；新机器上先建好这个目录

```sh
sudo systemctl disable --now djisimbox   # 在板子上
```

第一次安装的话，先在能访问 Telegram 的地方，[在板子上装好并走完引导](install.zh-CN.md)，要打电话就再[装上通话音频](voice.zh-CN.md#安装)，确认能收到短信，再分开。

## 主程序那台

1. 生成两边共用的密钥：`openssl rand -base64 32`。加到 `/etc/djisimbox/secrets.yaml`：

   ```yaml
   link_key: "生成的密钥"
   ```

2. 在 `/etc/djisimbox/config.yaml` 的最外层加上角色，以及等板子连接的地址。`192.0.2.20` 换成这台机器自己的地址：

   ```yaml
   role: server
   link:
     listen: 192.0.2.20:8000
   ```

   设置过 [agent 打电话](agent.zh-CN.md)的，把 `agents.listen` 也换成这台机器的地址，agent 里的网址跟着改。

3. 运行和板子上相同的[安装命令](install.zh-CN.md#安装)。安装器看到 `role: server`，就不碰这台机器的网络，也不装模块要用的东西。装好后服务就启动，开始等板子连接。

## 板子那台

把 `/etc/djisimbox/config.yaml` 换成下面这样。收件人和其他设置都归主程序管：

```yaml
version: 2
role: modem
link:
  connect:
    - ws://192.0.2.20:8000
```

`/etc/djisimbox/secrets.yaml` 只留同一个 `link_key`，机器人令牌等都删掉，板子用不到，留着只会多一份泄露的机会。然后再运行一次安装命令，它会检查配置、启动服务，以后开机也会启动。确认一切正常后，再删掉板子上的 `/var/lib/djisimbox/telegram-session.json`。

## 以后改设置

都在主程序那台改，做法和[平时](operations.zh-CN.md)一样；打电话账号被登出时，也在那里运行 `sudo djisimbox setup` 重新登录。引导在那里看不到模块，只列出配置里已有的卡，所以新卡要自己在 `routes` 里加一项。

## 检查

```sh
sudo -u djisimbox djisimbox check     # 在板子上：server 一栏没有 error，就是能连上主程序
sudo -u djisimbox djisimbox status    # 两边都可以：connections 是连着几条，delay_ms 是往返时间
```

给 SIM 发一条短信，再打一通电话。日志的看法和[平时](operations.zh-CN.md#查看状态和日志)一样，两台机器各有一份。

## 经过互联网连接

- 两边的消息用 `link_key` 加密，中间的人看不到内容，也冒充不了。但是地址和端口会被扫到，所以让主程序只听 `127.0.0.1`，前面加一个提供 HTTPS 的反向代理，板子连 `wss://` 开头的网址。
- `connect` 可以写几个网址，比如一个直连、一个经过中转。程序在所有网址上一共保持 4 条连接（`link.connections`），同样的内容每条都发，先到的算数，所以一条线路变差时电话不受影响。
- 通话时每条连接每个方向约 60 kbit/s。带宽只有几百 kbit/s 的线路，把 `connections` 改小。

## 升级和还原

两台机器分别运行安装命令升级，版本要一样；先后没有关系，中间几分钟连不上，短信不会丢。

要还原成一台，先在主程序那台运行 `sudo systemctl disable --now djisimbox`，免得它重启后又用同一个登录。再把那两个目录里的文件复制回板子，去掉 `role` 和 `link`，然后在板子上执行：

```sh
sudo chown -R djisimbox:djisimbox /var/lib/djisimbox
```

最后在板子上运行安装命令。

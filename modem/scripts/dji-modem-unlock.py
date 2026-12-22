#!/usr/bin/env python3
"""DJI 4G 模块（QDC507 / EG25G-QDC507）统一检查与解锁工具。

零外部 Python 依赖，仅使用标准库与系统工具（openssl、adb、aplay、ip、systemctl）。
适用于 Orange Pi Zero 2W / Armbian / Debian Linux 环境。
"""

from __future__ import annotations

import argparse
import glob
import json
import os
import re
import select
import shutil
import subprocess
import sys
import termios
import time
from dataclasses import asdict, dataclass
from datetime import datetime
from pathlib import Path
from typing import Optional

SUPPORTED_IDS = {("2c7c", "0125"), ("2ca3", "4006")}
FACTORY_ID = ("2ca3", "4006")
TARGET_VID = 0x2C7C
TARGET_PID = 0x0125
TARGET_USBCFG_BITS = [1, 1, 1, 1, 1, 1, 1]  # diag, nmea, at, modem, rmnet, adb, uac
QADBKEY_KEY = "SH_adb_quectel"
AT_INTERFACE_NUM = "02"


def run_cmd(cmd: list[str], timeout: float = 10.0) -> tuple[int, str, str]:
    """Run an external command and return (returncode, stdout, stderr)."""
    try:
        proc = subprocess.run(
            cmd,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            timeout=timeout,
            check=False,
        )
        return proc.returncode, proc.stdout, proc.stderr
    except FileNotFoundError:
        return 127, "", f"command not found: {cmd[0]}"
    except subprocess.TimeoutExpired:
        return 124, "", f"timeout after {timeout}s: {' '.join(cmd)}"


def find_usb_devices() -> list[dict[str, str]]:
    """Scan /sys/bus/usb/devices for supported DJI/Quectel modems."""
    devices: list[dict[str, str]] = []
    base = Path("/sys/bus/usb/devices")
    if not base.exists():
        return devices
    for entry in sorted(base.iterdir()):
        vid_file = entry / "idVendor"
        pid_file = entry / "idProduct"
        if not vid_file.exists() or not pid_file.exists():
            continue
        vid = vid_file.read_text(encoding="utf-8", errors="ignore").strip().lower()
        pid = pid_file.read_text(encoding="utf-8", errors="ignore").strip().lower()
        if (vid, pid) in SUPPORTED_IDS:
            devices.append({"usb_path": entry.name, "vid": vid, "pid": pid})
    return devices


def ensure_option_driver_bound() -> list[str]:
    """Ensure factory 2ca3:4006 devices are bound to the option USB-serial driver."""
    notes: list[str] = []
    usb_devs = find_usb_devices()
    factory_devs = [d for d in usb_devs if (d["vid"], d["pid"]) == FACTORY_ID]
    if not factory_devs:
        return notes

    # Check if any ttyUSB already belongs to a factory device.
    bound_paths = {p.usb_path for p in discover_at_ports()}
    missing = [d for d in factory_devs if d["usb_path"] not in bound_paths]
    if not missing:
        return notes

    if os.geteuid() != 0:
        notes.append(
            "检测到未绑定串口驱动的原厂设备 2ca3:4006，但当前不是 root，无法写入 option1/new_id；请使用 sudo 运行。"
        )
        return notes

    run_cmd(["modprobe", "option"], timeout=5.0)
    new_id_path = Path("/sys/bus/usb-serial/drivers/option1/new_id")
    if not new_id_path.exists():
        notes.append("内核未暴露 /sys/bus/usb-serial/drivers/option1/new_id，无法自动绑定 2ca3:4006。")
        return notes

    try:
        new_id_path.write_text(f"{FACTORY_ID[0]} {FACTORY_ID[1]}\n", encoding="utf-8")
        notes.append("已向 option 驱动注册 2ca3:4006，等待 ttyUSB 设备生成...")
        time.sleep(1.5)
    except OSError as exc:
        notes.append(f"写入 option1/new_id 失败: {exc}")
    return notes


@dataclass
class PortInfo:
    tty: str
    usb_path: str
    vid: str
    pid: str
    iface: str


def inspect_tty(tty: str) -> Optional[PortInfo]:
    """Resolve USB parent path, VID:PID, and bInterfaceNumber for a ttyUSB node."""
    sys_dev = Path(f"/sys/class/tty/{os.path.basename(tty)}/device")
    if not sys_dev.exists():
        return None
    cur = Path(os.path.realpath(sys_dev))
    iface = ""
    while str(cur) != "/":
        iface_file = cur / "bInterfaceNumber"
        if iface_file.exists() and not iface:
            iface = iface_file.read_text(encoding="utf-8", errors="ignore").strip()
        vid_file = cur / "idVendor"
        pid_file = cur / "idProduct"
        if vid_file.exists() and pid_file.exists():
            vid = vid_file.read_text(encoding="utf-8", errors="ignore").strip().lower()
            pid = pid_file.read_text(encoding="utf-8", errors="ignore").strip().lower()
            return PortInfo(tty=tty, usb_path=cur.name, vid=vid, pid=pid, iface=iface)
        cur = cur.parent
    return None


def discover_at_ports() -> list[PortInfo]:
    """Discover all AT command serial ports (interface 02) for supported modems."""
    ports: list[PortInfo] = []
    for tty in sorted(glob.glob("/dev/ttyUSB*")):
        info = inspect_tty(tty)
        if not info:
            continue
        if (info.vid, info.pid) in SUPPORTED_IDS and info.iface == AT_INTERFACE_NUM:
            ports.append(info)
    return ports


class SerialAT:
    """Minimal zero-dependency AT serial client over termios + select."""

    def __init__(self, port: str, baudrate: int = termios.B115200) -> None:
        self.port = port
        self.baudrate = baudrate
        self.fd: Optional[int] = None

    def __enter__(self) -> "SerialAT":
        self.fd = os.open(self.port, os.O_RDWR | os.O_NOCTTY | os.O_NONBLOCK)
        attrs = termios.tcgetattr(self.fd)
        attrs[0] = 0  # iflag
        attrs[1] = 0  # oflag
        attrs[2] = termios.CS8 | termios.CREAD | termios.CLOCAL
        attrs[3] = 0  # lflag (raw)
        attrs[4] = self.baudrate
        attrs[5] = self.baudrate
        termios.tcsetattr(self.fd, termios.TCSANOW, attrs)
        # Drain stale output and disable command echo.
        self.send("ATE0", timeout=1.0)
        return self

    def __exit__(self, exc_type, exc, tb) -> None:
        if self.fd is not None:
            try:
                os.close(self.fd)
            finally:
                self.fd = None

    def send(self, cmd: str, timeout: float = 2.0) -> tuple[bool, str]:
        """Send an AT command and return (is_ok, raw_response_text)."""
        assert self.fd is not None
        termios.tcflush(self.fd, termios.TCIOFLUSH)
        os.write(self.fd, (cmd + "\r\n").encode("ascii"))
        buf = b""
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            remaining = max(0.05, deadline - time.monotonic())
            readable, _, _ = select.select([self.fd], [], [], remaining)
            if not readable:
                continue
            try:
                chunk = os.read(self.fd, 4096)
            except BlockingIOError:
                continue
            if not chunk:
                break
            buf += chunk
            if (
                b"\r\nOK\r\n" in buf
                or buf.startswith(b"OK\r\n")
                or buf.endswith(b"\nOK\r\n")
                or b"\r\nERROR\r\n" in buf
                or buf.endswith(b"\nERROR\r\n")
                or b"+CME ERROR:" in buf
                or b"+CMS ERROR:" in buf
            ):
                break
        text = buf.decode("utf-8", errors="replace").strip()
        lines = [ln.strip() for ln in text.splitlines() if ln.strip()]
        is_ok = bool(lines) and lines[-1] == "OK"
        return is_ok, text


def clean_at_lines(resp: str, prefix: str = "") -> list[str]:
    """Strip OK/ERROR trailer and optionally filter by prefix."""
    lines = [ln.strip() for ln in resp.splitlines() if ln.strip()]
    if lines and lines[-1] in ("OK", "ERROR"):
        lines = lines[:-1]
    if prefix:
        return [ln for ln in lines if ln.startswith(prefix)]
    return lines


@dataclass
class UsbCfg:
    vid: int
    pid: int
    bits: list[int]  # [diag, nmea, at, modem, rmnet, adb, uac]

    @property
    def adb(self) -> int:
        return self.bits[5]

    @property
    def uac(self) -> int:
        return self.bits[6]

    def summary(self) -> str:
        return f"0x{self.vid:04x}:0x{self.pid:04x} bits={','.join(str(b) for b in self.bits)} (adb={self.adb}, uac={self.uac})"


def parse_usbcfg(resp: str) -> Optional[UsbCfg]:
    m = re.search(
        r'\+QCFG:\s*"usbcfg",\s*(0x[0-9a-fA-F]+|\d+)\s*,\s*(0x[0-9a-fA-F]+|\d+)\s*,\s*'
        r'(\d+)\s*,\s*(\d+)\s*,\s*(\d+)\s*,\s*(\d+)\s*,\s*(\d+)\s*,\s*(\d+)\s*,\s*(\d+)',
        resp,
    )
    if not m:
        return None
    vid = int(m.group(1), 0)
    pid = int(m.group(2), 0)
    bits = [int(m.group(i)) for i in range(3, 10)]
    return UsbCfg(vid=vid, pid=pid, bits=bits)


def parse_qcfg_int(resp: str, key: str) -> Optional[int]:
    m = re.search(rf'\+QCFG:\s*"{re.escape(key)}",\s*(-?\d+)', resp)
    return int(m.group(1)) if m else None


def parse_ims(resp: str) -> Optional[tuple[int, int]]:
    m = re.search(r'\+QCFG:\s*"ims",\s*(\d+)\s*,\s*(\d+)', resp)
    if m:
        return int(m.group(1)), int(m.group(2))
    m1 = re.search(r'\+QCFG:\s*"ims",\s*(\d+)', resp)
    if m1:
        return int(m1.group(1)), -1
    return None


def parse_mbn_list(resp: str) -> tuple[Optional[str], list[str]]:
    active: Optional[str] = None
    profiles: list[str] = []
    for ln in clean_at_lines(resp, "+QMBNCFG:"):
        m = re.match(r'\+QMBNCFG:\s*"List",(\d+),(\d+),(\d+),"([^"]+)"', ln)
        if not m:
            continue
        selected, activated, name = int(m.group(2)), int(m.group(3)), m.group(4)
        profiles.append(name)
        if selected == 1 or activated == 1:
            active = name
    return active, profiles


@dataclass
class ModemState:
    tty: str
    usb_path: str
    vid: str
    pid: str
    model: str
    firmware: str
    imei: str
    sim_status: str
    iccid: str
    operator: str
    usbcfg: Optional[UsbCfg]
    usbnet: Optional[int]
    nwscanmode: Optional[int]
    roamservice: Optional[int]
    ims: Optional[tuple[int, int]]
    mbn_autosel: Optional[int]
    mbn_active: Optional[str]
    mbn_profiles: list[str]


def query_modem_state(port: PortInfo) -> ModemState:
    with SerialAT(port.tty) as at:
        def get_single(cmd: str, prefix: str = "") -> str:
            ok, raw = at.send(cmd)
            if not ok:
                return raw or "ERROR"
            lines = clean_at_lines(raw, prefix)
            return lines[0] if lines else ""

        model = get_single("AT+CGMM")
        firmware = get_single("AT+QGMR")
        imei = get_single("AT+CGSN")

        ok_cpin, raw_cpin = at.send("AT+CPIN?")
        if ok_cpin:
            cpin_lines = clean_at_lines(raw_cpin, "+CPIN:")
            sim_status = cpin_lines[0].replace("+CPIN:", "").strip() if cpin_lines else "OK"
        else:
            sim_status = clean_at_lines(raw_cpin)[0] if clean_at_lines(raw_cpin) else "ERROR"

        ok_ccid, raw_ccid = at.send("AT+CCID")
        iccid = ""
        if ok_ccid:
            for ln in clean_at_lines(raw_ccid, "+CCID:"):
                iccid = ln.split(":", 1)[1].strip()

        ok_cops, raw_cops = at.send("AT+COPS?")
        operator = ""
        if ok_cops:
            for ln in clean_at_lines(raw_cops, "+COPS:"):
                m = re.search(r'"([^"]+)"', ln)
                if m:
                    operator = m.group(1)

        _, raw_usbcfg = at.send('AT+QCFG="usbcfg"')
        usbcfg = parse_usbcfg(raw_usbcfg)

        _, raw_usbnet = at.send('AT+QCFG="usbnet"')
        usbnet = parse_qcfg_int(raw_usbnet, "usbnet")

        _, raw_nw = at.send('AT+QCFG="nwscanmode"')
        nwscanmode = parse_qcfg_int(raw_nw, "nwscanmode")

        _, raw_roam = at.send('AT+QCFG="roamservice"')
        roamservice = parse_qcfg_int(raw_roam, "roamservice")

        _, raw_ims = at.send('AT+QCFG="ims"')
        ims = parse_ims(raw_ims)

        ok_auto, raw_auto = at.send('AT+QMBNCFG="AutoSel"')
        mbn_autosel = None
        if ok_auto:
            m = re.search(r'\+QMBNCFG:\s*"AutoSel",\s*(\d+)', raw_auto)
            if m:
                mbn_autosel = int(m.group(1))

        ok_list, raw_list = at.send('AT+QMBNCFG="List"', timeout=3.0)
        mbn_active, mbn_profiles = parse_mbn_list(raw_list) if ok_list else (None, [])

    return ModemState(
        tty=port.tty,
        usb_path=port.usb_path,
        vid=port.vid,
        pid=port.pid,
        model=model,
        firmware=firmware,
        imei=imei,
        sim_status=sim_status,
        iccid=iccid,
        operator=operator,
        usbcfg=usbcfg,
        usbnet=usbnet,
        nwscanmode=nwscanmode,
        roamservice=roamservice,
        ims=ims,
        mbn_autosel=mbn_autosel,
        mbn_active=mbn_active,
        mbn_profiles=mbn_profiles,
    )


def get_adb_transports_by_usb() -> dict[str, str]:
    """Return mapping of adb usb:<path> -> transport_id."""
    if not shutil.which("adb"):
        return {}
    run_cmd(["adb", "start-server"], timeout=5.0)
    rc, out, _ = run_cmd(["adb", "devices", "-l"], timeout=5.0)
    if rc != 0:
        return {}
    mapping: dict[str, str] = {}
    for ln in out.splitlines():
        if " device " not in ln:
            continue
        m_usb = re.search(r"\busb:([^\s]+)", ln)
        m_tid = re.search(r"\btransport_id:(\d+)", ln)
        if m_usb and m_tid:
            mapping[m_usb.group(1)] = m_tid.group(1)
    return mapping


def get_aplay_qdc507_cards() -> list[str]:
    if not shutil.which("aplay"):
        return []
    rc, out, _ = run_cmd(["aplay", "-l"], timeout=5.0)
    if rc != 0:
        return []
    return [ln.strip() for ln in out.splitlines() if ln.startswith("card ") and "QDC507" in ln]


def cellular_interfaces(net: Path = Path("/sys/class/net")) -> list[str]:
    """Name the network interfaces that hang off a supported modem, whatever they are called."""
    names: list[str] = []
    for iface in sorted(net.glob("*")):
        # The first ancestor with a USB identity is the device the interface belongs to.
        device = (iface / "device").resolve()
        for parent in (device, *device.parents):
            if (parent / "idVendor").is_file() and (parent / "idProduct").is_file():
                identity = tuple((parent / name).read_text().strip() for name in ("idVendor", "idProduct"))
                if identity in SUPPORTED_IDS:
                    names.append(iface.name)
                break
    return names


def check_network_protection() -> tuple[list[str], list[str]]:
    """Return (cellular_ifaces, default_routes)."""
    cellular: list[str] = []
    for name in cellular_interfaces():
        rc_ip, out_ip, _ = run_cmd(["ip", "-br", "link", "show", "dev", name], timeout=5.0)
        state = out_ip.split()[1] if rc_ip == 0 and len(out_ip.split()) > 1 else "状态未知"
        cellular.append(f"{name} {state}")
    rc_rt, out_rt, _ = run_cmd(["ip", "route", "show", "default"], timeout=5.0)
    routes = [ln.strip() for ln in out_rt.splitlines() if ln.strip()] if rc_rt == 0 else []
    return cellular, routes


def compute_qadbkey_response(challenge: str) -> str:
    """Compute the 15-char QADBKEY response using OpenSSL MD5-crypt."""
    if not shutil.which("openssl"):
        raise RuntimeError("未找到 openssl 命令，无法计算 QADBKEY 解锁应答。")
    rc, out, err = run_cmd(
        ["openssl", "passwd", "-1", "-salt", challenge, QADBKEY_KEY],
        timeout=5.0,
    )
    if rc != 0:
        raise RuntimeError(f"openssl 计算 QADBKEY 失败: {err.strip()}")
    hashed = out.strip()
    if "$" not in hashed:
        raise RuntimeError("openssl 输出格式异常，无法解析哈希。")
    tail = hashed.rsplit("$", 1)[-1]
    if len(tail) < 15:
        raise RuntimeError("openssl 哈希长度不足 15 位。")
    return tail[:15]


def parse_qadbkey_challenge(resp: str) -> Optional[str]:
    m = re.search(r'\+QADBKEY:\s*"?([0-9A-Za-z]+)"?', resp)
    if m:
        return m.group(1)
    for ln in clean_at_lines(resp):
        if re.fullmatch(r"[0-9A-Za-z]{6,16}", ln):
            return ln
    return None


class ModemManagerGuard:
    """Temporarily stop ModemManager while accessing AT serial ports directly."""

    def __init__(self, dry_run: bool = False) -> None:
        self.dry_run = dry_run
        self.was_active = False

    def __enter__(self) -> "ModemManagerGuard":
        if not shutil.which("systemctl"):
            return self
        rc, out, _ = run_cmd(["systemctl", "is-active", "ModemManager"], timeout=5.0)
        if rc == 0 and out.strip() == "active":
            self.was_active = True
            if self.dry_run:
                print("[提示] ModemManager 当前正在运行（预演模式不停止它，仅只读查询可能短时竞争串口）。")
            elif os.geteuid() == 0:
                print("[信息] 正在暂停 ModemManager 以避免串口冲突...")
                run_cmd(["systemctl", "stop", "ModemManager"], timeout=15.0)
        return self

    def __exit__(self, exc_type, exc, tb) -> None:
        if self.was_active and not self.dry_run and os.geteuid() == 0:
            print("[信息] 正在恢复 ModemManager...")
            run_cmd(["systemctl", "start", "ModemManager"], timeout=15.0)


def format_ims(ims: Optional[tuple[int, int]]) -> str:
    if ims is None:
        return "未知"
    if ims[1] < 0:
        return f"{ims[0]}"
    return f"{ims[0]},{ims[1]}"


def assess_unlock_status(st: ModemState, adb_map: dict[str, str]) -> list[str]:
    """Return human-readable notes on what is still locked or suboptimal."""
    gaps: list[str] = []
    if st.usbcfg is None:
        gaps.append("usbcfg 不可读")
    else:
        if st.usbcfg.vid != TARGET_VID or st.usbcfg.pid != TARGET_PID:
            gaps.append(f"USB ID 为 0x{st.usbcfg.vid:04x}:0x{st.usbcfg.pid:04x}（未切换为 2c7c:0125）")
        if st.usbcfg.adb != 1:
            gaps.append("ADB 接口未开启")
        if st.usbcfg.uac != 1:
            gaps.append("USB 声卡(UAC)未开启")
    if st.usb_path not in adb_map:
        gaps.append("ADB 设备未就绪")
    if st.usbnet != 1:
        gaps.append(f"usbnet={st.usbnet}（未设为 ECM=1）")
    if st.roamservice != 255:
        gaps.append(f"roamservice={st.roamservice}（非 255）")
    if st.ims is None or st.ims[0] != 1:
        gaps.append(f"IMS 开关={format_ims(st.ims)}（未置 1）")
    return gaps


def print_status_report(states: list[ModemState]) -> None:
    adb_map = get_adb_transports_by_usb()
    cards = get_aplay_qdc507_cards()
    cellular_ifaces, default_routes = check_network_protection()

    if not states:
        print("未发现 DJI / Quectel QDC507 模块（已检查 /dev/ttyUSB*）。")
        return

    print(f"共检测到 {len(states)} 个 DJI 4G 模块：\n")
    for idx, st in enumerate(states, start=1):
        gaps = assess_unlock_status(st, adb_map)
        overall = "已全部解锁" if not gaps else f"待处理（{'; '.join(gaps)}）"
        adb_tid = adb_map.get(st.usb_path)
        adb_str = f"在线 (transport_id={adb_tid})" if adb_tid else "未枚举"
        sim_line = st.sim_status
        if st.operator:
            sim_line += f" / 运营商={st.operator}"
        if st.iccid:
            sim_line += f" / ICCID={st.iccid}"

        print(f"[{idx}] IMEI: {st.imei}  状态: {overall}")
        print(f"    USB 路径: {st.usb_path} ({st.vid}:{st.pid})  AT 口: {st.tty}")
        print(f"    型号/固件: {st.model} / {st.firmware}")
        print(f"    SIM/网络: {sim_line}")
        print(f"    [网络] usbcfg={st.usbcfg.summary() if st.usbcfg else '未知'} | usbnet={st.usbnet}")
        print(f"    [4G  ] nwscanmode={st.nwscanmode} | roamservice={st.roamservice}")
        print(
            f"    [VoLTE] ims={format_ims(st.ims)} | MBN AutoSel={st.mbn_autosel} | Active={st.mbn_active or '未知'}"
        )
        print(f"    [声音] ADB={adb_str}")
        print()

    print("主机侧概览：")
    print(f"  USB 声卡 (aplay -l 含 QDC507): {len(cards)} 块")
    for c in cards:
        print(f"    - {c}")
    print(f"  蜂窝网口状态: {', '.join(cellular_ifaces) if cellular_ifaces else '无模块网口'}")
    print(f"  默认路由: {' | '.join(default_routes) if default_routes else '无默认路由'}")


def choose_backup_dir(cli_dir: Optional[str]) -> Path:
    if cli_dir:
        p = Path(cli_dir)
        p.mkdir(parents=True, exist_ok=True)
        return p
    return Path("/tmp")


def write_backup(state: ModemState, backup_dir: Path) -> Path:
    ts = datetime.now().strftime("%Y%m%d-%H%M%S")
    imei_clean = re.sub(r"[^0-9A-Za-z_-]", "", state.imei) or "unknown"
    path = backup_dir / f"unlock-backup-{imei_clean}-{ts}.json"
    payload = {
        "timestamp": datetime.now().isoformat(),
        "note": "QADBKEY response is intentionally excluded from backups.",
        "state": {
            **asdict(state),
            "usbcfg": asdict(state.usbcfg) if state.usbcfg else None,
        },
    }
    path.write_text(json.dumps(payload, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    return path


def select_targets(states: list[ModemState], args: argparse.Namespace) -> list[ModemState]:
    if args.all:
        return states
    if args.port:
        matched = [s for s in states if s.tty == args.port]
        if not matched:
            raise SystemExit(f"未找到指定串口 {args.port} 对应的 DJI 模块。")
        return matched
    if args.imei:
        matched = [s for s in states if s.imei == args.imei or s.imei.endswith(args.imei)]
        if not matched:
            raise SystemExit(f"未找到 IMEI 匹配 '{args.imei}' 的模块。")
        if len(matched) > 1:
            raise SystemExit(f"IMEI 后缀 '{args.imei}' 匹配到多个模块，请写全 IMEI 或改用 --port。")
        return matched

    if len(states) == 1:
        return states

    if not sys.stdin.isatty():
        raise SystemExit("检测到多个模块且当前非交互终端，请指定 --imei、--port 或 --all。")

    print("检测到多个 DJI 模块，请选择要解锁的目标：")
    adb_map = get_adb_transports_by_usb()
    for i, st in enumerate(states, start=1):
        gaps = assess_unlock_status(st, adb_map)
        tag = "已解锁" if not gaps else "待解锁"
        print(f"  [{i}] IMEI={st.imei} ({st.tty}, usb={st.usb_path}, {st.firmware}) -> {tag}")
    print("  [a] 全部解锁")
    choice = input("输入编号或 a [默认取消]: ").strip().lower()
    if choice == "a":
        return states
    if choice.isdigit() and 1 <= int(choice) <= len(states):
        return [states[int(choice) - 1]]
    raise SystemExit("已取消操作。")


def wait_for_reenumeration(imei: str, timeout: float = 45.0) -> Optional[PortInfo]:
    """Wait until the modem disappears and re-appears on USB with matching IMEI."""
    deadline = time.monotonic() + timeout
    saw_gone = False
    time.sleep(2.0)
    while time.monotonic() < deadline:
        ports = discover_at_ports()
        found_match: Optional[PortInfo] = None
        for p in ports:
            try:
                with SerialAT(p.tty) as at:
                    ok, raw = at.send("AT+CGSN", timeout=1.0)
                    if ok and imei in raw:
                        found_match = p
                        break
            except OSError:
                continue
        if found_match is None:
            saw_gone = True
        elif saw_gone:
            return found_match
        time.sleep(1.5)
    # Fallback: if reboot happened too fast to observe disappearance, return current match if any.
    for p in discover_at_ports():
        try:
            with SerialAT(p.tty) as at:
                ok, raw = at.send("AT+CGSN", timeout=1.0)
                if ok and imei in raw:
                    return p
        except OSError:
            continue
    return None


def unlock_one_modem(st: ModemState, args: argparse.Namespace) -> bool:
    adb_map = get_adb_transports_by_usb()
    adb_online = st.usb_path in adb_map

    actions: list[tuple[str, str, Optional[str]]] = []
    # Each action: (category, description, at_command_or_special)
    if not args.skip_network:
        if args.force or st.usbnet != 1:
            actions.append(("网络", "切换 USB 网卡模式为 ECM (usbnet=1)", 'AT+QCFG="usbnet",1'))

    if not args.skip_4g:
        if args.nwscanmode != "keep":
            target_nw = int(args.nwscanmode)
            if args.force or st.nwscanmode != target_nw:
                label = "仅 LTE (4G)" if target_nw == 3 else "自动 (2G/3G/4G)"
                actions.append(("4G", f"设置搜网制式为 {label} (nwscanmode={target_nw})", f'AT+QCFG="nwscanmode",{target_nw}'))
        if args.roam != "keep":
            target_roam = int(args.roam)
            if args.force or st.roamservice != target_roam:
                actions.append(("4G", f"允许漫游服务 (roamservice={target_roam})", f'AT+QCFG="roamservice",{target_roam}'))

    if not args.skip_volte:
        if args.force or st.ims is None or st.ims[0] != 1:
            actions.append(("VoLTE", '开启 IMS 覆盖 (AT+QCFG="ims",1)', 'AT+QCFG="ims",1'))
        if args.mbn:
            if args.mbn not in st.mbn_profiles and st.mbn_profiles:
                raise RuntimeError(
                    f"模块 {st.imei} 不包含 MBN 配置 '{args.mbn}'；可选列表: {', '.join(st.mbn_profiles)}"
                )
            actions.append(("VoLTE", f"关闭 MBN 自动选择并切换为 {args.mbn}", '__MBN_SELECT__'))

    need_qadbkey = False
    if not args.skip_voice:
        if args.force or not (st.usbcfg and st.usbcfg.adb == 1 and adb_online):
            need_qadbkey = True
            actions.append(("声音", "查询挑战码并用 MD5-crypt 提交 QADBKEY 解锁 Root ADB（密钥脱敏）", "__QADBKEY__"))

    # usbcfg covers both network (VID/PID 0x2C7C:0x0125) and voice (adb=1, uac=1).
    want_usbcfg = not (args.skip_network and args.skip_voice)
    if want_usbcfg:
        cur_vid = st.usbcfg.vid if st.usbcfg else None
        cur_pid = st.usbcfg.pid if st.usbcfg else None
        cur_bits = st.usbcfg.bits if st.usbcfg else [1, 1, 1, 1, 1, 0, 0]
        target_vid = TARGET_VID if not args.skip_network else (cur_vid or TARGET_VID)
        target_pid = TARGET_PID if not args.skip_network else (cur_pid or TARGET_PID)
        target_bits = list(cur_bits)
        if not args.skip_network:
            for i in range(5):
                target_bits[i] = 1
        if not args.skip_voice:
            target_bits[5] = 1
            target_bits[6] = 1
        if args.force or cur_vid != target_vid or cur_pid != target_pid or cur_bits != target_bits:
            bits_csv = ",".join(str(b) for b in target_bits)
            cmd = f'AT+QCFG="usbcfg",0x{target_vid:04X},0x{target_pid:04X},{bits_csv}'
            actions.append(("网络+声音", f"设置 usbcfg 组合 ({cmd})", cmd))

    print(f"\n=== 目标模块 IMEI={st.imei} ({st.tty}, usb={st.usb_path}, 固件={st.firmware}) ===")
    if not actions:
        print("该模块各项配置已满足解锁目标，无需写入任何修改。（如需强制重刷请加 --force）")
        return True

    for cat, desc, cmd in actions:
        shown_cmd = cmd if cmd and not cmd.startswith("__") else "(动态指令)"
        print(f"  - [{cat}] {desc} -> {shown_cmd}")

    if args.dry_run:
        print("[预演] 以上操作未实际下发。")
        return True

    if not args.yes:
        if not sys.stdin.isatty():
            raise SystemExit("非交互模式请传 --yes 确认执行写入。")
        ans = input("确认执行以上修改并重启模块？[y/N]: ").strip().lower()
        if ans not in ("y", "yes"):
            print("已跳过该模块。")
            return False

    backup_dir = choose_backup_dir(args.backup_dir)
    backup_path = write_backup(st, backup_dir)
    print(f"[备份] 已保存修改前基线: {backup_path}")

    with SerialAT(st.tty) as at:
        for cat, desc, cmd in actions:
            if cmd == "__QADBKEY__":
                ok_q, raw_q = at.send("AT+QADBKEY?", timeout=2.0)
                if not ok_q:
                    raise RuntimeError(f"AT+QADBKEY? 查询失败: {raw_q}")
                challenge = parse_qadbkey_challenge(raw_q)
                if not challenge:
                    raise RuntimeError(f"无法解析 AT+QADBKEY? 挑战码: {raw_q}")
                resp_hash = compute_qadbkey_response(challenge)
                ok_set, raw_set = at.send(f'AT+QADBKEY="{resp_hash}"', timeout=2.0)
                del resp_hash
                if not ok_set:
                    raise RuntimeError(f"AT+QADBKEY 解锁写入失败: {raw_set}")
                print(f"[完成] [{cat}] Root ADB 解锁成功（challenge={challenge}, response=<redacted>）")
            elif cmd == "__MBN_SELECT__":
                for sub_cmd in (
                    'AT+QMBNCFG="AutoSel",0',
                    f'AT+QMBNCFG="Select","{args.mbn}"',
                ):
                    ok_m, raw_m = at.send(sub_cmd, timeout=3.0)
                    if not ok_m:
                        raise RuntimeError(f"MBN 指令失败 ({sub_cmd}): {raw_m}")
                print(f"[完成] [{cat}] 已设置 MBN={args.mbn}")
            else:
                assert cmd is not None
                ok_c, raw_c = at.send(cmd, timeout=2.0)
                if not ok_c:
                    raise RuntimeError(f"指令失败 ({cmd}): {raw_c}")
                print(f"[完成] [{cat}] {cmd} -> OK")

        if args.no_reboot:
            print("[提示] 已指定 --no-reboot，模块将在下次重启（AT+CFUN=1,1 或重新插拔）后使 usbcfg 等配置生效。")
            return True

        print("[重启] 发送 AT+CFUN=1,1，等待模块重新枚举...")
        at.send("AT+CFUN=1,1", timeout=2.0)

    new_port = wait_for_reenumeration(st.imei, timeout=45.0)
    if new_port is None:
        print("[警告] 45 秒内未等到模块重新枚举，请检查 USB 连接或稍后运行 status 子命令核对。")
        return False

    # Give ADB/UAC/networkd udev rules a couple of seconds to settle.
    time.sleep(4.0)
    after = query_modem_state(new_port)
    adb_after = get_adb_transports_by_usb()
    tid = adb_after.get(after.usb_path)
    print(f"\n[验收] 模块 {after.imei} 已重枚举为 {after.tty} (usb={after.usb_path}, {after.vid}:{after.pid})")
    print(f"       usbcfg={after.usbcfg.summary() if after.usbcfg else '未知'}")
    print(f"       usbnet={after.usbnet} | nwscanmode={after.nwscanmode} | roamservice={after.roamservice} | ims={format_ims(after.ims)}")

    if tid:
        _, id_out, _ = run_cmd(["adb", "-t", tid, "shell", "id; uname -r"], timeout=5.0)
        adb_info = " | ".join(ln.strip() for ln in id_out.splitlines() if ln.strip())
        print(f"       ADB: transport_id={tid} ({adb_info})")
    else:
        print("       ADB: 尚未出现在 adb devices -l（若刚重启请稍等数秒再检查）")

    cards = get_aplay_qdc507_cards()
    print(f"       主机 QDC507 声卡数: {len(cards)}")
    cellular_ifaces, default_routes = check_network_protection()
    print(f"       蜂窝网口: {', '.join(cellular_ifaces) if cellular_ifaces else '无'} | 默认路由: {' | '.join(default_routes)}")
    return True


def build_parser() -> argparse.ArgumentParser:
    epilog = """\
解锁包含的四项能力说明：
  1. 网络（USB 身份与 ECM 网卡）：
     - 若模块处于原厂 2ca3:4006，自动绑定内核 option 驱动获取 AT 串口
     - 设置 AT+QCFG="usbnet",1（标准 ECM 免驱网卡）
     - 设置 AT+QCFG="usbcfg",0x2C7C,0x0125,1,1,1,1,1,1,1（统一为移远标准 ID）
  2. 4G 与漫游：
     - 搜网制式默认不改；--nwscanmode 可改为自动或仅 4G（仅 4G 时，不支持 VoLTE 的卡收不到来电）
     - 设置 AT+QCFG="roamservice",255（允许漫游服务）
  3. VoLTE / IMS：
     - 设置 AT+QCFG="ims",1（开启 IMS 覆盖；若需切换 MBN 可加 --mbn ROW_Generic_3GPP）
  4. 声音（Root ADB + USB 声卡）：
     - 通过 AT+QADBKEY? 读取挑战码并用 MD5-crypt 计算应答解锁 Root ADB（不回显密钥）
     - 在 usbcfg 中打开 adb=1 与 uac=1，重启后配合 djisimbox --voice 自动加载音频驱动

常用示例：
  sudo ./dji-modem-unlock.py status
  sudo ./dji-modem-unlock.py unlock --imei 1234 --dry-run
  sudo ./dji-modem-unlock.py unlock --imei 1234 --yes
  sudo ./dji-modem-unlock.py unlock --all --yes
"""
    parser = argparse.ArgumentParser(
        prog="dji-modem-unlock.py",
        description="DJI 4G 模块（QDC507）统一状态检查与一键解锁工具（网络 / 4G / VoLTE / 声音）。",
        epilog=epilog,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    sub = parser.add_subparsers(dest="command", required=True, metavar="子命令")

    p_status = sub.add_parser(
        "status",
        help="扫描所有已连接的 DJI 模块并展示网络、4G、VoLTE 与声音解锁状态",
        description="扫描 USB 与 AT 串口，汇总每个模块及主机 ADB/声卡/网口保护状态（只读，不写入模块）。",
    )
    p_status.set_defaults(func=cmd_status)

    p_unlock = sub.add_parser(
        "unlock",
        help="对指定或全部 DJI 模块执行四项解锁（支持 --dry-run 预演）",
        description="按四项解锁目标检查当前配置，备份基线后仅下发缺失的配置，并重启验收。",
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    target_grp = p_unlock.add_mutually_exclusive_group()
    target_grp.add_argument("--imei", help="按完整 IMEI 或 IMEI 尾号选择目标模块（例如 1234）")
    target_grp.add_argument("--port", help="按串口路径选择目标模块（例如 /dev/ttyUSB6）")
    target_grp.add_argument("--all", action="store_true", help="对当前连接的所有 DJI 模块执行解锁")

    p_unlock.add_argument("--dry-run", action="store_true", help="仅预演将要下发的指令，不写入任何修改")
    p_unlock.add_argument("-y", "--yes", action="store_true", help="跳过交互确认，直接执行写入并重启")
    p_unlock.add_argument("--no-reboot", action="store_true", help="写入配置后不执行 AT+CFUN=1,1 重启")
    p_unlock.add_argument("--force", action="store_true", help="即使当前状态已达标也强制重新下发全部指令")

    p_unlock.add_argument(
        "--nwscanmode",
        choices=("3", "0", "keep"),
        default="keep",
        help="搜网制式：keep=保持现状（默认），0=自动，3=仅 LTE/4G；仅 4G 时，不支持 VoLTE 的卡收不到来电",
    )
    p_unlock.add_argument(
        "--roam",
        choices=("255", "keep"),
        default="255",
        help="漫游设置：255=允许漫游（默认），keep=保持现状",
    )
    p_unlock.add_argument(
        "--mbn",
        default=None,
        help="可选：关闭 AutoSel 并切换到指定 MBN（例如 ROW_Generic_3GPP）；默认保留当前 AutoSel",
    )
    p_unlock.add_argument("--skip-network", action="store_true", help="跳过网络解锁（usbnet / USB VID:PID）")
    p_unlock.add_argument("--skip-4g", action="store_true", help="跳过 4G 与漫游解锁（nwscanmode / roamservice）")
    p_unlock.add_argument("--skip-volte", action="store_true", help="跳过 VoLTE / IMS 解锁")
    p_unlock.add_argument("--skip-voice", action="store_true", help="跳过声音解锁（QADBKEY / adb / uac）")
    p_unlock.add_argument("--backup-dir", default=None, help="修改前基线 JSON 备份目录（默认 /tmp）")
    p_unlock.set_defaults(func=cmd_unlock)

    return parser


def scan_all_modems() -> list[ModemState]:
    for note in ensure_option_driver_bound():
        print(f"[驱动] {note}")
    ports = discover_at_ports()
    return [query_modem_state(p) for p in ports]


def cmd_status(_args: argparse.Namespace) -> int:
    with ModemManagerGuard(dry_run=True):
        states = scan_all_modems()
    print_status_report(states)
    return 0


def cmd_unlock(args: argparse.Namespace) -> int:
    if not args.dry_run and os.geteuid() != 0:
        print("提示：非 root 执行可能无法写串口或启停 ModemManager；建议使用 sudo。", file=sys.stderr)

    with ModemManagerGuard(dry_run=args.dry_run):
        states = scan_all_modems()
        if not states:
            print("未发现任何可用的 DJI 模块 AT 串口。", file=sys.stderr)
            return 1
        targets = select_targets(states, args)
        all_ok = True
        for st in targets:
            if not unlock_one_modem(st, args):
                all_ok = False
    return 0 if all_ok else 1


def main(argv: Optional[list[str]] = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    return args.func(args)


if __name__ == "__main__":
    raise SystemExit(main())

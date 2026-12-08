"""Call-audio loader against a fake adb that models several modems."""

import hashlib
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


LOADER = Path(__file__).resolve().parents[1] / "deploy" / "voice" / "load.sh"

# Each modem is FIXTURE/modems/<transport id>/ with a kernel file, an optional loaded marker
# and pushed files under tmp/. Like the real adb, `shell` reads stdin.
FAKE_ADB = r"""#!/usr/bin/env bash
m=$FIXTURE/modems
case $1 in
  start-server) exit 0 ;;
  devices)
    echo 'List of devices attached'
    for d in "$m"/*; do echo "(no serial number)     device usb:1-1 product:x model:x device:x transport_id:${d##*/}"; done
    exit 0 ;;
  -t) d=$m/$2; shift 2 ;;
  *) exit 1 ;;
esac
case $1 in
  push) mkdir -p "$d/tmp"; cp "$2" "$d/tmp/${3##*/}"; exit ;;
  shell) shift; cat >/dev/null; cmd="$*" ;;
esac
echo "$cmd" >>"$d/log"
case $cmd in
  'uname -r') cat "$d/kernel" ;;
  'cat /proc/modules') [[ -e $d/loaded ]] && echo 'qdc507_voice 16384 0 - Live 0xbf000000 (O)' ;;
  chmod*) ;;
  'sha256sum /tmp/'*) f=$d/tmp/${cmd##*/}; [[ -f $f ]] && sha256sum "$f" ;;
  insmod*) touch "$d/loaded" ;;
  'ls /dev/snd/pcmC0D4p') [[ -e $d/loaded ]] && echo /dev/snd/pcmC0D4p ;;
esac
exit 0
"""


class VoiceLoadTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="djisimbox-voice-test-")
        self.addCleanup(temporary.cleanup)
        self.fixture = Path(temporary.name)
        self.runtime = self.fixture / "voice"
        self.runtime.mkdir()
        lines = ["KERNEL_RELEASE=3.18.44"]
        for name in ("qdc507_aprv3.ko", "qdc507_voice.ko"):
            data = name.encode()
            (self.runtime / name).write_bytes(data)
            lines.append(f"{hashlib.sha256(data).hexdigest()}  {name}  0644")
        (self.runtime / "runtime.manifest").write_text("\n".join(lines) + "\n")
        fakebin = self.fixture / "bin"
        fakebin.mkdir()
        (fakebin / "adb").write_text(FAKE_ADB)
        (fakebin / "adb").chmod(0o755)
        self.env = dict(os.environ, FIXTURE=str(self.fixture), DJISIMBOX_VOICE_DIR=str(self.runtime),
                        DJISIMBOX_VOICE_WAIT_ADB="1", PATH=f"{fakebin}:{os.environ['PATH']}")

    def modem(self, tid, kernel="3.18.44", loaded=False):
        modem = self.fixture / "modems" / str(tid)
        modem.mkdir(parents=True)
        (modem / "kernel").write_text(kernel + "\n")
        if loaded:
            (modem / "loaded").touch()
        return modem

    def run_loader(self):
        # systemd gives the loader /dev/null; an inherited open pipe would block the fake adb's read.
        return subprocess.run([str(LOADER)], text=True, capture_output=True, timeout=20, env=self.env,
                              stdin=subprocess.DEVNULL)

    def test_loads_every_matching_modem_and_skips_others(self):
        fresh = self.modem(1)
        self.modem(2, loaded=True)
        other = self.modem(3, kernel="4.14.0")
        second = self.modem(4)
        result = self.run_loader()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.splitlines(), [
            "transport 1: runtime loaded",
            "transport 2: runtime already loaded",
            "transport 3: kernel '4.14.0' is not 3.18.44, skipped",
            "transport 4: runtime loaded",
            "modems in ADB mode: 4, ready: 3",
        ])
        for modem in (fresh, second):
            self.assertEqual(sorted(p.name for p in (modem / "tmp").iterdir()), ["qdc507_aprv3.ko", "qdc507_voice.ko"])
        self.assertFalse((other / "tmp").exists())

    def test_modem_copy_mismatch_skips_insmod(self):
        modem = self.modem(1)
        (self.fixture / "bin" / "adb").write_text(FAKE_ADB.replace(
            'cp "$2" "$d/tmp/${3##*/}"', 'echo corrupt >"$d/tmp/${3##*/}"'))
        result = self.run_loader()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("transport 1: qdc507_aprv3.ko checksum mismatch in the modem", result.stdout)
        self.assertIn("ready: 0", result.stdout)
        self.assertNotIn("insmod", (modem / "log").read_text())

    def test_local_checksum_mismatch_stops_before_adb(self):
        self.modem(1)
        (self.runtime / "qdc507_voice.ko").write_bytes(b"tampered")
        result = self.run_loader()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("checksum mismatch", result.stdout)
        self.assertFalse((self.fixture / "modems" / "1" / "log").exists())


if __name__ == "__main__":
    unittest.main()

"""Checks the modem tool's view of the host; nothing here talks to a modem."""

import importlib.util
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).resolve().parents[1] / "modem" / "scripts" / "dji-modem-unlock.py"


def load():
    spec = importlib.util.spec_from_file_location("modem_tool", SCRIPT)
    module = importlib.util.module_from_spec(spec)
    # Dataclasses look their module up while the script runs.
    import sys
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


class CellularInterfaces(unittest.TestCase):
    def test_found_by_usb_identity_whatever_their_name(self):
        tool = load()
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            net = root / "net"
            net.mkdir()
            devices = {
                "usb0": ("2c7c", "0125"),  # A modem under a kernel name.
                "enx020000000001": ("2ca3", "4006"),  # A modem in its factory state.
                "enx020000000002": ("0bda", "8153"),  # A USB Ethernet adapter.
            }
            for number, (name, (vendor, product)) in enumerate(devices.items(), start=1):
                usb = root / "devices" / f"usb1/1-{number}"
                interface = usb / f"1-{number}:1.0"
                interface.mkdir(parents=True)
                (usb / "idVendor").write_text(vendor + "\n")
                (usb / "idProduct").write_text(product + "\n")
                (net / name).mkdir()
                (net / name / "device").symlink_to(interface)
            (net / "lo").mkdir()  # Virtual interfaces have no device.
            self.assertEqual(tool.cellular_interfaces(net), ["enx020000000001", "usb0"])


class Defaults(unittest.TestCase):
    def test_search_mode_is_left_alone(self):
        self.assertEqual(load().build_parser().parse_args(["unlock", "--all"]).nwscanmode, "keep")


if __name__ == "__main__":
    unittest.main()

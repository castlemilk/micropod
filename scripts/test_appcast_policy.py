import json
from pathlib import Path
import subprocess
import sys
import unittest

import appcast_policy as policy

ROOT = Path(__file__).resolve().parents[1]


class AppcastOffersTests(unittest.TestCase):
    """`release_verify.sh` asks the live feed whether it offers a release."""

    def test_installable_item_reports_its_enclosure(self):
        offer = policy.offered((ROOT / "landing/qualification-appcast.xml").read_text(), "v0.13.9")
        self.assertEqual(offer["kind"], "installable")
        self.assertEqual(offer["url"], "https://github.com/castlemilk/micropod/releases/download/v0.13.9/Micropod.dmg")
        self.assertEqual(offer["length"], 158837024)
        self.assertEqual(offer["source"], "262b8f96f3dd1629a76181c2e97965cc5a6c1dde")
        self.assertEqual(offer["minimumUpdateVersion"], "0.13.6")

    def test_informational_item_reports_its_link(self):
        offer = policy.offered((ROOT / "landing/appcast.xml").read_text(), "0.12.6")
        self.assertEqual(offer["kind"], "informational")
        self.assertEqual(offer["link"], "https://github.com/castlemilk/micropod/releases/tag/v0.12.6")

    def test_a_tag_build_is_on_no_feed(self):
        for feed in ("appcast.xml", "qualification-appcast.xml"):
            self.assertIsNone(policy.offered((ROOT / "landing" / feed).read_text(), "0.14.1"))

    def test_cli_exits_3_when_the_version_is_absent(self):
        xml = (ROOT / "landing/appcast.xml").read_text()
        script = str(ROOT / "scripts/appcast_policy.py")
        missing = subprocess.run([sys.executable, script, "--offers", "0.14.1"], input=xml, text=True,
                                 capture_output=True)
        self.assertEqual(missing.returncode, 3)
        self.assertEqual(json.loads(missing.stdout), None)
        present = subprocess.run([sys.executable, script, "--offers", "0.12.2"], input=xml, text=True,
                                 capture_output=True, check=True)
        self.assertEqual(json.loads(present.stdout)["kind"], "installable")


class InformationalDescriptionTests(unittest.TestCase):
    def test_announcement_text_is_not_tied_to_one_release(self):
        xml = (ROOT / "landing/appcast.xml").read_text()
        updated = policy.update_feed(xml, {
            "version": "0.14.2", "url": "https://github.com/castlemilk/micropod/releases/tag/v0.14.2",
            "informational": True, "pubDate": "Tue, 01 Dec 2026 00:00:00 GMT"})
        item = updated[updated.index("<item>"):updated.index("</item>")]
        self.assertNotIn("Cache visibility", item)
        self.assertIn("Micropod 0.14.2 is available", item)


if __name__ == "__main__":
    unittest.main()

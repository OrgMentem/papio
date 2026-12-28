#!/usr/bin/env python3
"""Regression tests for direct-distribution release metadata."""

from __future__ import annotations

import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


ROOT = Path(__file__).resolve().parent.parent
SCRIPT = ROOT / "scripts" / "release_metadata.py"


class ExtensionVersionTest(unittest.TestCase):
    def test_invalid_bump_leaves_both_versions_unchanged(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            extension = Path(directory) / "extension"
            extension.mkdir()
            files = [extension / name for name in ("manifest.json", "package.json")]
            original = '{\n  "version": "1.2.3"\n}\n'
            for path in files:
                path.write_text(original, encoding="utf-8")
            for version in ("1.2", "1.2.3.4", "01.2.3", "0.0.0", "1.2.65536"):
                with self.subTest(version=version):
                    result = subprocess.run(
                        [sys.executable, str(SCRIPT), "bump-extension",
                         "--repo-root", directory, "--version", version],
                        capture_output=True, text=True,
                    )
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("bump-extension:", result.stderr)
                    for path in files:
                        self.assertEqual(path.read_text(encoding="utf-8"), original)


class ReleaseManifestTest(unittest.TestCase):
    def test_records_the_bundled_zotio_version(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            output = root / "release-manifest.json"
            subprocess.run(
                [
                    sys.executable,
                    str(SCRIPT),
                    "release-manifest",
                    "--directory",
                    str(root),
                    "--output",
                    str(output),
                    "--version",
                    "0.10.1",
                    "--papio-commit",
                    "papio-commit",
                    "--papio-version",
                    "0.10.1",
                    "--zotio-commit",
                    "zotio-commit",
                    "--zotio-version",
                    "0.13.0",
                    "--extension-version",
                    "0.5.0",
                    "--license-method",
                    "test",
                ],
                check=True,
                cwd=ROOT,
            )
            manifest = json.loads(output.read_text(encoding="utf-8"))

        self.assertEqual(manifest["components"]["papio"]["version"], "0.10.1")
        self.assertEqual(manifest["components"]["zotio"]["version"], "0.13.0")


class BundledZotioCompatibilityTest(unittest.TestCase):
    CAPABILITIES = [
        {"path": "items get", "operation": "read"},
        {"path": "attachments add", "operation": "write", "write_target": "web_api"},
    ]

    def compat(
        self, capabilities: object, version: str = "zotio 0.36.0-8-geaf5a5d3",
        papio_version: str = "0.10.1",
    ) -> subprocess.CompletedProcess[str]:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            sources = {
                "extension/manifest.json": '{"version": "0.5.0"}',
                "extension/package.json": '{"version": "0.5.0"}',
                "extension/src/background.ts": 'export const MIN_DAEMON_VERSION = "0.1.0";\n',
                "internal/browser/bridge.go": 'const MinExtensionVersion = "0.1.0"\n',
                "internal/zotio/client.go": (
                    'const (\n\tMinimumVersion = "0.10.0"\n)\n\n'
                    "var RequiredCapabilities = map[string]string{\n"
                    '\t"items get":       "read",\n'
                    "\t// Uploads the validated PDF.\n"
                    '\t"attachments add": "write",\n'
                    "}\n\n"
                    'var attachmentWriteTargets = []string{"web_api", "connector"}\n'
                ),
                "capabilities.json": json.dumps(capabilities),
                "zotio": (
                    f"#!{sys.executable}\n"
                    "import pathlib, sys\n"
                    'if sys.argv[1:] == ["version", "--agent"]:\n'
                    f"    print({version!r})\n"
                    'elif sys.argv[1:] == ["capabilities"]:\n'
                    '    print(pathlib.Path(__file__).with_name("capabilities.json").read_text())\n'
                    "else:\n"
                    "    sys.exit(2)\n"
                ),
            }
            for relative, content in sources.items():
                path = root / relative
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text(content, encoding="utf-8")
            binary = root / "zotio"
            binary.chmod(0o755)
            return subprocess.run(
                [
                    sys.executable,
                    str(SCRIPT),
                    "compat",
                    "--repo-root",
                    str(root),
                    "--papio-version",
                    papio_version,
                    "--zotio-binary",
                    str(binary),
                ],
                check=False,
                capture_output=True,
                text=True,
            )

    def test_daemon_prerelease_at_stable_floor_is_too_old(self) -> None:
        result = self.compat(self.CAPABILITIES, papio_version="0.1.0-rc.1")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("FAIL extension daemon floor", result.stdout)
        result = self.compat(self.CAPABILITIES, papio_version="0.1.0+build-1")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_accepts_both_capability_output_shapes(self) -> None:
        for output in (self.CAPABILITIES, {"meta": {}, "results": self.CAPABILITIES}):
            with self.subTest(shape=type(output).__name__):
                result = self.compat(output)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_rejects_a_zotio_papio_would_refuse_at_runtime(self) -> None:
        items_get, attachments_add = self.CAPABILITIES
        cases = {
            "missing 'attachments add'": [items_get],
            "reports operation 'write'": [{**items_get, "operation": "write"}, attachments_add],
            "reports write target 'ftp'": [items_get, {**attachments_add, "write_target": "ftp"}],
            "not a capability list": {"meta": {}},
        }
        for detail, capabilities in cases.items():
            with self.subTest(detail=detail):
                result = self.compat(capabilities)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("PASS bundled zotio floor", result.stdout)
                self.assertIn("FAIL bundled zotio capabilities", result.stdout)
                self.assertIn(detail, result.stdout)

    def test_rejects_a_version_line_the_runtime_cannot_parse(self) -> None:
        result = self.compat(self.CAPABILITIES, version="zotio 0.36.0 (dirty)")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("FAIL bundled zotio floor", result.stdout)


if __name__ == "__main__":
    unittest.main()

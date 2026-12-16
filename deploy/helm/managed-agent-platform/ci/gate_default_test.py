#!/usr/bin/env python3
"""Verify Helm chart defaults enable executor.gateImage with a real release ref."""
import re
import subprocess
import unittest
from pathlib import Path

CHART = Path(__file__).resolve().parents[1]


def extract_top_level_block(text: str, key: str) -> str:
    match = re.search(rf"(?ms)^{re.escape(key)}:\n(.*?)(?=^\S|\Z)", text)
    if not match:
        raise AssertionError(f"missing top-level {key!r} block")
    return match.group(1)


def extract_yaml_scalar(block: str, key: str, indent: int = 2) -> str:
    prefix = " " * indent
    match = re.search(rf'(?m)^{prefix}{re.escape(key)}:\s*("([^"]*)"|\'([^\']*)\'|([^\s#]+))', block)
    if not match:
        raise AssertionError(f"missing key {key!r} at indent {indent}")
    for group in (match.group(2), match.group(3), match.group(4)):
        if group is not None:
            return group
    return ""


class GateDefaultTest(unittest.TestCase):
    def test_default_values_enable_shippable_gate_image(self):
        chart_text = (CHART / "Chart.yaml").read_text()
        values_text = (CHART / "values.yaml").read_text()

        app_match = re.search(r'(?m)^appVersion:\s*"([^"]+)"', chart_text)
        self.assertIsNotNone(app_match, "Chart.yaml must define quoted appVersion")
        app_version = app_match.group(1).strip()

        image_block = extract_top_level_block(values_text, "image")
        registry = extract_yaml_scalar(image_block, "registry")
        repository = extract_yaml_scalar(image_block, "repository")
        expected = f"{registry}/{repository}/gate:{app_version}"

        executor_block = extract_top_level_block(values_text, "executor")
        gate_image = extract_yaml_scalar(executor_block, "gateImage")
        self.assertTrue(gate_image, "executor.gateImage must be non-empty by default")
        self.assertEqual(
            gate_image,
            expected,
            f"executor.gateImage ({gate_image!r}) must match the chart's published gate image ({expected!r})",
        )

    def render(self, *args, values=None):
        return subprocess.run(
            ["helm", "template", "t", str(CHART), "-f", str(CHART / "ci/example-values.yaml"),
             "--show-only", "templates/executor-deployment.yaml", *args],
            input=values, capture_output=True, text=True,
        )

    def test_gate_is_wired_for_default_and_custom_images(self):
        chart = subprocess.check_output(["helm", "show", "chart", str(CHART)], text=True)
        version = re.search(r"(?m)^appVersion: (\S+)$", chart).group(1)
        default = f"ghcr.io/opensdlc-dev/managed-agent-platform/gate:{version}"
        for image, args in [(default, []), ("reg/gate:v1", ["--set", "executor.gateImage=reg/gate:v1"])]:
            with self.subTest(image=image):
                result = self.render("--kube-version", "1.29.0", *args)
                self.assertEqual(result.returncode, 0, result.stderr)
                for key, value in [
                    ("EXECUTOR_GATE_IMAGE", image),
                    ("CONTROLPLANE_URL", "http://t-managed-agent-platform-controlplane.default.svc:8080"),
                ]:
                    self.assertEqual(result.stdout.count(f"- name: {key}\n"), 1)
                    self.assertRegex(result.stdout, rf'(?m)- name: {key}\n\s+value: "{re.escape(value)}"$')

    def test_gate_cannot_be_disabled(self):
        result = self.render("--set", "executor.gateImage=")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("executor.gateImage is required", result.stderr)
        for value in ['""', '"   "', "null", "false", "123456789", "1.5", "{}", "[]"]:
            with self.subTest(value=value):
                result = self.render("-f", "-", values=f"executor:\n  gateImage: {value}\n")
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("executor.gateImage is required", result.stderr)

    def test_extra_env_cannot_override_gate_settings(self):
        for name in ["EXECUTOR_GATE_IMAGE", "CONTROLPLANE_URL"]:
            with self.subTest(name=name):
                env = f'executor:\n  extraEnv:\n    - name: {name}\n      value: ""\n'
                result = self.render("-f", "-", values=env)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(f"executor.extraEnv cannot override {name}", result.stderr)
        ok = self.render("--set", "executor.extraEnv[0].name=WEBTOOL_ALLOWED_DOMAINS",
                         "--set", "executor.extraEnv[0].value=example.com")
        self.assertEqual(ok.returncode, 0, ok.stderr)
        self.assertIn("- name: WEBTOOL_ALLOWED_DOMAINS", ok.stdout)

    def test_chart_requires_native_sidecars(self):
        for version in ["1.26", "1.28.15"]:
            with self.subTest(version=version):
                result = self.render("--kube-version", version)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("chart requires kubeVersion: >=1.29.0-0", result.stderr)


if __name__ == "__main__":
    unittest.main(verbosity=2)

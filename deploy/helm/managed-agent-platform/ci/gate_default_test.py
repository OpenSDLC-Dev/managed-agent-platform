#!/usr/bin/env python3
"""Check the required sandbox gate image, network settings and runtime compatibility."""
import json
import os
import re
import subprocess
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from tempfile import TemporaryDirectory
from threading import Thread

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


class Discovery(BaseHTTPRequestHandler):
    """Supply the version and resource mappings needed by helm template --validate."""

    # Serve the kinds in the example deployment so permitted cases can render
    # all the way through REST mapping on both Helm 3 and Helm 4.
    kinds = {
        "v1": "ConfigMap Namespace Secret Service ServiceAccount",
        "apps/v1": "Deployment StatefulSet",
        "networking.k8s.io/v1": "NetworkPolicy Ingress",
        "rbac.authorization.k8s.io/v1": "Role RoleBinding",
        "policy/v1": "PodDisruptionBudget",
    }

    def do_GET(self):
        major, minor, _ = self.server.version.lstrip("v").split(".", 2)
        groups = []
        paths = {
            "/version": {"major": major, "minor": minor, "gitVersion": self.server.version},
            "/api": {"versions": ["v1"]},
            "/apis": {"groups": groups},
        }
        for gv, kinds in self.kinds.items():
            if "/" in gv:
                group, version = gv.split("/")
                ref = {"groupVersion": gv, "version": version}
                groups.append({"name": group, "versions": [ref], "preferredVersion": ref})
            resources = []
            for kind in kinds.split():
                plural = {"Ingress": "ingresses", "NetworkPolicy": "networkpolicies"}.get(kind, kind.lower() + "s")
                resources.append({"kind": kind, "name": plural, "namespaced": kind != "Namespace"})
            paths[("/api/" if gv == "v1" else "/apis/") + gv] = {"groupVersion": gv, "resources": resources}
        payload = paths.get(self.path.partition("?")[0])
        self.send_response(200 if payload else 404)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps(payload).encode())

    def log_message(self, *_):
        pass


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

    def render(self, *args, values=None, env=None):
        return subprocess.run(
            ["helm", "template", "t", str(CHART), "-f", str(CHART / "ci/example-values.yaml"),
             "--show-only", "templates/executor-deployment.yaml", *args],
            input=values, capture_output=True, text=True, env=env, timeout=30,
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

    def test_package_images_only_select_pinned_images(self):
        base = "registry.example.org/sandbox@sha256:" + "a" * 64
        image = "registry.example.org/prepared@sha256:" + "b" * 64
        second = "registry.example.org/prepared@sha256:" + "c" * 64
        key, other = "1" * 64, "f" * 64

        def render(images, **values):
            cfg = {"sandboxImage": base, "packageImages": images, **values}
            return self.render("-f", "-", values=json.dumps({"executor": cfg}))

        default = self.render()
        self.assertEqual(default.returncode, 0, default.stderr)
        self.assertNotIn("EXECUTOR_PACKAGE_IMAGES", default.stdout)
        configured = render({other: second, key: image})
        self.assertEqual(configured.returncode, 0, configured.stderr)
        self.assertIn(f'EXECUTOR_PACKAGE_IMAGES\n              value: "{key}={image},{other}={second}"', configured.stdout)
        for bad in [render({key: image}, sandboxImage="debian:latest"),
                    render({key: "https://" + image}), render({key: image}, sandboxImage="https://" + base),
                    render({key: base.replace("sandbox", "copy")}),
                    render({"bad": image}), render({key: "latest"}),
                    render({key: "private-marker," + image}), render({key: True}), render([image])]:
            self.assertNotEqual(bad.returncode, 0)
            self.assertIn("executor.packageImages", bad.stderr)
            self.assertNotIn("private-marker", bad.stderr)
        for name in ["EXECUTOR_IMAGE", "EXECUTOR_PACKAGE_IMAGES"]:
            override = render({key: image}, extraEnv=[{"name": name, "value": "override"}])
            self.assertNotEqual(override.returncode, 0)
            self.assertIn(f"cannot override {name}", override.stderr)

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

    def cluster_renderer(self):
        # Helm 3.20 strips provider suffixes from --kube-version. Use cluster
        # discovery for both refusal and success, isolated from real credentials.
        home = TemporaryDirectory()
        self.addCleanup(home.cleanup)
        env = {"HOME": home.name, "PATH": os.environ["PATH"], "KUBECONFIG": os.devnull}
        server = HTTPServer(("127.0.0.1", 0), Discovery)
        self.addCleanup(server.server_close)
        endpoint = f"http://127.0.0.1:{server.server_port}"
        thread = Thread(target=server.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(thread.join)
        self.addCleanup(server.shutdown)

        def discover(version, values):
            server.version = version
            return self.render(
                "--kube-apiserver", endpoint, "--validate", "--disable-openapi-validation",
                "-f", "-", env=env, values=values,
            )

        return discover

    def test_gke_rejects_gvisor_before_scheduling_sandboxes(self):
        discover = self.cluster_renderer()
        for version in ("v1.34.3-gke.200", "v1.35.6-gke.1638000", "v1.36.0-gke.1+preview"):
            for values in [
                "sandboxRuntimeClass: {name: gvisor}",
                "sandboxRuntimeClass: {name: gvisor, create: true}",
                "executor:\n  extraEnv:\n    - {name: SANDBOX_K8S_RUNTIME_CLASS, value: gvisor}",
            ]:
                with self.subTest(version=version, values=values):
                    result = discover(version, values)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("GKE Sandbox (gvisor) cannot install the required gate", result.stderr)

    def test_runtime_class_name_alone_does_not_identify_gke_sandbox(self):
        discover = self.cluster_renderer()
        for version, name in [
            ("1.34.3-gke.200", ""),
            ("1.34.3-gke.200", "kata"),
            ("1.34.3", "gvisor"),
            ("1.34.3-other-gke.200", "gvisor"),
            ("1.34.3+gke.200", "gvisor"),
        ]:
            with self.subTest(version=version, name=name):
                values = f'sandboxRuntimeClass:\n  name: "{name}"\n'
                result = discover("v" + version, values)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn("- name: EXECUTOR_GATE_IMAGE", result.stdout)
                if name:
                    self.assertRegex(result.stdout, rf'SANDBOX_K8S_RUNTIME_CLASS\n\s+value: "{name}"')
                else:
                    self.assertNotIn("SANDBOX_K8S_RUNTIME_CLASS", result.stdout)

    def test_chart_requires_native_sidecars(self):
        for version in ["1.26", "1.28.15"]:
            with self.subTest(version=version):
                result = self.render("--kube-version", version)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("chart requires kubeVersion: >=1.29.0-0", result.stderr)


if __name__ == "__main__":
    unittest.main(verbosity=2)

"""Reject incompatible live workloads and automatic rollback targets."""
import json
from pathlib import Path
import runpy
import subprocess
import unittest
from unittest.mock import patch


HERE = Path(__file__).resolve().parent
CHART = HERE / "managed-agent-platform"
CHECK = runpy.run_path(str(HERE / "check_executor_upgrade.py"))["check"]
MARKER = "platform.opensdlc.dev/sandbox-instances"
RELEASE = [{"name": "sample", "status": "deployed", "revision": "8"}]


def render(replicas, *extra, values=None):
    if values is not None:
        extra += ("-f", "-")
    return subprocess.check_output([
        "helm", "template", "sample", str(CHART), "-f", str(CHART / "ci/example-values.yaml"),
        "--set", f"executor.replicas={replicas}", *extra,
    ], input=values, text=True)


def executor_pod(compatible=True, command="/executor-0086"):
    annotations = {MARKER: "0086"} if compatible else {}
    return {"metadata": {"annotations": annotations},
            "spec": {"containers": [{"name": "executor", "command": [command]}]}}


def controller(kind, count, actual=None, compatible=False):
    return {"kind": kind, "spec": {"replicas": count, "template": executor_pod(compatible)},
            "status": {"replicas": count if actual is None else actual}}


class Upgrade(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.current = render(2)
        cls.old = cls.current.replace(MARKER, "former-marker")
        cls.stopped = render(0).replace(MARKER, "former-marker")

    def verify(self, manifest, *objects, releases=RELEASE, kms=False):
        checked = []

        def cli(args, text):
            self.assertTrue(text)
            self.assertEqual(args[-2:], ["--namespace", "blue"])
            if args[:2] == ["helm", "list"]:
                self.assertIn("^sample$", args)
                return json.dumps(releases)
            if args[:3] == ["helm", "get", "manifest"]:
                self.assertEqual(args[3:6], ["sample", "--revision", "8"])
                self.assertIsNotNone(manifest)
                return manifest
            self.assertEqual(args[:3], ["kubectl", "get", "deployments,replicasets,pods"])
            selector = args[args.index("--selector") + 1]
            component = selector.rsplit("=", 1)[1]
            self.assertEqual(selector, "app.kubernetes.io/instance=sample,app.kubernetes.io/component=" + component)
            checked.append(component)
            return json.dumps({"items": [v for v in objects if v.get("component", "executor") == component]})

        with patch("subprocess.check_output", side_effect=cli):
            CHECK("sample", "blue", *(["--gcpkms"] if kms else []))
        self.assertCountEqual(checked, ["controlplane", "executor", "modelgateway"] if kms else ["executor"])

    def test_manual_scale_cannot_make_rollback_safe(self):
        stopped = controller("Deployment", 0)
        with self.assertRaisesRegex(SystemExit, "executor.replicas=0"):
            self.verify(self.old, stopped)
        self.verify(self.stopped, stopped)

    def test_wait_for_old_replicas_and_terminating_pods(self):
        for obj in (controller("ReplicaSet", 1), controller("Deployment", 0, actual=1),
                    {"kind": "Pod", "metadata": {"deletionTimestamp": "terminating"}}):
            with self.subTest(obj=obj), self.assertRaisesRegex(SystemExit, "executor.replicas=0"):
                self.verify(self.stopped, obj)

    def test_new_installs_and_subsequent_rollouts(self):
        self.verify(None, releases=[])
        self.verify(self.current, controller("Deployment", 2, compatible=True),
                    controller("ReplicaSet", 0), {"kind": "Pod", **executor_pod()})
        with self.assertRaises(SystemExit):
            self.verify(None, controller("Deployment", 1), releases=[])

    def test_executor_command_requires_a_compatible_image(self):
        server = (HERE.parents[1] / "Dockerfile").read_text().split(" AS server\n")[-1]
        self.assertIn('command: ["/executor-0086"]', self.current)
        self.assertIn("RUN ln -s /executor /executor-0086\n", server)

    def test_chart_marker_alone_cannot_authorize_rollback(self):
        stale = self.current.replace('command: ["/executor-0086"]', 'command: ["/executor"]')
        with self.assertRaisesRegex(SystemExit, "executor.replicas=0"):
            self.verify(stale, controller("Deployment", 0))

    def test_live_command_must_belong_to_executor(self):
        for kind in ("Deployment", "ReplicaSet", "Pod"):
            template = executor_pod(command="/executor")
            template["spec"]["containers"].append({"name": "other", "command": ["/executor-0086"]})
            obj = {"kind": kind, **template}
            if kind != "Pod":
                obj = controller(kind, 1)
                obj["spec"]["template"] = template
            with self.subTest(kind=kind), self.assertRaisesRegex(SystemExit, "executor.replicas=0"):
                self.verify(self.stopped, obj)

    def test_unknown_previous_state_stops_the_upgrade(self):
        for manifest in ("", self.current + self.current):
            with self.assertRaises(SystemExit):
                self.verify(manifest)
        with self.assertRaises(SystemExit):
            self.verify(None, releases=[dict(RELEASE[0], status="pending-upgrade")])
        with patch("subprocess.check_output", side_effect=subprocess.CalledProcessError(1, "helm")):
            with self.assertRaises(subprocess.CalledProcessError):
                CHECK("sample", "blue")

    def test_kms_rollback_and_pods(self):
        values = ("openbao:\n  enabled: false\n"
                  "gcpKMS:\n  keyName: projects/p/locations/l/keyRings/r/cryptoKeys/k\n")
        current = render(1, values=values)
        stopped = render(0, "--set", "controlplane.replicas=0,modelgateway.replicas=0")
        staging = subprocess.check_output([
            "helm", "template", "sample", str(CHART), "-f", str(HERE.parent / "gcp/staging-values.yaml")
        ], text=True)
        self.verify(None, releases=[], kms=True)
        self.verify(current, kms=True)
        self.verify(staging, kms=True)
        self.verify(current)  # The 0086-only check understands the new executor too.
        self.verify(render(1, "--set", "modelgateway.enabled=false",
                           "--set-string", "brain.modelProviders=[{}]", values=values), kms=True)
        self.verify(stopped, kms=True)
        for broken in (current.replace("app.kubernetes.io/component: modelgateway",
                                       "app.kubernetes.io/component: unknown"),
                       current.replace("app.kubernetes.io/component: controlplane",
                                       "app.kubernetes.io/component: unknown")):
            with self.assertRaisesRegex(SystemExit, "Cannot identify"):
                self.verify(broken, kms=True)
        server = (HERE.parents[1] / "Dockerfile").read_text().split(" AS server\n")[-1]
        for name, old in (("controlplane", "/controlplane"), ("executor", "/executor-0086"),
                          ("modelgateway", "/modelgateway")):
            new = old + "-kms-v2"
            for manifest in (current, staging):
                self.assertEqual(manifest.count(f'command: ["{new}"]'), 1)
            self.assertIn(f"ln -s /{name} {new}", server)
            # An old rollback revision remains unsafe even after kubectl scale.
            previous = current.replace(f'command: ["{new}"]', f'command: ["{old}"]')
            scaled = dict(controller("Deployment", 0), component=name)
            with self.subTest(rollback=name), self.assertRaisesRegex(SystemExit, "gcpkms"):
                self.verify(previous, scaled, kms=True)
            self.verify(stopped, scaled, kms=True)
            for kind in ("Deployment", "ReplicaSet", "Pod"):
                template = {"metadata": {"annotations": {MARKER: "0086"}},
                            "spec": {"containers": [{"name": name, "command": [new]}]}}
                obj = {"kind": kind, "component": name, **template}
                if kind != "Pod":
                    obj = dict(controller(kind, 0, actual=1), component=name)
                    obj["spec"]["template"] = template
                self.verify(current, obj, kms=True)
                template["spec"]["containers"][0]["command"] = [old]
                template["spec"]["containers"].append({"name": "sidecar", "command": [new]})
                template["metadata"]["deletionTimestamp"] = "terminating"
                with self.subTest(workload=(name, kind)), self.assertRaisesRegex(SystemExit, "gcpkms"):
                    self.verify(stopped, obj, kms=True)

    def test_deploy_checks_before_changing_the_release_or_its_secret(self):
        workflow = (HERE.parents[1] / ".github/workflows/deploy.yml").read_text()
        call = 'python3 -I deploy/helm/check_executor_upgrade.py "$HELM_RELEASE" "$K8S_NAMESPACE" --gcpkms'
        self.assertEqual(workflow.count(call), 1)
        self.assertIn("if: env.POWERED_OFF != 'true'", workflow[:workflow.index(call)].rsplit("- name:", 1)[1])
        self.assertLess(workflow.index(call), workflow.index("- name: Assemble the mode-2 Secret"))
        self.assertLess(workflow.index(call), workflow.index('helm upgrade --install "$HELM_RELEASE"'))


if __name__ == "__main__":
    unittest.main()

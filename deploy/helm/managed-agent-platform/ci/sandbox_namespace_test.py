#!/usr/bin/env python3
"""Render the executor, namespace and bindings together with Helm."""
import re
import subprocess
import tempfile
import unittest
from pathlib import Path

CHART = Path(__file__).resolve().parents[1]
EXAMPLE = CHART / "ci/example-values.yaml"


def render(release, namespace, *args, values=EXAMPLE):
    return subprocess.run(
        ["helm", "template", release, str(CHART), "--namespace", namespace,
         "-f", str(values), *args],
        capture_output=True, text=True,
    )


class SandboxNamespaceTest(unittest.TestCase):
    def check_release(self, release, namespace, *args, existing=None, values=EXAMPLE):
        result = render(release, namespace, *args, values=values)
        self.assertEqual(result.returncode, 0, result.stderr)
        docs = re.split(r"(?m)^---\s*$", result.stdout)

        def objects(kind):
            return [d for d in docs if f"\nkind: {kind}\n" in d]

        def one(kind):
            matches = objects(kind)
            self.assertEqual(len(matches), 1, kind)
            return matches[0]

        def field(text, key):
            match = re.search(rf'(?m)^  {key}: "?([^"\s]+)"?$', text)
            self.assertIsNotNone(match, (key, text[:400]))
            return match.group(1)

        if existing:
            self.assertFalse(objects("Namespace"))
            target = existing
        else:
            managed = one("Namespace")
            self.assertNotIn("helm.sh/resource-policy", managed)
            target = field(managed, "name")
        self.assertNotEqual(target, namespace)
        self.assertRegex(target, r"^[a-z0-9]([-a-z0-9]*[a-z0-9])?$")
        self.assertLessEqual(len(target), 63)
        self.assertFalse(objects("ClusterRole") + objects("ClusterRoleBinding"))
        role, binding = one("Role"), one("RoleBinding")
        for doc in [role, binding]:
            self.assertNotIn("helm.sh/resource-policy", doc)
            self.assertIn(f'\n  namespace: "{target}"\n', doc)
        for doc in docs:
            if doc not in (role, binding):
                self.assertNotRegex(doc, rf'(?m)^  namespace: "?{re.escape(target)}"?$')
        self.assertEqual(re.findall(r"(?m)^  - apiGroups: (.*)$", role), ['[""]', '[""]', '[""]'])
        self.assertEqual(re.findall(r"(?m)^    resources: (.*)$", role), ['["namespaces"]', '["pods"]', '["pods/exec"]'])
        self.assertEqual(re.findall(r"(?m)^    verbs: (.*)$", role),
                         ['["get"]', '["create", "get", "list", "delete"]', '["create"]'])
        self.assertEqual(re.findall(r"(?m)^    resourceNames: (.*)$", role), [f'["{target}"]'])
        self.assertIn(f'    resources: ["namespaces"]\n    resourceNames: ["{target}"]\n    verbs: ["get"]', role)
        ref, subjects = binding.split("\nsubjects:\n")
        self.assertEqual(field(ref.split("\nroleRef:\n")[1], "name"), field(role, "name"))
        self.assertIn("  kind: Role\n", ref)
        self.assertEqual(subjects.count("- kind: "), 1)
        self.assertIn("- kind: ServiceAccount\n", subjects)
        self.assertRegex(subjects, rf'(?m)^    namespace: "?{re.escape(namespace)}"?$')
        account = field(one("Role"), "name")
        self.assertIn(f"    name: {account}\n", subjects)
        self.assertIn(account, [field(d, "name") for d in objects("ServiceAccount")])
        runner, = [d for d in objects("Deployment") if "name: SANDBOX_K8S_NAMESPACE\n" in d]
        self.assertIn(f"serviceAccountName: {account}\n", runner)
        for key, value in [
            ("SANDBOX_K8S_NAMESPACE", target),
            ("CONTROLPLANE_URL", f"http://{account.removesuffix('-executor')}-controlplane.{namespace}.svc:8080"),
        ]:
            self.assertEqual(runner.count(f"- name: {key}\n"), 1)
            self.assertRegex(runner, rf'(?m)- name: {key}\n\s+value: "{re.escape(value)}"$')
        return target

    def test_managed_space_is_stable_and_release_specific(self):
        target = self.check_release("worker", "blue")
        self.assertEqual(target, self.check_release("worker", "blue", "--is-upgrade"))
        self.assertNotEqual(target, self.check_release("worker", "green"))
        long = "a" * 52
        self.assertNotEqual(self.check_release(long + "x", "blue"),
                            self.check_release(long + "y", "blue"))
        self.check_release("worker", "blue", "--set", "fullnameOverride=sample")

    def test_staging_uses_the_precreated_cd_namespace(self):
        self.check_release("map", "map", values=CHART.parents[1] / "gcp/staging-values.yaml",
                           existing="map-sandboxes")

    def test_staging_cd_role_matches_executor_permissions(self):
        # The installer has to hold every permission it grants. Keep the
        # administrator's approved ceiling independent of the Helm release.
        gcp = CHART.parents[1] / "gcp"
        result = render("map", "map", "--show-only", "templates/executor-rbac.yaml",
                        values=gcp / "staging-values.yaml")
        self.assertEqual(result.returncode, 0, result.stderr)
        role, = [doc for doc in re.split(r"(?m)^---\s*$", result.stdout)
                 if "\nkind: Role\n" in doc]
        basis = (gcp / "cd-executor-role.yaml").read_text()
        self.assertIn("\nkind: Role\n", basis)
        self.assertIn("\n  name: map-cd-deployer-rbac-basis\n", basis)
        self.assertIn("\n  namespace: map-sandboxes\n", basis)

        def rules(doc):
            _, block = doc.split("\nrules:\n")
            return [line for line in block.splitlines() if line.strip() and not line.lstrip().startswith("#")]

        self.assertEqual(rules(basis), rules(role))

    def test_precreated_space_is_never_owned(self):
        self.check_release("worker", "blue", "--set", "sandboxNamespace=dedicated", existing="dedicated")

    def test_namespace_values_preserve_string_types(self):
        with tempfile.TemporaryDirectory() as workspace:
            values = Path(workspace) / "overrides.yaml"
            for name in ["yes", "010", "123456789012345678901234567890"]:
                with self.subTest(name=name):
                    values.write_text(f'sandboxNamespace: "{name}"\n')
                    self.check_release("worker", "blue", "-f", str(values), existing=name)
            for bad in ["true", "123456", "1.25", "null", "[]", "{}"]:
                with self.subTest(value=bad):
                    values.write_text(f"sandboxNamespace: {bad}\n")
                    result = render("worker", "blue", "-f", str(values))
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("sandboxNamespace", result.stderr)

    def test_upgrade_cannot_disown_the_managed_target_in_place(self):
        target = self.check_release("worker", "blue")
        result = render("worker", "blue", "--is-upgrade", "--set", f"sandboxNamespace={target}")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("sandboxNamespace", result.stderr)

    def test_no_ambiguous_target(self):
        for arg in ["blue", "default", "kube-system", "True", "ns.other", "a" * 64, "1", "bad-", "null"]:
            with self.subTest(target=arg):
                result = render("worker", "blue", "--set", f"sandboxNamespace={arg}")
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("sandboxNamespace", result.stderr)
        result = render("worker", "blue", "--set", "executor.extraEnv[0].name=SANDBOX_K8S_NAMESPACE",
                        "--set", "executor.extraEnv[0].value=blue")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("executor.extraEnv cannot override SANDBOX_K8S_NAMESPACE", result.stderr)


if __name__ == "__main__":
    unittest.main(verbosity=2)

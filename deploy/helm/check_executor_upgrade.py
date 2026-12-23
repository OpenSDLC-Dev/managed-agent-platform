"""Fence a rolling upgrade across the first sandbox identity migration."""
import json
import re
import subprocess
import sys


MARKER = "platform.opensdlc.dev/sandbox-instances"
COMPATIBLE = "0086"
ENTRYPOINT = f"/executor-{COMPATIBLE}"
STOP = (
    "Before migration 0086, use the installed chart and images to save a Helm "
    "revision with executor.replicas=0. Wait for every old executor to stop. "
    "See the sandbox upgrade instructions in deploy/helm/managed-agent-platform/README.md."
)


def check_rollback(manifest):
    # Match this chart's rendered Deployment. Refuse an unfamiliar layout.
    # An in-place scale to zero leaves Helm's rollback revision unchanged.
    docs = re.split(r"(?m)^---[ \t]*$", manifest)
    executors = [doc for doc in docs if "\nkind: Deployment\n" in doc
                 and "\n    app.kubernetes.io/component: executor\n" in doc]
    if len(executors) != 1:
        raise SystemExit("Cannot identify the previous Helm executor Deployment.")
    previous = executors[0]
    marker = f'\n        {MARKER}: "{COMPATIBLE}"\n'
    executor = f'\n      containers:\n        - name: executor\n          command: ["{ENTRYPOINT}"]\n'
    if marker in previous and executor in previous:
        return
    if "\nspec:\n  replicas: 0\n" not in previous:
        raise SystemExit(STOP)


def check_live(objects):
    for obj in objects:
        if obj["kind"] == "Pod":
            template = obj
        elif obj["kind"] in ("Deployment", "ReplicaSet"):
            if obj["spec"]["replicas"] == 0 and obj.get("status", {}).get("replicas", 0) == 0:
                continue
            template = obj["spec"]["template"]
        else:
            raise SystemExit("Unexpected executor resource.")
        annotations = template.get("metadata", {}).get("annotations", {})
        containers = template.get("spec", {}).get("containers", [])
        commands = [c.get("command") for c in containers if c.get("name") == "executor"]
        if annotations.get(MARKER) != COMPATIBLE or commands != [[ENTRYPOINT]]:
            raise SystemExit(STOP)


def check(release, namespace):
    def read(*args):
        return subprocess.check_output([*args, "--namespace", namespace], text=True)

    # Only a genuinely new release has no rollback target. A failed Helm
    # read must never be interpreted as a fresh install.
    history = json.loads(read("helm", "list", "--filter", f"^{re.escape(release)}$",
                              "--deployed", "--pending", "--failed", "--uninstalling", "-o", "json"))
    if history != []:
        if len(history) != 1 or history[0]["name"] != release or history[0]["status"] != "deployed":
            raise SystemExit("Resolve the previous Helm release before upgrading.")
        check_rollback(read("helm", "get", "manifest", release, "--revision", str(history[0]["revision"])))
    selector = f"app.kubernetes.io/instance={release},app.kubernetes.io/component=executor"
    check_live(json.loads(read("kubectl", "get", "deployments,replicasets,pods",
                               "--selector", selector, "-o", "json"))["items"])


if __name__ == "__main__":
    check(*sys.argv[1:])

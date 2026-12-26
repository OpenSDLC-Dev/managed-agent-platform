"""Check live and rollback workloads before migration 0086 and the KMS v2 cutover."""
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


KMS_COMMANDS = {
    "executor": ENTRYPOINT + "-kms-v2",
    "controlplane": "/controlplane-kms-v2",
    "modelgateway": "/modelgateway-kms-v2",
}
STOP_KMS = (
    "Before the first gcpkms v2 write, drain every release sharing the database. "
    "Use the installed chart and images to save a stopped Helm revision with "
    "controlplane.replicas=0,executor.replicas=0,modelgateway.replicas=0. "
    "Wait for all old Pods to exit. See the Cloud KMS upgrade instructions."
)


def check_rollback(manifest, component, commands, stop):
    # Recognize this chart's Deployment layout. A manual scale changes only
    # the live object. Automatic rollback would use the saved replica count.
    docs = re.split(r"(?m)^---[ \t]*$", manifest)
    label = f"\n    app.kubernetes.io/component: {component}\n"
    previous = [doc for doc in docs if "\nkind: Deployment\n" in doc and label in doc]
    if not previous and component == "modelgateway" and not any(
            "/templates/modelgateway-deployment.yaml" in doc or
            ("\nkind: Deployment\n" in doc and "- name: modelgateway" in doc)
            for doc in docs):
        return  # The previous chart did not run the optional gateway.
    if len(previous) != 1:
        raise SystemExit(f"Cannot identify the previous Helm {component} Deployment.")
    doc = previous[0]
    if "\nspec:\n  replicas: 0\n" in doc:
        return
    marker = f'\n        {MARKER}: "{COMPATIBLE}"\n'
    if component == "executor" and marker not in doc:
        raise SystemExit(stop)
    start = f"\n      containers:\n        - name: {component}\n"
    if not any(start + f'          command: ["{command}"]\n' in doc for command in commands):
        raise SystemExit(stop)


def check_live(objects, component, commands, stop):
    for obj in objects:
        if obj["kind"] == "Pod":
            template = obj
        elif obj["kind"] in ("Deployment", "ReplicaSet"):
            if obj["spec"]["replicas"] == 0 and obj.get("status", {}).get("replicas", 0) == 0:
                continue
            template = obj["spec"]["template"]
        else:
            raise SystemExit(f"Unexpected {component} resource.")
        annotations = template.get("metadata", {}).get("annotations", {})
        if component == "executor" and annotations.get(MARKER) != COMPATIBLE:
            raise SystemExit(stop)
        containers = template.get("spec", {}).get("containers", [])
        actual = [c.get("command") for c in containers if c.get("name") == component]
        if not any(actual == [[command]] for command in commands):
            raise SystemExit(stop)


def check(release, namespace, mode=None):
    if mode not in (None, "--gcpkms"):
        raise SystemExit("Usage: check_executor_upgrade.py RELEASE NAMESPACE [--gcpkms]")

    def read(*args):
        return subprocess.check_output([*args, "--namespace", namespace], text=True)

    # Only a genuinely new release has no rollback target. A failed Helm
    # read must never be interpreted as a fresh install.
    history = json.loads(read("helm", "list", "--filter", f"^{re.escape(release)}$",
                              "--deployed", "--pending", "--failed", "--uninstalling", "-o", "json"))
    manifest = None
    if history != []:
        if len(history) != 1 or history[0]["name"] != release or history[0]["status"] != "deployed":
            raise SystemExit("Resolve the previous Helm release before upgrading.")
        manifest = read("helm", "get", "manifest", release, "--revision", str(history[0]["revision"]))
    for component in (KMS_COMMANDS if mode else ["executor"]):
        commands = [KMS_COMMANDS[component]] if mode else [ENTRYPOINT, KMS_COMMANDS["executor"]]
        stop = STOP_KMS if mode else STOP
        if manifest is not None:
            check_rollback(manifest, component, commands, stop)
        selector = f"app.kubernetes.io/instance={release},app.kubernetes.io/component={component}"
        live = json.loads(read("kubectl", "get", "deployments,replicasets,pods",
                               "--selector", selector, "-o", "json"))
        check_live(live["items"], component, commands, stop)


if __name__ == "__main__":
    check(*sys.argv[1:])

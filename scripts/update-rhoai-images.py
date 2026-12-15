#!/usr/bin/env python3
"""Preview or apply the six MLMD test image replacements in the installed RHOAI CSV."""

import argparse
import json
import subprocess
import sys
import time


OPERATOR = "rhods-operator"
CSV = "clusterserviceversions.operators.coreos.com"
SOURCE = "registry.redhat.io/rhoai/"
DESTINATION = "quay.io/rh-ee-agoins/"
# Each name is shared by spec.relatedImages and the RELATED_IMAGE_* variable.
IMAGES = (
    (
        "odh_ml_pipelines_api_server_v2_image",
        "odh-ml-pipelines-api-server-v2-rhel9@sha256:222750c1b853d3983526a53ebfa69ec533cff33b565c25f345a7e2266d4bc9a0",
        "apiserver:mlmd-test",
    ),
    (
        "odh_ml_pipelines_driver_image",
        "odh-ml-pipelines-driver-rhel9@sha256:a3746a7e419da94a04ee09759a753bb22585d2dfbe6c3c826922f58031f93502",
        "kfp-launcher:mlmd-test",
    ),
    (
        "odh_ml_pipelines_launcher_image",
        "odh-ml-pipelines-launcher-rhel9@sha256:69a74f1aaefdd3e82aaa14a3c0d820917c8e9788de791851717e6a201756811c",
        "kfp-launcher:mlmd-test",
    ),
    (
        "odh_ml_pipelines_scheduledworkflow_v2_image",
        "odh-ml-pipelines-scheduledworkflow-v2-rhel9@sha256:238c322591a8d741d7fabb06e7a022cc560f25f259141a8c53456062d0f170ba",
        "scheduledworkflow:mlmd-test",
    ),
    (
        "odh_ml_pipelines_persistenceagent_v2_image",
        "odh-ml-pipelines-persistenceagent-v2-rhel9@sha256:307df7e863cdc6d5affb0b920ead7602033a3978fc62b83889b408f82b1f466f",
        "persistence-agent:mlmd-test",
    ),
    (
        "odh_data_science_pipelines_operator_controller_image",
        "odh-data-science-pipelines-operator-controller-rhel9@sha256:8843099448cb89090ff3617f259cf38740b4ac0262bd4900dfa5eade140db812",
        "dspo:mlmd-test",
    ),
)


def oc_json(oc, *args, patch=None):
    command = [*oc, "--request-timeout=20s", *args, "-o", "json"]
    result = subprocess.run(command, input=patch, capture_output=True, text=True)
    if result.returncode:
        raise ValueError(result.stderr.strip() or f"oc {args[0]} exited with status {result.returncode}")
    return json.loads(result.stdout)


def named_entry(entries, name, path):
    matches = [(index, entry) for index, entry in enumerate(entries) if entry["name"] == name]
    if len(matches) != 1:
        raise ValueError(f"expected one entry named {name} under {path}, found {len(matches)}")
    index, entry = matches[0]
    return f"{path}/{index}", entry


def image_replacements(csv):
    spec = csv["spec"]
    deployment_path, deployment = named_entry(spec["install"]["spec"]["deployments"], OPERATOR,
                                              "/spec/install/spec/deployments")
    container_path, container = named_entry(deployment["spec"]["template"]["spec"]["containers"], OPERATOR,
                                            f"{deployment_path}/spec/template/spec/containers")
    replacements = []
    for name, source, destination in IMAGES:
        related_path, related = named_entry(spec["relatedImages"], name, "/spec/relatedImages")
        env_path, env = named_entry(container["env"], f"RELATED_IMAGE_{name.upper()}", f"{container_path}/env")
        for path, current in ((f"{related_path}/image", related["image"]), (f"{env_path}/value", env["value"])):
            original = SOURCE + source
            replacement = DESTINATION + destination
            if current not in (original, replacement):
                raise ValueError(f"{name} at {path} has unexpected image {current}; expected {original} or {replacement}")
            if current != replacement:
                replacements.append({"op": "replace", "path": path, "value": replacement})
    return replacements


def wait_for_rollout(oc):
    target = f"deployment.apps/{OPERATOR}"
    expected = {f"RELATED_IMAGE_{name.upper()}": DESTINATION + destination for name, _, destination in IMAGES}
    deadline = time.monotonic() + 300
    while time.monotonic() < deadline:
        deployment = oc_json(oc, "get", target)
        _, container = named_entry(deployment["spec"]["template"]["spec"]["containers"], OPERATOR, target)
        env = {entry["name"]: entry.get("value") for entry in container.get("env", [])}
        if all(env.get(name) == image for name, image in expected.items()):
            timeout = max(1, int(deadline - time.monotonic()))
            subprocess.run([*oc, "rollout", "status", target, f"--timeout={timeout}s"], check=True)
            return
        time.sleep(3)
    raise ValueError("the CSV was updated, but the operator Deployment did not pick up all six images within five minutes")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--context", help="kubeconfig context (defaults to the current context)")
    parser.add_argument("--namespace", default="redhat-ods-operator", help="operator namespace")
    parser.add_argument("--apply", action="store_true", help="patch the CSV and wait for the operator rollout")
    args = parser.parse_args()

    context = args.context or subprocess.check_output(["oc", "config", "current-context"], text=True).strip()
    oc = ["oc", "--context", context, "-n", args.namespace]
    subscription = oc_json(oc, "get", "subscriptions.operators.coreos.com", OPERATOR)
    csv_name = subscription.get("status", {}).get("installedCSV")
    if not csv_name:
        raise ValueError("the operator Subscription has no installed ClusterServiceVersion")
    csv = oc_json(oc, "get", CSV, csv_name)
    replacements = image_replacements(csv)

    print(f"Context {context}, namespace {args.namespace}, CSV {csv_name}")
    for replacement in replacements:
        print(f"{replacement['path']} -> {replacement['value']}")
    if not args.apply:
        print(f"Preview only. {len(replacements)} CSV fields would change.")
        return
    if replacements:
        patch = [
            {"op": "test", "path": "/metadata/resourceVersion", "value": csv["metadata"]["resourceVersion"]},
            *replacements,
        ]
        updated = oc_json(oc, "patch", CSV, csv_name, "--type=json", "--patch-file=/dev/stdin", patch=json.dumps(patch))
        if image_replacements(updated):
            raise ValueError("the API response did not contain all requested CSV image replacements")
        print(f"Updated {len(replacements)} CSV fields.", flush=True)
    else:
        print("All 12 CSV fields already have the requested images.", flush=True)
    print("Waiting for the operator Deployment to roll out with the six image settings.", flush=True)
    wait_for_rollout(oc)


if __name__ == "__main__":
    try:
        main()
    except (KeyError, OSError, ValueError, subprocess.CalledProcessError) as error:
        print(f"Error: {error}", file=sys.stderr)
        sys.exit(1)

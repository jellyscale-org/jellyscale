#!/usr/bin/env python3
"""Compare rendered Kubernetes manifests from Helm and Kustomize.

Fails with a readable path diff if deployments, ports, env vars, probes,
security contexts, services, ingress rules, PVCs, CNPG resources, KEDA
triggers/queries, or scaler SQL grants drift between deploy/helm/jellyscale/
and deploy/kustomize/.
"""

from __future__ import annotations

import os
import re
import subprocess
import sys
import tempfile
from pathlib import Path
from typing import Any

import yaml

REPO_ROOT = Path(__file__).resolve().parent.parent
CHART_DIR = REPO_ROOT / "deploy" / "helm" / "jellyscale"
KUSTOMIZE_DIR = REPO_ROOT / "deploy" / "kustomize"

HELM_ONLY_LABELS = {
    "app.kubernetes.io/instance",
    "app.kubernetes.io/version",
    "app.kubernetes.io/managed-by",
    "helm.sh/chart",
}
HELM_ONLY_POD_ANNOTATIONS = {"checksum/config"}
HELM_ONLY_CLUSTER_ANNOTATIONS = {"helm.sh/resource-policy": "keep"}
OVERLAY_KINDS_MISSING_BASE_NAME_LABEL = {
    "ConfigMap",
    "PersistentVolumeClaim",
    "DatabaseRole",
    "TriggerAuthentication",
    "ScaledObject",
}
CONFIG_HASH_RE = re.compile(r"^jellyscale-config-[0-9a-z]{10}$")

COMMON_HELM_VALUES = {
    "image": {
        "repository": "registry.example.org/jellyscale",
        "digest": "sha256:0000000000000000000000000000000000000000000000000000000000000000",
    },
}

SCENARIOS = [
    {
        "name": "filesystem",
        "overlay": "overlays/filesystem",
        "components": [],
        "values": {"storage": {"mode": "filesystem"}},
    },
    {
        "name": "s3",
        "overlay": "overlays/s3",
        "components": [],
        "values": {"storage": {"mode": "s3"}},
    },
    {
        "name": "filesystem-gpu",
        "overlay": "overlays/filesystem",
        "components": ["components/gpu"],
        "values": {
            "storage": {"mode": "filesystem"},
            "worker": {"gpu": {"enabled": True}},
        },
    },
    {
        "name": "filesystem-gpu-hostpath",
        "overlay": "overlays/filesystem",
        "components": ["components/gpu-hostpath"],
        "values": {
            "storage": {"mode": "filesystem"},
            "worker": {
                "gpu": {
                    "enabled": True,
                    "hostPath": {"enabled": True},
                    "supplementalGroups": [109],
                }
            },
        },
    },
    {
        "name": "filesystem-autoscaling",
        "overlay": "overlays/filesystem",
        "components": ["components/autoscaling"],
        "values": {
            "storage": {"mode": "filesystem"},
            "autoscaling": {"enabled": True},
        },
    },
    {
        "name": "filesystem-pdb",
        "overlay": "overlays/filesystem",
        "components": ["components/pdb"],
        "values": {
            "storage": {"mode": "filesystem"},
            "api": {"replicas": 2, "podDisruptionBudget": {"enabled": True}},
            "stream": {"replicas": 2, "podDisruptionBudget": {"enabled": True}},
            "worker": {"podDisruptionBudget": {"enabled": True}},
        },
    },
    {
        "name": "filesystem-prometheus-operator",
        "overlay": "overlays/filesystem",
        "components": ["components/prometheus-operator"],
        "values": {
            "storage": {"mode": "filesystem"},
            "metrics": {"podMonitor": {"enabled": True}},
        },
    },
]


def run(cmd: list[str]) -> str:
    proc = subprocess.run(cmd, cwd=REPO_ROOT, capture_output=True, text=True)
    if proc.returncode != 0:
        raise RuntimeError(
            f"command failed ({proc.returncode}): {' '.join(cmd)}\n"
            f"stdout:\n{proc.stdout}\nstderr:\n{proc.stderr}"
        )
    return proc.stdout


def render_kustomize(overlay: str, components: list[str]) -> str:
    if not components:
        return run(["kubectl", "kustomize", str(KUSTOMIZE_DIR / overlay)])
    with tempfile.TemporaryDirectory(prefix="jellyscale-kustomize-") as tmpdir:
        tmp = Path(tmpdir)
        rel_overlay = os.path.relpath(KUSTOMIZE_DIR / overlay, tmp)
        rel_components = [os.path.relpath(KUSTOMIZE_DIR / c, tmp) for c in components]
        kustomization = {
            "apiVersion": "kustomize.config.k8s.io/v1beta1",
            "kind": "Kustomization",
            "resources": [rel_overlay],
            "components": rel_components,
        }
        (tmp / "kustomization.yaml").write_text(yaml.safe_dump(kustomization), encoding="utf-8")
        return run(["kubectl", "kustomize", str(tmp)])


def deep_merge(base: dict[str, Any], extra: dict[str, Any]) -> dict[str, Any]:
    out = dict(base)
    for k, v in extra.items():
        if isinstance(v, dict) and isinstance(out.get(k), dict):
            out[k] = deep_merge(out[k], v)
        else:
            out[k] = v
    return out


def render_helm(values: dict[str, Any]) -> str:
    merged = deep_merge(COMMON_HELM_VALUES, values)
    with tempfile.NamedTemporaryFile("w", suffix=".yaml", delete=False, encoding="utf-8") as fh:
        yaml.safe_dump(merged, fh)
        values_path = fh.name
    try:
        return run(
            [
                "helm",
                "template",
                "jellyscale",
                str(CHART_DIR),
                "--namespace",
                "jellyscale",
                "-f",
                values_path,
            ]
        )
    finally:
        Path(values_path).unlink(missing_ok=True)


def normalize_conf(text: str) -> list[str]:
    lines = []
    for raw in text.splitlines():
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        lines.append(line)
    return sorted(lines)


def normalize_configmap_name(name: str) -> str:
    return "jellyscale-config" if CONFIG_HASH_RE.match(name) else name


def sort_by_name(items: Any) -> Any:
    if isinstance(items, list) and all(isinstance(x, dict) and "name" in x for x in items):
        return sorted(items, key=lambda x: str(x["name"]))
    return items


def strip_instance_label(mapping: Any) -> None:
    if isinstance(mapping, dict) and mapping.get("app.kubernetes.io/instance") == "jellyscale":
        mapping.pop("app.kubernetes.io/instance", None)


def normalize_doc(doc: dict[str, Any]) -> dict[str, Any]:
    kind = doc.get("kind", "")
    metadata = doc.get("metadata", {})
    if isinstance(metadata, dict):
        if kind == "ConfigMap" and isinstance(metadata.get("name"), str):
            metadata["name"] = normalize_configmap_name(metadata["name"])
        if metadata.get("namespace") == "jellyscale":
            metadata.pop("namespace", None)
        labels = metadata.get("labels")
        if isinstance(labels, dict):
            for key in HELM_ONLY_LABELS:
                labels.pop(key, None)
            if kind in OVERLAY_KINDS_MISSING_BASE_NAME_LABEL and labels.get("app.kubernetes.io/name") == "jellyscale":
                labels.pop("app.kubernetes.io/name", None)
            if not labels:
                metadata.pop("labels", None)
        annotations = metadata.get("annotations")
        if isinstance(annotations, dict):
            if kind == "Cluster":
                for key, expected in HELM_ONLY_CLUSTER_ANNOTATIONS.items():
                    if annotations.get(key) == expected:
                        annotations.pop(key, None)
            if not annotations:
                metadata.pop("annotations", None)

    if kind == "ConfigMap":
        data = doc.get("data")
        if isinstance(data, dict) and isinstance(data.get("jellyscale.conf"), str):
            data["jellyscale.conf"] = "\n".join(normalize_conf(data["jellyscale.conf"]))

    if kind == "Service":
        strip_instance_label(doc.get("spec", {}).get("selector"))

    if kind == "PodDisruptionBudget":
        strip_instance_label(doc.get("spec", {}).get("selector", {}).get("matchLabels"))

    if kind == "PodMonitor":
        strip_instance_label(doc.get("spec", {}).get("selector", {}).get("matchLabels"))

    if kind == "NetworkPolicy":
        ps = doc.get("spec", {}).get("podSelector", {})
        ml = ps.get("matchLabels")
        if isinstance(ml, dict):
            strip_instance_label(ml)
            if ml.get("app.kubernetes.io/name") == "jellyscale":
                ml.pop("app.kubernetes.io/name", None)
            if not ml:
                ps.pop("matchLabels", None)

    if kind == "Deployment":
        strip_instance_label(doc.get("spec", {}).get("selector", {}).get("matchLabels"))
        template = doc.get("spec", {}).get("template", {})
        tmeta = template.get("metadata", {})
        if isinstance(tmeta, dict):
            strip_instance_label(tmeta.get("labels"))
            tann = tmeta.get("annotations")
            if isinstance(tann, dict):
                for key in HELM_ONLY_POD_ANNOTATIONS:
                    tann.pop(key, None)
                if not tann:
                    tmeta.pop("annotations", None)
        pspec = template.get("spec", {})
        if isinstance(pspec, dict):
            for container in pspec.get("containers", []):
                if isinstance(container, dict):
                    for list_field in ("ports", "env", "volumeMounts"):
                        if list_field in container:
                            container[list_field] = sort_by_name(container[list_field])
            volumes = pspec.get("volumes", [])
            if isinstance(volumes, list):
                for vol in volumes:
                    cm = vol.get("configMap") if isinstance(vol, dict) else None
                    if isinstance(cm, dict) and isinstance(cm.get("name"), str):
                        cm["name"] = normalize_configmap_name(cm["name"])
                pspec["volumes"] = sort_by_name(volumes)

    return doc


def parse_docs(raw_yaml: str) -> dict[tuple[str, str, str], dict[str, Any]]:
    docs: dict[tuple[str, str, str], dict[str, Any]] = {}
    for raw in yaml.safe_load_all(raw_yaml):
        if not raw:
            continue
        doc = normalize_doc(raw)
        key = (
            str(doc.get("apiVersion", "")),
            str(doc.get("kind", "")),
            str(doc.get("metadata", {}).get("name", "")),
        )
        if key in docs:
            raise RuntimeError(f"duplicate rendered resource: {key}")
        docs[key] = doc
    return docs


def diff_values(a: Any, b: Any, path: str, diffs: list[str]) -> None:
    if type(a) is not type(b):
        diffs.append(f"{path}: kustomize={a!r} != helm={b!r}")
        return
    if isinstance(a, dict):
        keys = sorted(set(a.keys()) | set(b.keys()))
        for key in keys:
            sub = f"{path}.{key}" if path else str(key)
            if key not in a:
                diffs.append(f"{sub}: missing in kustomize, helm={b[key]!r}")
            elif key not in b:
                diffs.append(f"{sub}: kustomize={a[key]!r}, missing in helm")
            else:
                diff_values(a[key], b[key], sub, diffs)
    elif isinstance(a, list):
        if len(a) != len(b):
            diffs.append(f"{path}: list length kustomize={len(a)} != helm={len(b)}")
            return
        for i, (xa, xb) in enumerate(zip(a, b)):
            diff_values(xa, xb, f"{path}[{i}]", diffs)
    elif a != b:
        diffs.append(f"{path}: kustomize={a!r} != helm={b!r}")


def check_scaler_sql() -> list[str]:
    k_sql = KUSTOMIZE_DIR / "components" / "autoscaling" / "scaler-grants.sql"
    h_sql = CHART_DIR / "files" / "scaler-grants.sql"
    if k_sql.read_text(encoding="utf-8") != h_sql.read_text(encoding="utf-8"):
        return [f"scaler-grants.sql mismatch: {k_sql} != {h_sql}"]
    return []


def check_network_policy() -> list[str]:
    raw_path = REPO_ROOT / "deploy" / "networkpolicy-metrics.yaml"
    raw_docs = parse_docs(raw_path.read_text(encoding="utf-8"))
    helm_yaml = run(
        [
            "helm",
            "template",
            "jellyscale",
            str(CHART_DIR),
            "--namespace",
            "jellyscale",
            "--show-only",
            "templates/networkpolicy-metrics.yaml",
            "--set",
            "metrics.networkPolicy.enabled=true",
        ]
    )
    helm_docs = parse_docs(helm_yaml)
    diffs: list[str] = []
    for key in sorted(set(raw_docs.keys()) | set(helm_docs.keys())):
        label = f"{key[0]}/{key[1]}/{key[2]}"
        if key not in raw_docs:
            diffs.append(f"  + {label}: present only in helm")
        elif key not in helm_docs:
            diffs.append(f"  - {label}: present only in deploy/networkpolicy-metrics.yaml")
        else:
            item_diffs: list[str] = []
            diff_values(raw_docs[key], helm_docs[key], "", item_diffs)
            for d in item_diffs:
                diffs.append(f"  ~ {label} {d}")
    if diffs:
        return ["networkpolicy-metrics.yaml drifted:\n" + "\n".join(diffs)]
    print(f"ok: networkpolicy-metrics ({len(raw_docs)} resources match)")
    return []


def main() -> int:
    failures: list[str] = []
    failures.extend(check_scaler_sql())
    failures.extend(check_network_policy())

    for scenario in SCENARIOS:
        name = scenario["name"]
        k_docs = parse_docs(render_kustomize(scenario["overlay"], scenario["components"]))
        h_docs = parse_docs(render_helm(scenario["values"]))
        scenario_diffs: list[str] = []

        all_keys = sorted(set(k_docs.keys()) | set(h_docs.keys()))
        for key in all_keys:
            label = f"{key[0]}/{key[1]}/{key[2]}"
            if key not in k_docs:
                scenario_diffs.append(f"  + {label}: present only in helm")
            elif key not in h_docs:
                scenario_diffs.append(f"  - {label}: present only in kustomize")
            else:
                item_diffs: list[str] = []
                diff_values(k_docs[key], h_docs[key], "", item_diffs)
                for d in item_diffs:
                    scenario_diffs.append(f"  ~ {label} {d}")

        if scenario_diffs:
            failures.append(f"scenario {name} drifted:\n" + "\n".join(scenario_diffs))
        else:
            print(f"ok: {name} ({len(k_docs)} resources match)")

    if failures:
        print("\n".join(failures), file=sys.stderr)
        return 1
    print("ok: scaler-grants.sql matches")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

#!/usr/bin/env python3
"""Runs the shipped dashboard's own queries over made-up series with promtool.

Each case is a life of one api pod as Prometheus would have collected it, every
15s, and what the panels must then count. promtool is the pinned Prometheus
image's, so this needs Docker.
"""

import json
import pathlib
import subprocess
import tempfile

IMAGE = "mirror.gcr.io/prom/prometheus:v3.17.0"
DASHBOARD = pathlib.Path(__file__).parent / "grafana" / "jellyscale-dashboard.json"


def panels(items):
    for panel in items:
        yield panel
        yield from panels(panel.get("panels", []))


BY_TITLE = {p["title"]: p for p in panels(json.loads(DASHBOARD.read_text())["panels"])}


def query(title, ref="A"):
    expr = next(t["expr"] for t in BY_TITLE[title]["targets"] if t["refId"] == ref)
    # promtool stops a query at 10,000 samples and no case lasts an hour, so the
    # day's windows are an hour here.
    expr = expr.replace("[24h:", "[1h:").replace("[1d]", "[1h]")
    # $__rate_interval is what Grafana picks for a 15s scrape.
    for variable, value in {"$__rate_interval_ms": "60000", "$__rate_interval": "1m", "$namespace": ".*", "$app": ".*"}.items():
        expr = expr.replace(variable, value)
    return expr


def series(name, values, pod="a", **labels):
    labels = {"job": "jellyscale", "instance": pod, "namespace": "jellyscale", **labels}
    pairs = ",".join(f'{k}="{v}"' for k, v in labels.items())
    return {"series": f"{name}{{{pairs}}}", "values": values}


def pod(values, start=-86400, name="a"):
    """The two series every collection of a pod has; start is when its process did."""
    return [
        series("jellyscale_db_pool_max_connections", expand(values, "4"), name),
        series("process_start_time_seconds", expand(values, str(start)), name),
    ]


def expand(values, value):
    """values with every sample replaced by value, gaps and staleness kept."""
    out = []
    for word in values.split():
        if word == "stale" or word.startswith("_"):
            out.append(word)
        else:
            _, _, times = word.partition("x")
            out.append(value + ("x" + times if times else ""))
    return " ".join(out)


REFUSAL = dict(app="web", reason="machines-busy", cause="workers_busy")


def refusals(values, name="a"):
    return series("jellyscale_play_refusals_total", values, name, **REFUSAL)


def total(expr, want, at):
    return {"expr": expr, "eval_time": at, "exp_samples": [{"value": want}]}


def reason(want, at):
    labels = '{cause="workers_busy", reason="machines-busy"}'
    return {"expr": query("Play refusals by reason and cause"), "eval_time": at,
            "exp_samples": [{"labels": labels, "value": want}]}


DAY = query("Play refusals (24h)")


def case(name, input_series, *checks):
    return {"name": name, "interval": "15s", "input_series": input_series, "promql_expr_test": list(checks)}


def first_event(title, metric, ref="A", **labels):
    """One event on a server that has run for a day, counted as one."""
    checks = [total(f"sum({query(title, ref)})", 1, "2m30s")]
    return case(f"the first {metric}", pod("0x20") + [series(metric, "_x8 1x12", **labels)], *checks)


CASES = [
    case("the first event on a long-running server, and one more",
         pod("0x80") + [refusals("_x20 1x20 3x39")],
         total(DAY, 1, "5m"), reason(1, "5m"), total(DAY, 3, "20m"), reason(0, "20m")),
    case("an event before the first collection of a new process",
         # The process started at 95s; Prometheus first read it at 120s.
         pod("_x8 0x20", start=95) + [refusals("_x8 1x20")],
         total(DAY, 1, "2m"), reason(1, "2m"), total(DAY, 1, "6m")),
    {**case("the first event with a scrape a minute",
            pod("0x20") + [refusals("_x4 1x16")],
            total(DAY, 1, "8m"), total(DAY, 1, "18m")), "interval": "1m"},
    case("no event",
         pod("0x40"),
         total(DAY, 0, "10m"),
         total(query("Play refusals by reason and cause"), 0, "10m")),
    case("a restart adds nothing",
         pod("0x7 stale _x3") + [refusals("_x4 1 1 1 1 stale _x3")],
         total(DAY, 1, "10m")),
    case("the same refusal again after a restart",
         [series("jellyscale_db_pool_max_connections", "4x7 stale _x3 4x28"),
          series("process_start_time_seconds", "-86400x7 stale _x3 180x28"),
          refusals("_x4 1x3 stale _x11 1x20")],
         total(DAY, 2, "8m")),
    case("the same refusal before the restarted process is first read",
         [series("jellyscale_db_pool_max_connections", "4x7 stale _x3 4x28"),
          series("process_start_time_seconds", "-86400x7 stale _x3 170x28"),
          refusals("_x4 1x3 stale _x3 1x28")],
         total(DAY, 2, "8m")),
    case("a missed collection adds nothing",
         pod("0x10 stale _ 0x20") + [refusals("_x4 1x6 stale _ 1x20")],
         total(DAY, 1, "7m")),
    case("a missed collection of a young process adds nothing",
         pod("0x10 stale _ 0x20", start=-15) + [refusals("_x4 1x6 stale _ 1x20")],
         total(DAY, 1, "7m")),
    case("an event while a collection was missed",
         pod("0x10 stale _ 0x20") + [refusals("_x13 1x20")],
         total(DAY, 1, "7m")),
    case("a gap adds no event from before it, and keeps those made in it",
         # Twenty minutes with nothing collected, as when Prometheus is down.
         pod("0x20 _x79 0x60") + [refusals("_x4 2x16 _x79 3x60")],
         total(DAY, 2, "5m"), total(DAY, 3, "35m"), reason(0, "35m")),
    case("Prometheus starting after the server",
         pod("0x40") + [refusals("3x40")],
         total(DAY, 0, "10m"), reason(0, "1m")),
    case("events stay after the pod is replaced",
         pod("0x8 stale") + pod("_x12 0x28", start=170, name="b")
         + [refusals("_x4 1x4 stale"), refusals("_x20 1x20", "b")],
         total(DAY, 2, "8m")),
    case("requests a second",
         pod("0x40") + [series("jellyscale_segment_wait_seconds_count", "_x20 1x20", source="store", kind="copy", outcome="failed")],
         total(f'sum({query("Segment requests by source and outcome")})', 1 / 60, "5m")),
    first_event("Playbacks fell behind (24h)", "jellyscale_playback_fall_behind_total", app="web", cause="machine"),
    first_event("Store failures (24h)", "jellyscale_store_failures_total", location="made", operation="get", cause="timeout"),
    first_event("Mid-film playback endings", "jellyscale_playback_ended_total", app="web", reason="film-gone", cause="film_gone"),
]

with tempfile.TemporaryDirectory() as folder:
    pathlib.Path(folder).chmod(0o755)  # promtool's user is not ours.
    rules = pathlib.Path(folder) / "queries.json"  # JSON is YAML.
    rules.write_text(json.dumps({"tests": CASES}))
    rules.chmod(0o644)
    subprocess.run(["docker", "run", "--rm", "--network=none", "-v", f"{folder}:/t:ro",
                    "--entrypoint=promtool", IMAGE, "test", "rules", "/t/queries.json"], check=True)
print(f"ok: {len(CASES)} cases")

"""Analyse a scripts/chaos/redis_down.sh run.

Usage: python3 redis_down.py OUT_DIR START_MS

Per 1-second window (by request start, from START_MS) and per tenant: the
count of each HTTP status and p99 latency, with the fallback gauges of the
three instances. Then the same per phase: before Redis was stopped, while
it was down (from the stop command until its start command returned), and
after.
"""
import csv
import sys
from collections import Counter, defaultdict

TENANTS = ["limited", "budget", "plain"]


def pct(v, p):
    if not v:
        return 0.0
    v = sorted(v)
    return v[min(len(v) - 1, int(round(p / 100 * (len(v) - 1))))]


def main(out, start_ms):
    start_ms = int(start_ms)
    events = {}
    for line in open(f"{out}/events.txt"):
        name, ms = line.split()
        events[name] = int(ms)
    down_from, down_to = events["stop"], events["started"]

    reqs = []  # (start_ms, tenant, status, dur_ms)
    with open(f"{out}/run.csv") as f:
        for row in csv.DictReader(f):
            if row["metric_name"] != "http_req_duration":
                continue
            end, dur = int(row["timestamp"]), float(row["metric_value"])
            reqs.append((end - dur, row["scenario"], row["status"], dur))

    fallback = defaultdict(dict)  # second -> port -> value
    for line in open(f"{out}/fallback.txt"):
        ms, port, v = line.split()
        fallback[(int(ms) - start_ms) // 1000][port] = v

    win = defaultdict(lambda: defaultdict(list))
    for s, t, status, dur in reqs:
        win[int((s - start_ms) // 1000)][t].append((status, dur))

    rel = lambda ms: (ms - start_ms) / 1000
    print(f"Redis stop command at {rel(down_from):.1f}s, stopped at {rel(events['stopped']):.1f}s, "
          f"start command at {rel(events['start']):.1f}s, started at {rel(down_to):.1f}s")
    print()
    hdr = "  ".join(f"{t + ' 200/429/503/other p99ms':>32}" for t in TENANTS)
    print(f"{'sec':>4}  {hdr}  fallback(8080,8090,8100)")
    for sec in sorted(win):
        cols = []
        for t in TENANTS:
            rs = win[sec][t]
            c = Counter(st for st, _ in rs)
            other = len(rs) - c["200"] - c["429"] - c["503"]
            cols.append(f"{c['200']:>5}/{c['429']:>3}/{c['503']:>3}/{other:>3} {pct([d for _, d in rs], 99):>8.1f}")
        fb = ",".join(fallback.get(sec, {}).get(p, "-") for p in ["8080", "8090", "8100"])
        print(f"{sec:>4}  " + "  ".join(f"{c:>32}" for c in cols) + f"  {fb}")

    print()
    phases = [("before", lambda s: s < down_from), ("down", lambda s: down_from <= s < down_to),
              ("after", lambda s: s >= down_to)]
    for name, inside in phases:
        sel = [r for r in reqs if inside(r[0])]
        if not sel:
            continue
        span = (max(r[0] for r in sel) - min(r[0] for r in sel)) / 1000 or 1
        print(f"{name} ({span:.1f}s):")
        for t in TENANTS:
            rs = [r for r in sel if r[1] == t]
            c = Counter(r[2] for r in rs)
            print(f"  {t:8} n={len(rs):5}  200={c['200']:5} ({c['200'] / span:5.1f}/s)  429={c['429']:5}  "
                  f"503={c['503']:5}  other={len(rs) - c['200'] - c['429'] - c['503']:3}  "
                  f"p50={pct([r[3] for r in rs], 50):6.1f}ms  p99={pct([r[3] for r in rs], 99):6.1f}ms")
    print()
    for port in ["8080", "8090", "8100"]:
        for line in open(f"{out}/metrics-{port}.txt"):
            if line.startswith(("tollgate_redis_errors_total", "tollgate_limit_rejections_total",
                                "tollgate_budget_reconcile_failed_total")):
                print(f"{port} {line.rstrip()}")


if __name__ == "__main__":
    main(*sys.argv[1:])

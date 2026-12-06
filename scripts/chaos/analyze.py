"""Analyse a chaos run's k6 CSV (unix_milli timestamps).

Usage: python3 analyze.py run.csv [metrics.txt]

Requests are bucketed into 1-second windows by their *start* time, measured
from the moment the primary was flipped (the FLIP request). For each window:
request count, success rate (HTTP 200) and p50/p99 latency.

Recovery time (PLAN.md definition): seconds from the flip until the success
rate is back at >= 99% and stays there for the rest of the run. Also
reported: when p99 latency first falls back under 100 ms after the flip,
and how many post-flip windows had p99 above 100 ms.
"""
import csv
import sys
from collections import defaultdict


def pct(values, p):
    if not values:
        return 0.0
    v = sorted(values)
    return v[min(len(v) - 1, int(round(p / 100 * (len(v) - 1))))]


def main(path, metrics_path=None):
    flip_ms = None
    reqs = []  # (start_ms, duration_ms, ok)
    with open(path) as f:
        for row in csv.DictReader(f):
            if row["metric_name"] != "http_req_duration":
                continue
            end, dur = int(row["timestamp"]), float(row["metric_value"])
            if row["name"] == "FLIP":
                flip_ms = end
                continue
            reqs.append((end - dur, dur, row["status"] == "200"))
    if flip_ms is None:
        sys.exit("no FLIP request in the CSV")

    windows = defaultdict(list)
    for start, dur, ok in reqs:
        windows[int((start - flip_ms) // 1000)].append((dur, ok))

    print(f"{'sec':>4} {'reqs':>5} {'ok%':>7} {'p50ms':>8} {'p99ms':>8}")
    rows = []
    for sec in sorted(windows):
        w = windows[sec]
        ok = 100 * sum(1 for _, o in w if o) / len(w)
        durs = [d for d, _ in w]
        rows.append((sec, len(w), ok, pct(durs, 50), pct(durs, 99)))
        print(f"{sec:>4} {len(w):>5} {ok:>7.2f} {pct(durs, 50):>8.1f} {pct(durs, 99):>8.1f}")

    post = [r for r in rows if r[0] >= 0]
    pre = [r for r in rows if r[0] < 0 and r[0] > -10]
    total = len(reqs)
    failed = sum(1 for *_, ok in reqs if not ok)
    print()
    print(f"requests: {total}, failed: {failed} ({100 * failed / total:.2f}%)")
    if pre:
        print(f"before the flip: p99 up to {max(r[4] for r in pre):.1f} ms, min ok% {min(r[2] for r in pre):.2f}")

    below = [r[0] for r in post if r[2] < 99]
    if not below:
        print("success-rate recovery: never dropped below 99% after the flip")
    else:
        print(f"success-rate recovery: {below[-1] + 1} s after the flip (last window under 99%: second {below[-1]}, min ok% {min(r[2] for r in post):.2f})")

    slow = [r for r in post if r[4] > 100]
    fast_again = next((r[0] for r in post if r[4] <= 100), None)
    print(f"post-flip windows with p99 > 100 ms: {len(slow)} of {len(post)}"
          + (f" (seconds {', '.join(str(r[0]) for r in slow[:12])}{'...' if len(slow) > 12 else ''})" if slow else ""))
    print(f"first post-flip window with p99 <= 100 ms: second {fast_again}")

    if metrics_path:
        with open(metrics_path) as f:
            lines = [l.strip() for l in f if l.startswith(("tollgate_upstream_attempts_total", "tollgate_breaker_skips_total", "tollgate_upstream_retries_total"))]
        print("\ngateway counters:")
        for l in lines:
            print("  " + l)


if __name__ == "__main__":
    main(*sys.argv[1:])

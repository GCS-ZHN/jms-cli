#!/usr/bin/env python3
"""Summarize benchmark results into Markdown and JSON tables."""

from __future__ import annotations

import argparse
import json
import math
import statistics as st
from collections import defaultdict
from pathlib import Path


PATHS = ["raw", "direct", "koko", "jms"]
DIRS = ["upload", "download"]


def pct(xs: list[float], p: float) -> float | None:
    if not xs:
        return None
    s = sorted(xs)
    k = (len(s) - 1) * p / 100.0
    lo = int(math.floor(k))
    hi = int(math.ceil(k))
    if lo == hi:
        return s[lo]
    return s[lo] + (s[hi] - s[lo]) * (k - lo)


def fmt(x: float | None, nd: int = 1) -> str:
    if x is None or (isinstance(x, float) and math.isnan(x)):
        return "–"
    return f"{x:.{nd}f}"


def stats(xs: list[float]) -> dict:
    if not xs:
        return {"n": 0}
    return {
        "n": len(xs),
        "mean": float(st.mean(xs)),
        "std": float(st.pstdev(xs)),
        "min": float(min(xs)),
        "p50": pct(xs, 50),
        "p90": pct(xs, 90),
        "p95": pct(xs, 95),
        "p99": pct(xs, 99),
        "max": float(max(xs)),
    }


def load_records(outdir: Path):
    recs = []
    idx = outdir / "index.jsonl"
    if not idx.exists():
        return recs
    for line in idx.read_text(encoding="utf-8").splitlines():
        if not line.strip():
            continue
        rec = json.loads(line)
        if rec.get("failed"):
            continue
        rec["data"] = json.loads((outdir / rec["file"]).read_text(encoding="utf-8"))
        recs.append(rec)
    return recs


def iperf_metrics(d: dict) -> dict:
    end = d["end"]
    recv = end.get("sum_received") or {}
    sent = end.get("sum_sent") or {}
    src = recv if recv.get("bits_per_second") is not None else sent
    rate = float(src.get("bits_per_second", 0.0)) / 8 / (1024 * 1024)
    bins = []
    for item in d.get("intervals", []):
        s = item.get("sum", {})
        bins.append(float(s.get("bits_per_second", 0.0)) / 8 / (1024 * 1024))
    med = st.median(bins) if bins else 0.0
    return {
        "mib_s": rate,
        "bytes": src.get("bytes"),
        "bins": bins,
        "bin_min": min(bins) if bins else None,
        "bin_med": med,
        "bin_max": max(bins) if bins else None,
        "slow_bins": sum(1 for b in bins if med > 0 and b < 0.5 * med),
        "retransmits": sent.get("retransmits"),
    }


def section_iperf(recs, parallel: int) -> tuple[str, dict]:
    groups = defaultdict(list)
    for r in recs:
        if r["phase"] in ("iperf", "parallel") and int(r.get("parallel", 1)) == parallel:
            groups[(r["path"], r["direction"])].append(r)
    lines = []
    title = "Single-stream iperf3 TCP" if parallel == 1 else f"Parallel iperf3 TCP (-P {parallel})"
    lines.append(f"### {title}\n")
    lines.append("| Path | Direction | Rounds (MiB/s) | Median MiB/s | Min–Max | 1s-bin min/median/max | slow 1s bins |")
    lines.append("|---|---|---:|---:|---:|---:|---:|")
    out = {}
    for path in PATHS:
        for direction in DIRS:
            rs = sorted(groups.get((path, direction), []), key=lambda x: (x["round"], x.get("attempt", 0)))
            if not rs:
                continue
            vals = []
            bmin, bmed, bmax, slow = [], [], [], []
            for r in rs:
                m = iperf_metrics(r["data"])
                vals.append(m["mib_s"])
                bmin.append(m["bin_min"])
                bmed.append(m["bin_med"])
                bmax.append(m["bin_max"])
                slow.append(m["slow_bins"])
            med = st.median(vals)
            lines.append(
                f"| {path} | {direction} | {', '.join(f'{v:.1f}' for v in vals)} | {med:.1f} | "
                f"{min(vals):.1f}–{max(vals):.1f} | {min(bmin):.1f}/{st.median(bmed):.1f}/{max(bmax):.1f} | {sum(slow)} |"
            )
            out[f"{path}_{direction}"] = {
                "rounds_mib_s": vals,
                "median_mib_s": med,
                "min_mib_s": min(vals),
                "max_mib_s": max(vals),
                "bin_min": bmin,
                "bin_med": bmed,
                "bin_max": bmax,
                "slow_bins": slow,
            }
    lines.append("")
    return "\n".join(lines), out


def section_latency(recs) -> tuple[str, dict]:
    seq = defaultdict(list)
    burst = defaultdict(list)
    for r in recs:
        if r["phase"] != "latency":
            continue
        if r["file"].endswith("_seq.json"):
            seq[r["path"]].extend(r["data"]["samples_ms"])
        elif r["file"].endswith("_burst.json"):
            burst[r["path"]].append(r["data"])
    lines = ["### Idle echo RTT (64 B ping-pong, 1 in flight)\n"]
    lines.append("| Path | n | mean ms | p50 | p95 | p99 | max | >150 ms | rounds (p50 / p95) |")
    lines.append("|---|---:|---:|---:|---:|---:|---:|---:|---|")
    out = {"seq": {}, "burst": {}}
    for path in PATHS:
        xs = seq.get(path, [])
        s = stats(xs)
        rounds = []
        # Recover per-round summaries from records.
        for r in recs:
            if r["phase"] == "latency" and r["path"] == path and r["file"].endswith("_seq.json"):
                rr = stats(r["data"]["samples_ms"])
                rounds.append(f"r{r['round']} {fmt(rr.get('p50'))}/{fmt(rr.get('p95'))}")
        lines.append(
            f"| {path} | {s['n']} | {fmt(s.get('mean'))} | {fmt(s.get('p50'))} | {fmt(s.get('p95'))} | "
            f"{fmt(s.get('p99'))} | {fmt(s.get('max'))} | {sum(1 for x in xs if x > 150)} | {'; '.join(sorted(rounds))} |"
        )
        out["seq"][path] = {k: s.get(k) for k in ("n", "mean", "p50", "p95", "p99", "max")}
        out["seq"][path]["gt150"] = sum(1 for x in xs if x > 150)
    lines.append("")
    lines.append("### Burst echo (5 × 50 back-to-back 64 B requests)\n")
    lines.append("| Path | Rounds | Burst total ms (median, min–max) | Per-response ms p50 / p95 / p99 / max |")
    lines.append("|---|---:|---|---|")
    for path in PATHS:
        brs = burst.get(path, [])
        if not brs:
            continue
        totals = [b["rounds"] for b in []]
        totals = []
        responses = []
        for r in recs:
            if r["phase"] == "latency" and r["path"] == path and r["file"].endswith("_burst.json"):
                for b in r["data"]["bursts"]:
                    totals.append(b["total_ms"])
                    responses.extend(b["response_ms"])
        s = stats(responses)
        out["burst"][path] = {
            "total_median_ms": st.median(totals) if totals else None,
            "total_min_ms": min(totals) if totals else None,
            "total_max_ms": max(totals) if totals else None,
            "response": {k: s.get(k) for k in ("n", "p50", "p95", "p99", "max")},
        }
        lines.append(
            f"| {path} | {len(totals)} | {fmt(st.median(totals) if totals else None)} "
            f"({fmt(min(totals) if totals else None)}–{fmt(max(totals) if totals else None)}) | "
            f"{fmt(s.get('p50'))} / {fmt(s.get('p95'))} / {fmt(s.get('p99'))} / {fmt(s.get('max'))} |"
        )
    lines.append("")
    return "\n".join(lines), out


def section_connect(recs) -> tuple[str, dict]:
    groups = defaultdict(list)
    rounds = defaultdict(lambda: defaultdict(list))
    for r in recs:
        if r["phase"] != "connect":
            continue
        tag = r["file"].rsplit("_", 1)[-1].replace(".json", "")
        groups[(tag, r["path"])].extend(r["data"]["samples_ms"])
        rounds[tag][r["path"]].append((r["round"], r["data"]["samples_ms"]))
    tags = [("seq", "Sequential (15 conns)"), ("c8", "8 concurrent"), ("c16", "16 concurrent")]
    lines = ["### New connection setup to first server byte\n"]
    out = {}
    for tag, label in tags:
        lines.append(f"#### {label}\n")
        lines.append("| Path | n | mean ms | p50 | p90 | p95 | p99 | max | errors |")
        lines.append("|---|---:|---:|---:|---:|---:|---:|---:|---:|")
        for path in PATHS:
            xs = groups.get((tag, path), [])
            s = stats(xs)
            lines.append(
                f"| {path} | {s.get('n', 0)} | {fmt(s.get('mean'))} | {fmt(s.get('p50'))} | {fmt(s.get('p90'))} | "
                f"{fmt(s.get('p95'))} | {fmt(s.get('p99'))} | {fmt(s.get('max'))} | 0 |"
            )
            out[f"{tag}_{path}"] = {k: s.get(k) for k in ("n", "mean", "p50", "p90", "p95", "p99", "max")}
        lines.append("")
    return "\n".join(lines), out


def load_run_metrics(d: dict) -> dict:
    probe = d["probe"]["samples_ms"]
    load = d["load"]
    bins = load.get("bins") or []
    # Trim the trailing partial bin so min-bin comparisons are not dominated by a
    # short final slice.
    full_bins = bins[:-1] if len(bins) > 1 else bins
    bin_s = (load.get("bin_ms") or 250) / 1000.0
    rates = [b / bin_s / (1024 * 1024) for b in full_bins]
    return {
        "probe": probe,
        "throughput": float(load.get("mib_per_s") or 0.0),
        "max_gap_ms": float(load.get("max_gap_ms") or 0.0),
        "min_bin": min(rates) if rates else None,
        "med_bin": st.median(rates) if rates else None,
        "zero_bins": sum(1 for b in full_bins if b == 0),
        "bins_n": len(full_bins),
        "errors": load.get("errors") or [],
    }


def section_load(recs) -> tuple[str, dict]:
    groups = defaultdict(list)
    for r in recs:
        if r["phase"] == "load":
            groups[(r["path"], r["direction"])].append(r)
    lines = ["### Latency under sustained bulk transfer (10 s, 64 B probes)\n"]
    lines.append("| Path | Load dir | Rounds | Probe n | p50 ms | p95 ms | p99 ms | max ms | >200 / >500 / >1000 ms | Load MiB/s (rounds) | min 250ms bin | max gap ms | probe errors |")
    lines.append("|---|---|---:|---:|---:|---:|---:|---:|---|---:|---:|---:|---:|")
    out = {}
    for path in PATHS:
        for direction in DIRS:
            rs = sorted(groups.get((path, direction), []), key=lambda x: x["round"])
            if not rs:
                continue
            probes = []
            vals, gaps, mins, zero, perr = [], [], [], [], 0
            for r in rs:
                m = load_run_metrics(r["data"])
                probes.extend(m["probe"])
                vals.append(m["throughput"])
                gaps.append(m["max_gap_ms"])
                if m["min_bin"] is not None:
                    mins.append(m["min_bin"])
                zero.append(m["zero_bins"])
                perr += len(r["data"]["probe"].get("errors") or [])
            s = stats(probes)
            gt200 = sum(1 for x in probes if x > 200)
            gt500 = sum(1 for x in probes if x > 500)
            gt1000 = sum(1 for x in probes if x > 1000)
            lines.append(
                f"| {path} | {direction} | {len(rs)} | {s.get('n', 0)} | {fmt(s.get('p50'))} | {fmt(s.get('p95'))} | "
                f"{fmt(s.get('p99'))} | {fmt(s.get('max'))} | {gt200} / {gt500} / {gt1000} | "
                f"{', '.join(f'{v:.1f}' for v in vals)} | {fmt(min(mins) if mins else None)} | "
                f"{fmt(max(gaps))} | {perr} |"
            )
            out[f"{path}_{direction}"] = {
                "rounds": len(rs),
                "probe_n": s.get("n", 0),
                "probe_p50": s.get("p50"),
                "probe_p95": s.get("p95"),
                "probe_p99": s.get("p99"),
                "probe_max": s.get("max"),
                "gt200": gt200,
                "gt500": gt500,
                "gt1000": gt1000,
                "load_mib_s": vals,
                "load_median_mib_s": st.median(vals),
                "min_bin_mib_s": min(mins) if mins else None,
                "max_gap_ms": max(gaps),
                "zero_bins": sum(zero),
                "probe_errors": perr,
            }
    lines.append("")
    return "\n".join(lines), out


def section_sizes(recs) -> tuple[str, dict]:
    rows = defaultdict(dict)
    for r in recs:
        if r["phase"] == "sizes":
            size = int(r["file"].split("_size")[1].split("_")[0])
            rows[r["path"]][size] = r["data"]["samples_ms"]
    if not rows:
        return "", {}
    sizes = sorted({s for v in rows.values() for s in v})
    lines = ["### Echo RTT vs payload size (single round)\n"]
    lines.append("| Path | " + " | ".join(f"{s} B p50/p95 ms" for s in sizes) + " |")
    lines.append("|---|" + "---|" * len(sizes))
    out = {}
    for path in PATHS:
        if path not in rows:
            continue
        cells = []
        out[path] = {}
        for size in sizes:
            s = stats(rows[path].get(size, []))
            cells.append(f"{fmt(s.get('p50'))}/{fmt(s.get('p95'))}")
            out[path][str(size)] = {"p50": s.get("p50"), "p95": s.get("p95")}
        lines.append(f"| {path} | " + " | ".join(cells) + " |")
    lines.append("")
    return "\n".join(lines), out


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--dir", default=str(Path(__file__).resolve().parent.parent / "results" / "main"))
    args = ap.parse_args()
    outdir = Path(args.dir)
    recs = load_records(outdir)
    summary = {}
    parts = []
    text, summary["iperf_single"] = section_iperf(recs, 1)
    parts.append(text)
    text, summary["iperf_parallel"] = section_iperf(recs, 4)
    if summary["iperf_parallel"]:
        parts.append(text)
    text, summary["latency"] = section_latency(recs)
    if any(summary["latency"].values()):
        parts.append(text)
    text, summary["connect"] = section_connect(recs)
    if summary["connect"]:
        parts.append(text)
    text, summary["load"] = section_load(recs)
    if summary["load"]:
        parts.append(text)
    text, summary["sizes"] = section_sizes(recs)
    if text:
        parts.append(text)
    md = "# Benchmark summary\n\n" + "\n".join(parts)
    (outdir / "summary.md").write_text(md, encoding="utf-8")
    (outdir / "summary.json").write_text(json.dumps(summary, indent=2), encoding="utf-8")
    print(md)


if __name__ == "__main__":
    main()

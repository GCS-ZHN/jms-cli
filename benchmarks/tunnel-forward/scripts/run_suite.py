#!/usr/bin/env python3
"""Run the tunnel/forward comparison suite against already-established paths.

The runner is intentionally limited to measurement: creating the SSH, KoKo and
jms endpoints is done separately so credentials never reach this script or its
output files. Paths are balanced by rotating their order across rounds and
alternating transfer direction order.
"""

from __future__ import annotations

import argparse
import json
import os
import subprocess
import sys
import time
from datetime import datetime
from pathlib import Path


ROOT = Path(__file__).resolve().parent.parent
WORK = ROOT / ".work"
BENCHCLIENT = WORK / "bin" / "benchclient"
IPERF3 = WORK / "src" / "iperf-3.18" / "src" / "iperf3"

# Local endpoints for this benchmark host. Keep this in sync with the endpoint
# setup described in REPORT.md. The raw host has no personal default; pass
# --raw-host or set JMS_BENCH_RAW_HOST for the target under test.
RAW_HOST = os.environ.get("JMS_BENCH_RAW_HOST", "asset.example.invalid")
PATHS = {
    "raw": {
        "bench": f"{RAW_HOST}:5202",
        "iperf": f"{RAW_HOST}:5201",
    },
    "direct": {
        "bench": "127.0.0.1:22201",
        "iperf": "127.0.0.1:22211",
    },
    "koko": {
        "bench": "127.0.0.1:23201",
        "iperf": "127.0.0.1:23211",
    },
    "jms": {
        "bench": "127.0.0.1:24201",
        "iperf": "127.0.0.1:24211",
    },
}
DIRECTION_ORDER = ["upload", "download"]


def rotate(seq: list[str], r: int) -> list[str]:
    return seq[r % len(seq):] + seq[:r % len(seq)]


def now() -> str:
    return datetime.now().astimezone().isoformat(timespec="seconds")


class Runner:
    def __init__(self, outdir: Path, keep_going: bool):
        self.outdir = outdir
        self.outdir.mkdir(parents=True, exist_ok=True)
        self.keep_going = keep_going
        self.index_path = outdir / "index.jsonl"
        self.failures: list[str] = []

    def log(self, msg: str) -> None:
        print(f"[{datetime.now().strftime('%H:%M:%S')}] {msg}", flush=True)

    def record(self, rec: dict) -> None:
        with self.index_path.open("a", encoding="utf-8") as f:
            f.write(json.dumps(rec, ensure_ascii=False) + "\n")

    def run_cmd(self, cmd: list[str], timeout: float) -> tuple[int, str, str, float]:
        t0 = time.monotonic()
        try:
            p = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout)
            return p.returncode, p.stdout, p.stderr, time.monotonic() - t0
        except subprocess.TimeoutExpired as e:
            out = e.stdout.decode() if isinstance(e.stdout, bytes) else (e.stdout or "")
            err = e.stderr.decode() if isinstance(e.stderr, bytes) else (e.stderr or "")
            return 124, out, err + f"\nTIMEOUT after {timeout}s", time.monotonic() - t0

    def save(self, name: str, data: str) -> None:
        (self.outdir / name).write_text(data, encoding="utf-8")

    def run_bench(
        self,
        name: str,
        phase: str,
        path: str,
        round_no: int,
        args: list[str],
        timeout: float,
        validate,
        direction: str = "",
        retries: int = 1,
    ) -> dict:
        outname = f"{name}.json"
        cmd = [str(BENCHCLIENT)] + args
        attempts = 0
        last_err = ""
        while attempts <= retries:
            attempts += 1
            rc, out, err, elapsed = self.run_cmd(cmd, timeout)
            data = None
            parse_err = ""
            if rc == 0 and out.strip():
                try:
                    data = json.loads(out)
                except Exception as e:  # noqa: BLE001
                    parse_err = f"json: {e}"
            problem = ""
            if rc != 0:
                problem = f"exit {rc}: {err.strip()[:400]}"
            elif data is None:
                problem = f"invalid JSON: {parse_err}; stderr={err.strip()[:200]}"
            else:
                problem = validate(data) or ""
            rec = {
                "ts": now(),
                "phase": phase,
                "round": round_no,
                "path": path,
                "direction": direction,
                "attempt": attempts,
                "argv": args,
                "elapsed_s": round(elapsed, 3),
                "rc": rc,
                "problem": problem,
                "file": outname,
            }
            if problem == "":
                self.save(outname, out)
                self.record(rec)
                self.log(f"{name}: ok ({elapsed:.2f}s, attempt {attempts})")
                return data
            last_err = problem
            self.log(f"{name}: FAILED attempt {attempts}: {problem}")
            if attempts <= retries:
                time.sleep(2.0)
        rec.update({"problem": last_err, "failed": True})
        self.record(rec)
        self.failures.append(f"{name}: {last_err}")
        if not self.keep_going:
            raise RuntimeError(f"{name} failed: {last_err}")
        return {}

    def run_iperf(
        self,
        phase: str,
        name: str,
        path: str,
        round_no: int,
        direction: str,
        parallel: int,
        seconds: int,
        retries: int = 1,
    ) -> dict:
        ep = PATHS[path]["iperf"]
        host, port = ep.rsplit(":", 1)
        cmd = [
            str(IPERF3),
            "-c", host, "-p", port,
            "-t", str(seconds),
            "-P", str(parallel),
            "-J",
            "--connect-timeout", "8000",
        ]
        if direction == "download":
            cmd.append("-R")
        outname = f"{name}.json"
        attempts = 0
        last_err = ""
        while attempts <= retries:
            attempts += 1
            rc, out, err, elapsed = self.run_cmd(cmd, timeout=seconds + 20)
            data = None
            problem = ""
            if rc != 0:
                problem = f"exit {rc}: {err.strip()[:400]}"
            else:
                try:
                    data = json.loads(out)
                except Exception as e:  # noqa: BLE001
                    problem = f"json: {e}"
                else:
                    if data.get("error"):
                        problem = f"iperf error: {str(data['error'])[:300]}"
                    elif not data.get("end", {}).get("sum_received"):
                        problem = "missing end.sum_received"
            rec = {
                "ts": now(),
                "phase": phase,
                "round": round_no,
                "path": path,
                "direction": direction,
                "parallel": parallel,
                "attempt": attempts,
                "cmd": " ".join(cmd),
                "elapsed_s": round(elapsed, 3),
                "rc": rc,
                "problem": problem,
                "file": outname,
            }
            if problem == "":
                self.save(outname, out)
                rec["summary"] = iperf_summary(data)
                self.record(rec)
                sm = rec["summary"]
                self.log(
                    f"{name}: ok ({elapsed:.2f}s, {sm['mib_per_s']:.1f} MiB/s, "
                    f"retrans={sm['retransmits']}, attempt {attempts})"
                )
                return data
            last_err = problem
            self.log(f"{name}: FAILED attempt {attempts}: {problem}")
            if attempts <= retries:
                time.sleep(2.0)
        rec.update({"problem": last_err, "failed": True})
        self.record(rec)
        self.failures.append(f"{name}: {last_err}")
        if not self.keep_going:
            raise RuntimeError(f"{name} failed: {last_err}")
        return {}

    def health_check(self) -> None:
        for path in PATHS:
            cmd = [
                str(BENCHCLIENT), "latency",
                "-addr", PATHS[path]["bench"],
                "-label", f"health-{path}",
                "-count", "1", "-warmup", "0", "-timeout", "8s",
            ]
            rc, out, err, _ = self.run_cmd(cmd, timeout=12)
            ok = rc == 0 and out.strip()
            if ok:
                try:
                    d = json.loads(out)
                    ok = len(d.get("samples_ms") or []) == 1 and not d.get("errors")
                except Exception:  # noqa: BLE001
                    ok = False
            if not ok:
                msg = f"health check failed for {path}: rc={rc} err={err.strip()[:200]}"
                self.log(msg)
                self.failures.append(msg)
                if not self.keep_going:
                    raise RuntimeError(msg)
        self.log("health check complete")
        time.sleep(0.5)


def iperf_summary(data: dict) -> dict:
    end = data.get("end", {})
    recv = end.get("sum_received") or {}
    sent = end.get("sum_sent") or {}
    source = recv if recv.get("bits_per_second") is not None else sent
    bps = float(source.get("bits_per_second", 0.0))
    intervals = []
    for item in data.get("intervals", []):
        s = item.get("sum", {})
        intervals.append({
            "start": s.get("start"),
            "end": s.get("end"),
            "mib_per_s": round(float(s.get("bits_per_second", 0.0)) / 8 / (1024 * 1024), 3),
            "retransmits": s.get("retransmits"),
        })
    return {
        "bytes": source.get("bytes"),
        "mib_per_s": round(bps / 8 / (1024 * 1024), 3),
        "mbps": round(bps / 1e6, 2),
        "retransmits": sent.get("retransmits"),
        "intervals": intervals,
        "cpu_local_percent": end.get("cpu_utilization_percent", {}).get("host_total"),
        "cpu_remote_percent": end.get("cpu_utilization_percent", {}).get("remote_total"),
    }


def check_latency_seq(d: dict) -> str:
    if d.get("errors"):
        return f"errors: {d['errors'][:1]}"
    n = len(d.get("samples_ms") or [])
    if n < 70:
        return f"only {n} samples"
    if d.get("mode") != "seq":
        return f"unexpected mode {d.get('mode')}"
    return ""


def check_burst(d: dict) -> str:
    if d.get("errors"):
        return f"errors: {d['errors'][:1]}"
    bursts = d.get("bursts") or []
    if len(bursts) < 5 or any(len(b.get("response_ms") or []) != 50 for b in bursts):
        return f"incomplete bursts: {len(bursts)}"
    return ""


def check_connect(expected: int):
    def check(d: dict) -> str:
        if d.get("errors"):
            return f"errors: {d['errors'][:1]}"
        if len(d.get("samples_ms") or []) != expected:
            return f"got {len(d.get('samples_ms') or [])} samples, want {expected}"
        return ""
    return check


def check_throughput(d: dict) -> str:
    if d.get("errors"):
        return f"errors: {d['errors'][:1]}"
    if d.get("bytes", 0) <= 0:
        return "no bytes"
    return ""


def check_load(d: dict) -> str:
    if d.get("load", {}).get("errors"):
        return f"load errors: {d['load']['errors'][:1]}"
    if (d.get("load") or {}).get("bytes", 0) <= 0:
        return "load transferred no bytes"
    if d.get("probe", {}).get("errors"):
        return f"probe errors: {d['probe']['errors'][:1]}"
    if len(d.get("probe", {}).get("samples_ms") or []) < 5:
        return "too few probe samples"
    return ""


def run_iperf_phase(r: Runner, rounds: int, parallel: int, seconds: int, phase: str) -> None:
    paths = list(PATHS)
    for rnd in range(rounds):
        order = rotate(paths, rnd)
        dirs = list(DIRECTION_ORDER)
        if len(dirs) == 2 and rnd % 2 == 1:
            dirs.reverse()
        for path in order:
            for direction in dirs:
                if parallel > 1:
                    name = f"{phase}_r{rnd}_{path}_{direction}_p{parallel}"
                else:
                    name = f"{phase}_r{rnd}_{path}_{direction}"
                r.run_iperf(phase, name, path, rnd, direction, parallel, seconds)
                time.sleep(1.0)


def phase_iperf(r: Runner, rounds: int, parallel: int, seconds: int, phase: str) -> None:
    r.health_check()
    run_iperf_phase(r, rounds, parallel, seconds, phase)


def phase_latency(r: Runner, rounds: int) -> None:
    r.health_check()
    paths = list(PATHS)
    for rnd in range(rounds):
        order = rotate(paths, rnd)
        for path in order:
            base = f"latency_r{rnd}_{path}"
            r.run_bench(
                f"{base}_seq", "latency", path, rnd,
                ["latency", "-addr", PATHS[path]["bench"], "-label", path,
                 "-size", "64", "-count", "80", "-gap", "10ms",
                 "-warmup", "10", "-timeout", "8s"],
                timeout=30,
                validate=check_latency_seq,
            )
            r.run_bench(
                f"{base}_burst", "latency", path, rnd,
                ["latency", "-addr", PATHS[path]["bench"], "-label", path,
                 "-size", "64", "-burst", "50", "-rounds", "5",
                 "-warmup", "10", "-timeout", "8s"],
                timeout=30,
                validate=check_burst,
            )


def phase_connect(r: Runner, rounds: int) -> None:
    r.health_check()
    paths = list(PATHS)
    for rnd in range(rounds):
        order = rotate(paths, rnd)
        tests = [
            ("seq", 15, 1, 3),
            ("c8", 8, 8, 1),
            ("c16", 16, 16, 1),
        ]
        if rnd % 2 == 1:
            tests = [tests[0], tests[2], tests[1]]
        for path in order:
            for tag, count, conc, warm in tests:
                name = f"connect_r{rnd}_{path}_{tag}"
                r.run_bench(
                    name, "connect", path, rnd,
                    ["connect", "-addr", PATHS[path]["bench"], "-label", path,
                     "-count", str(count), "-concurrency", str(conc),
                     "-warmup", str(warm), "-timeout", "25s"],
                    timeout=60,
                    validate=check_connect(count),
                )
                time.sleep(0.3)


def phase_load(r: Runner, rounds: int) -> None:
    r.health_check()
    paths = list(PATHS)
    for rnd in range(rounds):
        order = rotate(paths, rnd)
        dirs = list(DIRECTION_ORDER)
        if len(dirs) == 2 and rnd % 2 == 1:
            dirs.reverse()
        for path in order:
            for direction in dirs:
                name = f"load_r{rnd}_{path}_{direction}"
                ep = PATHS[path]["bench"]
                r.run_bench(
                    name, "load", path, rnd,
                    ["load", "-probe-addr", ep, "-load-addr", ep, "-label", path,
                     "-direction", direction, "-duration", "10s",
                     "-ramp", "1s", "-tail", "500ms",
                     "-probe-gap", "10ms", "-probe-size", "64",
                     "-probe-timeout", "5s", "-warmup", "10",
                     "-chunk", "32768", "-timeout", "30s"],
                    timeout=45,
                    validate=check_load,
                    direction=direction,
                )
                time.sleep(1.0)


def phase_sizes(r: Runner) -> None:
    r.health_check()
    paths = list(PATHS)
    for path in paths:
        for size in (1, 64, 1024, 4096, 16384):
            name = f"latency_size{size}_{path}"
            r.run_bench(
                name, "sizes", path, 0,
                ["latency", "-addr", PATHS[path]["bench"], "-label", path,
                 "-size", str(size), "-count", "30", "-gap", "10ms",
                 "-warmup", "5", "-timeout", "8s"],
                timeout=30,
                validate=lambda d, n=30: (
                    f"errors: {d['errors'][:1]}" if d.get("errors") else
                    (f"only {len(d.get('samples_ms') or [])} samples" if len(d.get("samples_ms") or []) < n else "")
                ),
            )


def main() -> int:
    global PATHS, DIRECTION_ORDER
    ap = argparse.ArgumentParser()
    ap.add_argument("--outdir", default=str(ROOT / "results" / "main"))
    ap.add_argument("--phases", default="iperf,parallel,latency,connect,load",
                    help="comma-separated: iperf,parallel,latency,connect,load,sizes")
    ap.add_argument("--rounds", type=int, default=3)
    ap.add_argument("--iperf-seconds", type=int, default=10)
    ap.add_argument("--parallel-seconds", type=int, default=10)
    ap.add_argument("--paths", default="raw,direct,koko,jms",
                    help="comma-separated subset of raw,direct,koko,jms")
    ap.add_argument("--directions", default="upload,download",
                    help="comma-separated subset of upload,download")
    ap.add_argument("--keep-going", action="store_true")
    ap.add_argument("--raw-host", default=os.environ.get("JMS_BENCH_RAW_HOST", "asset.example.invalid"),
                    help="asset host for the raw path (or set JMS_BENCH_RAW_HOST)")
    args = ap.parse_args()
    PATHS["raw"] = {
        "bench": f"{args.raw_host}:5202",
        "iperf": f"{args.raw_host}:5201",
    }
    selected = [p.strip() for p in args.paths.split(",") if p.strip()]
    unknown = [p for p in selected if p not in PATHS]
    if unknown:
        ap.error(f"unknown paths: {unknown}")
    PATHS = {p: PATHS[p] for p in selected}
    dirs = [d.strip() for d in args.directions.split(",") if d.strip()]
    unknown_dirs = [d for d in dirs if d not in ("upload", "download")]
    if unknown_dirs:
        ap.error(f"unknown directions: {unknown_dirs}")
    DIRECTION_ORDER = dirs
    r = Runner(Path(args.outdir), args.keep_going)
    phases = [p.strip() for p in args.phases.split(",") if p.strip()]
    r.log(f"starting phases={phases} outdir={r.outdir} rounds={args.rounds}")
    meta = {
        "started": now(),
        "phases": phases,
        "rounds": args.rounds,
        "directions": DIRECTION_ORDER,
        "iperf_seconds": args.iperf_seconds,
        "paths": PATHS,
        "benchclient": str(BENCHCLIENT),
        "iperf3": str(IPERF3),
    }
    (r.outdir / "meta.json").write_text(json.dumps(meta, indent=2), encoding="utf-8")
    try:
        for phase in phases:
            if phase == "iperf":
                phase_iperf(r, args.rounds, 1, args.iperf_seconds, "iperf")
            elif phase == "parallel":
                phase_iperf(r, 1, 4, args.parallel_seconds, "parallel")
            elif phase == "latency":
                phase_latency(r, args.rounds)
            elif phase == "connect":
                phase_connect(r, args.rounds)
            elif phase == "load":
                phase_load(r, args.rounds)
            elif phase == "sizes":
                phase_sizes(r)
            else:
                raise ValueError(f"unknown phase {phase}")
    except Exception as e:  # noqa: BLE001
        r.log(f"ABORTED: {e}")
        meta["error"] = str(e)
        meta["finished"] = now()
        meta["failures"] = r.failures
        (r.outdir / "meta.json").write_text(json.dumps(meta, indent=2), encoding="utf-8")
        return 1
    meta["finished"] = now()
    meta["failures"] = r.failures
    (r.outdir / "meta.json").write_text(json.dumps(meta, indent=2), encoding="utf-8")
    r.log(f"done, failures={len(r.failures)}")
    return 0 if not r.failures else 2


if __name__ == "__main__":
    sys.exit(main())

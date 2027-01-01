#!/usr/bin/env python3
"""Run upstream sshping 0.6.0 over native SSH and forwarded SSH endpoints."""

from __future__ import annotations

import argparse
import json
import os
import subprocess
import time
from datetime import datetime
from pathlib import Path


ROOT = Path(__file__).resolve().parent.parent
WORK = ROOT / ".work"
SSHPING = WORK / "bin" / "sshping"

def build_targets(ssh_host: str, ssh_user: str) -> dict[str, str]:
    return {
        "native_direct": f"{ssh_user}@{ssh_host}",
        "direct_forward_nested": f"{ssh_user}@127.0.0.1:22222",
        "koko_forward_nested": f"{ssh_user}@127.0.0.1:23222",
        "jms_forward_nested": f"{ssh_user}@127.0.0.1:24222",
    }


def sh(cmd: list[str], timeout: float) -> tuple[int, str, str, float]:
    t0 = time.monotonic()
    try:
        p = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout)
        return p.returncode, p.stdout, p.stderr, time.monotonic() - t0
    except subprocess.TimeoutExpired as e:
        return 124, "", f"timeout after {timeout}s", time.monotonic() - t0


def summarize(d: dict) -> dict:
    e, s, c = d["echo_test"], d["speed_test"], d["ssh_connect"]
    return {
        "echo_median_ms": e["median_ns"] / 1e6,
        "echo_mean_ms": e["mean_ns"] / 1e6,
        "echo_p95_ms": e["p95_ns"] / 1e6,
        "echo_p99_ms": e["p99_ns"] / 1e6,
        "echo_max_ms": e["max_ns"] / 1e6,
        "echo_jitter_ms": e["jitter_ns"] / 1e6,
        "echo_received": e["received"],
        "upload_mb_s": s["upload"]["bytes_per_sec"] / 1e6,
        "download_mb_s": s["download"]["bytes_per_sec"] / 1e6,
        "connect_ms": c["total_ns"] / 1e6,
        "auth_ms": c["auth_ns"] / 1e6,
        "kex_ms": c["key_exchange_ns"] / 1e6,
        "upload_bytes": s["upload"]["bytes"],
        "download_bytes": s["download"]["bytes"],
    }


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--outdir", default=str(ROOT / "results" / "sshping"))
    ap.add_argument("--remote-file", required=True)
    ap.add_argument("--reps", type=int, default=3)
    ap.add_argument("--timeout", type=float, default=60.0)
    ap.add_argument("--ssh-host", default=os.environ.get("JMS_BENCH_SSH_HOST", ""),
                    help="asset host for native SSH (or set JMS_BENCH_SSH_HOST)")
    ap.add_argument("--ssh-user", default=os.environ.get("JMS_BENCH_SSH_USER", ""),
                    help="asset SSH/account user (or set JMS_BENCH_SSH_USER)")
    ap.add_argument("--identity", default=os.environ.get("JMS_BENCH_IDENTITY", ""),
                    help="SSH identity file for sshping (or set JMS_BENCH_IDENTITY)")
    args = ap.parse_args()
    for flag, value in (
        ("--ssh-host / JMS_BENCH_SSH_HOST", args.ssh_host),
        ("--ssh-user / JMS_BENCH_SSH_USER", args.ssh_user),
        ("--identity / JMS_BENCH_IDENTITY", args.identity),
    ):
        if not value:
            ap.error(f"{flag} is required; no environment default is embedded")
    targets = build_targets(args.ssh_host, args.ssh_user)
    outdir = Path(args.outdir)
    outdir.mkdir(parents=True, exist_ok=True)
    config = WORK / "run" / "sshping_config"
    config.parent.mkdir(parents=True, exist_ok=True)
    config.write_text(
        "Host *\n"
        "  StrictHostKeyChecking no\n"
        "  UserKnownHostsFile /dev/null\n"
        f"  IdentityFile {args.identity}\n"
        "  IdentitiesOnly yes\n"
        "  LogLevel ERROR\n",
        encoding="utf-8",
    )
    config.chmod(0o600)
    summary: dict[str, list] = {}
    failures: list[dict] = []
    for target_name, target in targets.items():
        summary[target_name] = []
        for r in range(args.reps):
            cmd = [
                str(SSHPING), "-A", "false", "-f", str(config), "-o", "json",
                "-T", "20", "-c", "200", "-s", "2MiB", "-u", "512KiB",
                "-z", args.remote_file, target,
            ]
            attempt = 0
            while True:
                attempt += 1
                rc, out, err, elapsed = sh(cmd, args.timeout)
                fname = f"{target_name}_r{r}.json"
                if rc == 0 and out.strip():
                    try:
                        d = json.loads(out)
                    except Exception as e:  # noqa: BLE001
                        err += f"\njson: {e}"
                    else:
                        (outdir / fname).write_text(out, encoding="utf-8")
                        s = summarize(d)
                        s.update({"round": r, "attempt": attempt, "elapsed_s": elapsed})
                        summary[target_name].append(s)
                        print(
                            f"[{datetime.now().strftime('%H:%M:%S')}] {target_name} r{r}: "
                            f"echo med {s['echo_median_ms']:.2f} p95 {s['echo_p95_ms']:.2f} ms; "
                            f"up {s['upload_mb_s']:.1f} down {s['download_mb_s']:.1f} MB/s; "
                            f"connect {s['connect_ms']:.0f} ms",
                            flush=True,
                        )
                        break
                (outdir / f"{target_name}_r{r}.err").write_text(
                    f"attempt={attempt} rc={rc} elapsed={elapsed:.2f}\n{err}\n",
                    encoding="utf-8",
                )
                print(
                    f"[{datetime.now().strftime('%H:%M:%S')}] {target_name} r{r} attempt {attempt} "
                    f"FAILED rc={rc}: {err.strip()[:180]}",
                    flush=True,
                )
                if attempt >= 2:
                    failures.append({"target": target_name, "round": r, "error": err.strip()[:400]})
                    break
                time.sleep(2.0)
    (outdir / "summary.json").write_text(
        json.dumps({"targets": summary, "failures": failures}, indent=2),
        encoding="utf-8",
    )
    print(f"done: failures={len(failures)}")
    return 0 if not failures else 2


if __name__ == "__main__":
    raise SystemExit(main())

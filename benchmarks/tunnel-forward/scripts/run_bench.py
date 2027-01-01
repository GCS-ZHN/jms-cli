#!/usr/bin/env python3
"""Orchestrated, order-balanced tunnel/forward benchmark runner.

This script owns the full lifecycle of a comparison run:

  * remote temporary benchserver (+ iperf3 when requested) on the asset;
  * direct OpenSSH, official KoKo SSH (no-PTY session) and jms forward endpoints;
  * rotated, strictly serial measurements with per-round health checks;
  * raw JSON, index.jsonl, analyze.py summary and meta/environment records;
  * best-effort cleanup of every endpoint, remote process and temporary path it
    created.

Credential rules: the KoKo password and OTP secret are read from the user's
existing jms config/keyring into memory only. They are never passed in argv or
the environment, never written to disk, and never printed. OpenSSH fetches them
through an owner-only Unix socket askpass helper; the runner does not modify
the jms config or keyring and does not touch /usr/local/bin/jms on the asset.
Use --serve-command for a pre-uploaded helper path or --helper-bin to upload a
Linux helper into this run's unique remote temporary directory.
"""

from __future__ import annotations

import argparse
import base64
import hashlib
import hmac
import json
import math
import os
import re
import shlex
import shutil
import signal
import socket
import stat
import struct
import subprocess
import sys
import tempfile
import threading
import time
from datetime import datetime
from pathlib import Path

try:
    import yaml
except Exception:  # noqa: BLE001
    yaml = None


ROOT = Path(__file__).resolve().parent.parent
SCRIPTS = Path(__file__).resolve().parent
WORK = ROOT / ".work"
ALL_PATHS = ["raw", "direct", "koko", "jms"]
ALL_PHASES = ["connect", "latency", "iperf", "parallel", "load", "sshping"]
DEFAULT_PHASES = ["connect", "latency"]


def now_iso() -> str:
    return datetime.now().astimezone().isoformat(timespec="seconds")


def rotate(seq, r):
    if not seq:
        return list(seq)
    r %= len(seq)
    return list(seq[r:]) + list(seq[:r])


def percentile(xs, p):
    if not xs:
        return None
    s = sorted(xs)
    k = (len(s) - 1) * p / 100.0
    lo = int(math.floor(k))
    hi = int(math.ceil(k))
    if lo == hi:
        return s[lo]
    return s[lo] + (s[hi] - s[lo]) * (k - lo)


def tail_text(value, limit: int = 500) -> str:
    if isinstance(value, bytes):
        s = value.decode("utf-8", "replace")
    else:
        s = str(value)
    s = "".join(ch if (ch.isprintable() or ch in "\n\t") else "?" for ch in s)
    s = s.strip()
    return s[-limit:]


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def totp_code(secret: str, counter: int) -> str:
    secret = re.sub(r"\s+", "", secret).upper()
    key = base64.b32decode(secret + "=" * ((8 - len(secret) % 8) % 8))
    digest = hmac.new(key, struct.pack(">Q", counter), hashlib.sha1).digest()
    off = digest[-1] & 0x0F
    code = (struct.unpack(">I", digest[off:off + 4])[0] & 0x7FFFFFFF) % 1000000
    return f"{code:06d}"


class AskpassAgent:
    """Memory-only password/TOTP responder on a private Unix socket."""

    def __init__(self, sock_path: Path, password: str, otp_secret: str, log):
        self.sock_path = sock_path
        self.password = password
        self.otp_secret = otp_secret
        self.log = log
        self.sock = None
        self.thread = None
        self.stop_event = threading.Event()
        self.last_otp_counter = None
        self.last_otp_code = None

    def start(self) -> None:
        if self.sock_path.exists():
            raise RuntimeError("askpass socket path already exists")
        old = os.umask(0o077)
        try:
            self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            self.sock.bind(str(self.sock_path))
            os.chmod(self.sock_path, 0o600)
        finally:
            os.umask(old)
        self.sock.listen(8)
        self.sock.settimeout(0.25)
        self.thread = threading.Thread(target=self._serve, name="askpass-agent", daemon=True)
        self.thread.start()

    def _serve(self) -> None:
        while not self.stop_event.is_set():
            try:
                conn, _ = self.sock.accept()
            except socket.timeout:
                continue
            except OSError:
                break
            with conn:
                data = b""
                while not data.endswith(b"\n"):
                    try:
                        chunk = conn.recv(1024)
                    except OSError:
                        break
                    if not chunk:
                        break
                    data += chunk
                prompt = data.decode("utf-8", "replace").strip()
                try:
                    answer = self._answer(prompt)
                except Exception:  # noqa: BLE001
                    answer = None
                if answer is not None:
                    try:
                        conn.sendall(answer.encode("utf-8") + b"\n")
                    except OSError:
                        pass

    def _answer(self, prompt: str) -> str:
        low = prompt.lower()
        wants_otp = any(k in low for k in ("otp", "mfa", "verification", "code", "token", "authenticator"))
        if wants_otp:
            if not self.otp_secret:
                raise RuntimeError("OTP requested but no OTP secret is configured")
            self.log("askpass: OTP prompt received; serving in-memory TOTP")
            return self._current_totp()
        self.log("askpass: password prompt received; serving in-memory password")
        return self.password

    def _current_totp(self) -> str:
        counter = int(time.time() // 30)
        if self.last_otp_counter == counter and self.last_otp_code is not None:
            # Avoid presenting the same one-time code twice if ssh retries.
            wait = 30 - (time.time() % 30) + 1.0
            time.sleep(wait)
            counter = int(time.time() // 30)
        code = totp_code(self.otp_secret, counter)
        self.last_otp_counter = counter
        self.last_otp_code = code
        return code

    def stop(self) -> None:
        self.stop_event.set()
        if self.sock is not None:
            try:
                self.sock.close()
            except OSError:
                pass
        if self.thread is not None:
            self.thread.join(timeout=2)
        try:
            self.sock_path.unlink()
        except FileNotFoundError:
            pass
        try:
            self.sock_path.parent.rmdir()
        except OSError:
            pass
        # Drop references to secrets held by this object.
        self.password = ""
        self.otp_secret = ""
        self.last_otp_code = None


class BenchRunner:
    def __init__(self, args: argparse.Namespace):
        self.args = args
        self.outdir = Path(args.outdir).expanduser().resolve()
        self.logdir = self.outdir / "logs"
        self.work = WORK
        self.run_dir = self.work / "run"
        self.work_bin = self.work / "bin"
        self.benchclient = Path(args.benchclient).expanduser() if args.benchclient else self.work_bin / "benchclient"
        self.benchserver_bin = Path(args.benchserver_bin).expanduser() if args.benchserver_bin else self.work_bin / "benchserver-linux-amd64"
        self.iperf3_local = Path(args.iperf3_bin).expanduser() if args.iperf3_bin else self.work / "src" / "iperf-3.18" / "src" / "iperf3"
        self.iperf3_linux = Path(args.iperf3_linux_bin).expanduser() if args.iperf3_linux_bin else self.work_bin / "iperf3-linux-amd64"
        self.sshping_bin = Path(args.sshping_bin).expanduser() if args.sshping_bin else self.work_bin / "sshping"
        self.aesdec_bin = self.work_bin / "aesdec"
        self.identity = Path(args.identity_file).expanduser() if args.identity_file else None
        self.known_hosts_asset = self.run_dir / "known_hosts_asset"
        self.known_hosts_koko = self.run_dir / "known_hosts_koko"
        self.known_hosts_sshping = self.run_dir / "known_hosts_sshping"
        # Multiplex the short-lived control-plane SSH commands on one master
        # connection. The asset sshd/Wi-Fi path has repeatedly stalled under
        # bursts of rapid new SSH connections (setup and cleanup only; this is
        # never used by the measured direct/KoKo/jms data paths).
        control_env = os.environ.get("JMS_BENCH_CONTROL_PATH", "").strip()
        self.external_control = bool(control_env)
        self.control_path = Path(control_env or f"/tmp/jms-bench-ctl-{os.getpid()}.sock")
        self.remote_dir = None
        self.remote_pids = {}
        self.remote_helper_path = None
        self.helper_uploaded = False
        self.procs = {}
        self.askpass = None
        self.creds = None
        self.ports = {}
        self.endpoints = {}
        self.paths = []
        self.phases = []
        self.meta = {"started": now_iso(), "argv": args.argv, "args": vars(args)}
        self.failures = []
        self.cleanup_info = {}
        self.owner_up = None
        self.jms_target = None
        self.jms_owner_pid = None
        self.jms_mappings = []
        self.sshping_summary = None
        self.exit_code = 0
        self._interrupted = None
        self._suite_log = None
        self._outdir_owned = False

    # ---------- logging / process helpers ----------

    def log(self, msg: str) -> None:
        line = f"[{datetime.now().strftime('%H:%M:%S')}] {msg}"
        print(line, flush=True)
        if self._suite_log is not None:
            self._suite_log.write(line + "\n")
            self._suite_log.flush()

    def run_cmd(self, cmd, timeout, input_bytes=None, env=None, cwd=None):
        t0 = time.monotonic()
        try:
            p = subprocess.run(
                cmd,
                input=input_bytes,
                stdin=None if input_bytes is not None else subprocess.DEVNULL,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                timeout=timeout,
                env=env,
                cwd=cwd,
            )
            return p.returncode, p.stdout, p.stderr, time.monotonic() - t0
        except subprocess.TimeoutExpired as e:
            out = e.stdout if isinstance(e.stdout, bytes) else (e.stdout or b"")
            err = e.stderr if isinstance(e.stderr, bytes) else (e.stderr or b"")
            return 124, out, err + f"\nTIMEOUT after {timeout}s".encode(), time.monotonic() - t0

    def go_build(self, out_path: Path, targets) -> None:
        go = shutil.which("go")
        if not go:
            raise RuntimeError("go toolchain not found and required benchmark binary is missing")
        env = os.environ.copy()
        env["CGO_ENABLED"] = "0"
        rc, out, err, _ = self.run_cmd([go, "build", "-o", str(out_path)] + list(targets), timeout=180, env=env, cwd=str(ROOT))
        if rc != 0:
            raise RuntimeError(f"go build {targets[0]} failed: {tail_text(err, 300)}")

    # ---------- config / credentials ----------

    def config_path(self) -> Path:
        if self.args.config:
            return Path(self.args.config).expanduser()
        xdg = os.environ.get("XDG_CONFIG_HOME", "").strip()
        home = Path.home()
        if xdg:
            return Path(xdg) / "jms" / "config.yaml"
        if sys.platform == "darwin":
            return home / "Library" / "Application Support" / "jms" / "config.yaml"
        return home / ".config" / "jms" / "config.yaml"

    def ensure_aesdec(self) -> None:
        src = SCRIPTS / "aesdec.go"
        if not src.exists():
            raise RuntimeError("scripts/aesdec.go is missing")
        if self.aesdec_bin.exists() and self.aesdec_bin.stat().st_mtime >= src.stat().st_mtime:
            return
        self.work_bin.mkdir(parents=True, exist_ok=True)
        self.go_build(self.aesdec_bin, [str(src)])

    def decrypt_value(self, value: str, host: str, username: str) -> str:
        if not value:
            return ""
        if not value.startswith("enc:v1:"):
            return value
        self.ensure_aesdec()
        req = json.dumps({"value": value, "host": host, "username": username}).encode()
        rc, out, err, _ = self.run_cmd([str(self.aesdec_bin)], timeout=20, input_bytes=req)
        if rc != 0:
            raise RuntimeError("failed to decrypt jms credential (details suppressed)")
        return out.decode("utf-8")

    def keyring_get(self, account: str):
        if sys.platform != "darwin":
            raise RuntimeError("runner supports the macOS keyring backend only; use an AES config for other platforms")
        rc, out, err, _ = self.run_cmd(
            ["/usr/bin/security", "find-generic-password", "-s", "jms-cli", "-a", account, "-w"],
            timeout=20,
        )
        if rc != 0:
            return None
        return out.decode("utf-8").rstrip("\r\n")

    def load_credentials(self) -> None:
        if yaml is None:
            raise RuntimeError("PyYAML is required to read jms credentials for the KoKo path")
        cfg_path = self.config_path()
        if not cfg_path.exists():
            raise RuntimeError(f"jms config not found at {cfg_path}; cannot build KoKo askpass credentials")
        try:
            raw = yaml.safe_load(cfg_path.read_text(encoding="utf-8"))
        except Exception:  # noqa: BLE001
            raise RuntimeError("failed to parse jms config (details suppressed)") from None
        if not isinstance(raw, dict) or not isinstance(raw.get("servers"), dict):
            raise RuntimeError("jms config has an unexpected structure")
        alias = self.args.server or raw.get("default")
        servers = raw.get("servers") or {}
        if not alias or alias not in servers or not isinstance(servers.get(alias), dict):
            raise RuntimeError("selected jms server alias was not found in config")
        srv = servers[alias]
        host = str(srv.get("host", "") or "")
        username = str(srv.get("username", "") or "")
        if not host or not username:
            raise RuntimeError("jms config is missing host or username")
        version = str(raw.get("version", "1.0"))
        backend = str(srv.get("credential_backend", "") or "")
        if backend == "":
            backend = "aes" if version.startswith("1") else ""
        password = ""
        otp_secret = ""
        if backend == "aes":
            password = self.decrypt_value(str(srv.get("password", "") or ""), host, username)
            otp_secret = self.decrypt_value(str(srv.get("otp_secret", "") or ""), host, username)
        elif backend == "keyring":
            sid = str(srv.get("id", "") or "")
            if not sid:
                raise RuntimeError("keyring server is missing its id")
            password = self.keyring_get(sid + ":password") or ""
            otp_secret = self.keyring_get(sid + ":otp") or ""
        else:
            raise RuntimeError("unsupported jms credential backend")
        if not password:
            raise RuntimeError("jms password is unavailable; cannot prepare KoKo askpass")
        self.creds = {
            "alias": alias,
            "host": host,
            "username": username,
            "password": password,
            "otp_secret": otp_secret,
            "backend": backend,
        }

    # ---------- tool / argument validation ----------

    def prepare(self) -> None:
        if self.outdir.exists():
            if any(self.outdir.iterdir()):
                raise RuntimeError(f"output directory already contains files: {self.outdir}; use a fresh --outdir")
        self.outdir.mkdir(parents=True, exist_ok=True)
        self._outdir_owned = True
        self.logdir.mkdir(parents=True, exist_ok=True)
        self.run_dir.mkdir(parents=True, exist_ok=True)
        self.work_bin.mkdir(parents=True, exist_ok=True)
        if not self.external_control:
            try:
                self.control_path.unlink()
            except FileNotFoundError:
                pass
        self._suite_log = (self.outdir / "suite.log").open("a", encoding="utf-8")
        self.log(f"output directory: {self.outdir}")
        self.log(f"phases={self.phases} paths={self.paths} rounds={self.args.rounds}")

        # Ensure scripts and binaries are present.
        for p in (SCRIPTS / "askpass_client.py", SCRIPTS / "run_bench.py"):
            try:
                p.chmod(0o700)
            except OSError:
                pass
        if not self.benchclient.exists():
            self.log("benchclient missing; building from benchmark module")
            self.go_build(self.benchclient, ["./cmd/benchclient"])
        if not self.benchserver_bin.exists():
            self.log("benchserver-linux-amd64 missing; cross-building")
            env = os.environ.copy()
            env["CGO_ENABLED"] = "0"
            env["GOOS"] = "linux"
            env["GOARCH"] = "amd64"
            go = shutil.which("go")
            if not go:
                raise RuntimeError("benchserver-linux-amd64 missing and go not found")
            rc, out, err, _ = self.run_cmd(
                [go, "build", "-o", str(self.benchserver_bin), "./cmd/benchserver"],
                timeout=180, env=env, cwd=str(ROOT),
            )
            if rc != 0:
                raise RuntimeError(f"go build benchserver failed: {tail_text(err, 300)}")
        for p, name in ((self.benchclient, "benchclient"), (self.benchserver_bin, "benchserver-linux-amd64")):
            if not p.exists():
                raise RuntimeError(f"missing {name}: {p}")
        if not os.access(self.benchclient, os.X_OK):
            raise RuntimeError(f"not executable: {self.benchclient}")

        need_iperf = bool({"iperf", "parallel"} & set(self.phases))
        if need_iperf:
            for p, name in ((self.iperf3_local, "local iperf3"), (self.iperf3_linux, "Linux iperf3 binary")):
                if not p.exists() or not os.access(p, os.X_OK):
                    raise RuntimeError(f"missing {name}: {p}; run scripts/prepare_tools.sh or pass the corresponding flag")
        if "sshping" in self.phases:
            if not self.sshping_bin.exists() or not os.access(self.sshping_bin, os.X_OK):
                raise RuntimeError(f"missing sshping binary: {self.sshping_bin}")

        if "jms" in self.paths:
            if not self.args.jms_bin:
                raise RuntimeError("--jms-bin is required when the jms path is selected")
            self.jms_bin = Path(self.args.jms_bin).expanduser().resolve()
            if not self.jms_bin.exists() or not os.access(self.jms_bin, os.X_OK):
                raise RuntimeError(f"jms binary not found or not executable: {self.jms_bin}")
            if not self.args.serve_command and not self.args.helper_bin:
                raise RuntimeError("jms path requires --serve-command REMOTE_PATH or --helper-bin LOCAL_LINUX_BINARY")
            if self.args.helper_bin:
                hb = Path(self.args.helper_bin).expanduser().resolve()
                if not hb.exists():
                    raise RuntimeError(f"helper binary not found: {hb}")
                self.helper_local = hb
            else:
                self.helper_local = None
        else:
            self.jms_bin = None
            self.helper_local = None

        if any(p in self.paths for p in ("direct", "koko", "jms")) or "sshping" in self.phases:
            if self.identity is None:
                raise RuntimeError("--identity-file is required for this benchmark")
            if not self.identity.exists():
                raise RuntimeError(f"SSH identity file not found: {self.identity}")

        if "koko" in self.paths:
            self.load_credentials()
            koko_host = self.args.koko_host or self.args.ssh_host
            if self.args.koko_user:
                self.koko_user = self.args.koko_user
            else:
                asset_addr = self.args.koko_asset_address or koko_host
                self.koko_user = f"{self.creds['username']}@{self.args.ssh_user}@{asset_addr}"
            self.koko_host = koko_host

        if "jms" in self.paths:
            if not self.args.asset and self.args.target:
                self.args.asset = self.args.target.split("@", 1)[0]
            if not self.args.asset:
                raise RuntimeError("--asset or --target is required when the jms path is selected")
            target = self.args.target
            if not target:
                target = self.args.asset
                if self.args.server:
                    target = f"{target}@{self.args.server}"
            self.jms_target = target
            self.check_existing_jms()

    def check_existing_jms(self) -> None:
        self.log("checking for pre-existing jms tunnel/forward state (read-only)")
        for command, label in ((["tunnel", "status"], "tunnel"), (["forward", "status"], "forward")):
            rc, out, err, _ = self.run_cmd([str(self.jms_bin)] + command + ["--json"], timeout=25, env=os.environ)
            if rc != 0:
                raise RuntimeError(f"jms {label} status failed rc={rc}: {tail_text(err, 250)}")
            try:
                data = json.loads(out.decode("utf-8"))
            except Exception:  # noqa: BLE001
                raise RuntimeError(f"jms {label} status returned invalid JSON") from None
            entries = data if isinstance(data, list) else ([data] if isinstance(data, dict) else [])
            matches = []
            for entry in entries:
                if not isinstance(entry, dict):
                    continue
                if entry.get("asset") != self.args.asset:
                    continue
                srv = entry.get("server")
                if self.args.server and srv not in (None, "", self.args.server):
                    continue
                matches.append(entry)
            if matches:
                raise RuntimeError(
                    f"pre-existing jms {label} state exists for asset {self.args.asset}; "
                    "this runner will not touch it. Clean it up first or use a different asset."
                )
            self.log(f"no pre-existing jms {label} state for asset {self.args.asset} (total entries={len(entries)})")
            self.meta.setdefault("preflight", {})[f"{label}_entries"] = len(entries)

    # ---------- remote asset helpers ----------

    def ssh_base(self):
        return [
            "ssh", "-F", "/dev/null", "-T",
            "-o", "BatchMode=yes",
            "-o", "ConnectTimeout=8",
            "-o", "ServerAliveInterval=5",
            "-o", "ServerAliveCountMax=3",
            "-o", "ControlMaster=auto",
            "-o", f"ControlPath={self.control_path}",
            "-o", "ControlPersist=30s",
            "-o", "StrictHostKeyChecking=accept-new",
            "-o", f"UserKnownHostsFile={self.known_hosts_asset}",
            "-o", "IdentitiesOnly=yes",
            "-o", f"IdentityFile={self.identity}",
            "-o", "LogLevel=ERROR",
            "-p", str(self.args.ssh_port),
            f"{self.args.ssh_user}@{self.args.ssh_host}",
        ]

    def ssh_run(self, script: str, timeout: float = 30, input_bytes=None, check: bool = True):
        cmd = self.ssh_base() + [script]
        rc, out, err, elapsed = self.run_cmd(cmd, timeout=timeout, input_bytes=input_bytes)
        if check and rc != 0:
            raise RuntimeError(f"asset ssh command failed rc={rc}: {tail_text(err, 300)}")
        return rc, out.decode("utf-8", "replace"), err.decode("utf-8", "replace"), elapsed

    def remote_mkdir(self) -> None:
        # Probe the asset connection first so a transient Wi-Fi stall does not
        # turn into an orphaned mktemp directory.
        for attempt in range(1, 4):
            rc, out, err, _ = self.run_cmd(self.ssh_base() + ["true"], timeout=20)
            if rc == 0:
                break
            if attempt == 3:
                raise RuntimeError(f"asset ssh connectivity check failed rc={rc}: {tail_text(err, 200)}")
            self.log(f"asset ssh connectivity check failed (attempt {attempt}); retrying")
            time.sleep(2)
        rc, out, err, _ = self.ssh_run("mktemp -d /tmp/jms-bench.XXXXXX", timeout=30)
        rdir = out.strip().splitlines()[-1].strip() if out.strip() else ""
        if not re.fullmatch(r"/tmp/jms-bench\.[A-Za-z0-9]+", rdir):
            raise RuntimeError("could not create a safe unique remote temporary directory")
        self.remote_dir = rdir
        self.meta["remote_dir"] = rdir
        self.log(f"created remote temporary directory on asset: {rdir}")

    def upload_remote(self, local_path: Path, remote_name: str) -> str:
        if not self.remote_dir:
            raise RuntimeError("remote directory is not initialized")
        remote_path = f"{self.remote_dir}/{remote_name}"
        data = local_path.read_bytes()
        local_sha = sha256_bytes(data)
        last_err = ""
        remote_sha = ""
        for attempt in range(1, 4):
            try:
                self.ssh_run(f"cat > {shlex.quote(remote_path)}", timeout=120, input_bytes=data)
                self.ssh_run(f"chmod 700 {shlex.quote(remote_path)}", timeout=30)
                rc, out, err, _ = self.ssh_run(
                    f"sha256sum {shlex.quote(remote_path)} | awk '{{print $1}}'", timeout=30
                )
                remote_sha = out.strip().splitlines()[-1].strip() if out.strip() else ""
                if remote_sha != local_sha:
                    last_err = f"hash mismatch for {remote_name}"
                else:
                    break
            except Exception as e:  # noqa: BLE001
                last_err = str(e)[:250]
            if attempt == 3:
                raise RuntimeError(f"failed to upload {remote_name} after retries: {last_err}")
            self.log(f"upload {remote_name} attempt {attempt} failed ({last_err}); retrying")
            time.sleep(2)
        self.log(f"uploaded {remote_name} to {remote_path} (sha256 {local_sha[:16]}...)")
        return remote_path

    def start_remote_services(self) -> None:
        self.remote_mkdir()
        bench_remote = self.upload_remote(self.benchserver_bin, "benchserver")
        self.meta["remote"] = {"benchserver": bench_remote, "benchserver_sha256": sha256_file(self.benchserver_bin)}
        # Start benchserver only for the duration of this run.
        cmd = (
            f"cd {shlex.quote(self.remote_dir)} || exit 1; nohup ./benchserver "
            f"-listen 0.0.0.0:{self.args.bench_port} > benchserver.log 2>&1 < /dev/null & echo $!"
        )
        rc, out, err, _ = self.ssh_run(cmd, timeout=20)
        pid = self._parse_pid(out)
        self.remote_pids["benchserver"] = pid
        self.meta["remote"]["benchserver_pid"] = pid
        self._wait_raw_bench()
        self.log(f"remote benchserver ready on asset port {self.args.bench_port} (pid {pid})")

        if {"iperf", "parallel"} & set(self.phases):
            iperf_remote = self.upload_remote(self.iperf3_linux, "iperf3")
            self.meta["remote"]["iperf3"] = iperf_remote
            self.meta["remote"]["iperf3_sha256"] = sha256_file(self.iperf3_linux)
            cmd = (
                f"cd {shlex.quote(self.remote_dir)} || exit 1; nohup ./iperf3 -s "
                f"-p {self.args.iperf_port} > iperf3.log 2>&1 < /dev/null & echo $!"
            )
            rc, out, err, _ = self.ssh_run(cmd, timeout=30)
            pid = self._parse_pid(out)
            self.remote_pids["iperf3"] = pid
            self.meta["remote"]["iperf3_pid"] = pid
            self._wait_remote_tcp(self.args.raw_host, self.args.iperf_port, 12.0, "iperf3")
            self.log(f"remote iperf3 server ready on asset port {self.args.iperf_port} (pid {pid})")

        if "jms" in self.paths:
            if self.args.serve_command:
                self.remote_helper_path = self.args.serve_command
                self.meta.setdefault("jms", {})["helper_path"] = self.remote_helper_path
                self.meta["jms"]["helper_version"] = ""
                self.meta["jms"]["helper_uploaded"] = False
                check_cmd = (
                    f"test -x {shlex.quote(self.remote_helper_path)} && "
                    f"{shlex.quote(self.remote_helper_path)} --version"
                )
                for attempt in range(1, 4):
                    try:
                        rc, out, err, _ = self.ssh_run(check_cmd, timeout=20)
                    except Exception as e:  # noqa: BLE001
                        if attempt == 3:
                            self.log(f"warning: could not verify pre-uploaded helper over the flaky control link ({str(e)[:120]}); continuing")
                            break
                        time.sleep(2)
                        continue
                    if out.strip():
                        self.meta["jms"]["helper_version"] = out.strip().splitlines()[-1].strip()
                    break
                self.log(f"using pre-uploaded asset helper: {self.remote_helper_path} ({self.meta['jms'].get('helper_version') or 'version check skipped'})")
            else:
                assert self.helper_local is not None
                self.remote_helper_path = self.upload_remote(self.helper_local, "jms-helper")
                self.helper_uploaded = True
                self.meta.setdefault("jms", {})["helper_path"] = self.remote_helper_path
                self.meta["jms"]["helper_uploaded"] = True
                self.meta["jms"]["helper_sha256"] = sha256_file(self.helper_local)
                self.meta["jms"]["helper_version"] = ""
                for attempt in range(1, 4):
                    try:
                        rc, out, err, _ = self.ssh_run(
                            f"{shlex.quote(self.remote_helper_path)} --version", timeout=20
                        )
                    except Exception:  # noqa: BLE001
                        if attempt == 3:
                            break
                        time.sleep(2)
                        continue
                    if out.strip():
                        self.meta["jms"]["helper_version"] = out.strip().splitlines()[-1].strip()
                    break
                self.log(f"uploaded asset helper: {self.remote_helper_path} ({self.meta['jms'].get('helper_version') or 'version check skipped'})")

    def _parse_pid(self, text: str) -> int:
        for line in reversed(text.strip().splitlines()):
            line = line.strip()
            if re.fullmatch(r"[0-9]+", line):
                return int(line)
        raise RuntimeError("could not parse remote process id")

    def _wait_raw_bench(self) -> None:
        ep = f"{self.args.raw_host}:{self.args.bench_port}"
        deadline = time.time() + 12
        last = ""
        while time.time() < deadline:
            rc, out, err, _ = self.run_cmd(
                [str(self.benchclient), "latency", "-addr", ep, "-label", "health-raw",
                 "-count", "1", "-warmup", "0", "-timeout", "3s"],
                timeout=6,
            )
            if rc == 0 and out.strip():
                try:
                    d = json.loads(out.decode("utf-8"))
                    if len(d.get("samples_ms") or []) == 1 and not d.get("errors"):
                        return
                except Exception:  # noqa: BLE001
                    pass
            last = tail_text(err or out, 200)
            time.sleep(0.5)
        raise RuntimeError(f"remote benchserver did not become reachable at {ep}: {last}")

    def _wait_remote_tcp(self, host: str, port: int, timeout: float, label: str) -> None:
        deadline = time.time() + timeout
        while time.time() < deadline:
            try:
                with socket.create_connection((host, port), timeout=0.5):
                    return
            except OSError:
                time.sleep(0.3)
        raise RuntimeError(f"remote {label} did not start listening on {host}:{port}")

    # ---------- local endpoints ----------

    def allocate_ports(self) -> None:
        used = set()

        def free_port() -> int:
            for _ in range(50):
                with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
                    s.bind(("127.0.0.1", 0))
                    p = s.getsockname()[1]
                if p not in used:
                    used.add(p)
                    return p
            raise RuntimeError("could not allocate a free local port")

        need_iperf = bool({"iperf", "parallel"} & set(self.phases))
        need_nested = "sshping" in self.phases
        for path in self.paths:
            if path == "raw":
                continue
            self.ports[path] = {
                "bench": free_port(),
                "iperf": free_port() if need_iperf else None,
                "nested": free_port() if need_nested else None,
            }
        self.meta["local_ports"] = self.ports

    def forward_options(self, path: str):
        p = self.ports[path]
        opts = []
        opts += ["-L", f"127.0.0.1:{p['bench']}:127.0.0.1:{self.args.bench_port}"]
        if p.get("iperf"):
            opts += ["-L", f"127.0.0.1:{p['iperf']}:127.0.0.1:{self.args.iperf_port}"]
        if p.get("nested"):
            opts += ["-L", f"127.0.0.1:{p['nested']}:127.0.0.1:22"]
        return opts

    def log_tail(self, path: Path, limit: int = 5):
        try:
            lines = path.read_text(encoding="utf-8", errors="replace").splitlines()
        except OSError:
            return ""
        return " | ".join(line.strip() for line in lines[-limit:] if line.strip())[:500]

    def wait_local_port(self, proc, port: int, timeout: float, logpath: Path, label: str) -> None:
        deadline = time.time() + timeout
        while time.time() < deadline:
            if proc.poll() is not None:
                raise RuntimeError(
                    f"{label} ssh exited rc={proc.returncode} before local port {port} opened: "
                    f"{self.log_tail(logpath)}"
                )
            try:
                with socket.create_connection(("127.0.0.1", port), timeout=0.4):
                    return
            except OSError:
                time.sleep(0.15)
        raise RuntimeError(f"{label} local port {port} did not open within {timeout}s: {self.log_tail(logpath)}")

    def stop_local_proc(self, name: str) -> None:
        proc = self.procs.pop(name, None)
        if proc is None:
            return
        try:
            if proc.stdin is not None:
                proc.stdin.close()
        except OSError:
            pass
        if proc.poll() is None:
            try:
                os.killpg(proc.pid, signal.SIGTERM)
            except OSError:
                try:
                    proc.terminate()
                except OSError:
                    pass
            try:
                proc.wait(timeout=4)
            except subprocess.TimeoutExpired:
                try:
                    os.killpg(proc.pid, signal.SIGKILL)
                except OSError:
                    try:
                        proc.kill()
                    except OSError:
                        pass
                try:
                    proc.wait(timeout=4)
                except subprocess.TimeoutExpired:
                    pass

    def start_direct(self) -> None:
        if "direct" not in self.paths:
            return
        logpath = self.logdir / "direct_ssh.err"
        cmd = [
            "ssh", "-F", "/dev/null", "-N", "-T", "-v",
            "-o", "BatchMode=yes",
            "-o", "IdentitiesOnly=yes",
            "-o", f"IdentityFile={self.identity}",
            "-o", "ExitOnForwardFailure=yes",
            "-o", "ConnectTimeout=10",
            "-o", "StrictHostKeyChecking=accept-new",
            "-o", f"UserKnownHostsFile={self.known_hosts_asset}",
            "-p", str(self.args.ssh_port),
        ] + self.forward_options("direct") + [f"{self.args.ssh_user}@{self.args.ssh_host}"]
        with logpath.open("wb") as errf:
            proc = subprocess.Popen(cmd, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=errf,
                                    start_new_session=True)
        self.procs["direct"] = proc
        self.wait_local_port(proc, self.ports["direct"]["bench"], 20, logpath, "direct")
        self.wait_path_health("direct", 15, logpath)
        self.log(f"direct OpenSSH forward ready on local port {self.ports['direct']['bench']} (pid {proc.pid})")

    def start_koko(self) -> None:
        if "koko" not in self.paths:
            return
        assert self.creds is not None
        # Keep the socket path short: AF_UNIX paths are limited to ~104 bytes on
        # macOS, and the repository path itself is already long.
        sockdir = Path(tempfile.mkdtemp(prefix="jms-bench-askpass-", dir="/tmp"))
        os.chmod(sockdir, 0o700)
        sockpath = sockdir / "agent.sock"
        self.askpass = AskpassAgent(sockpath, self.creds["password"], self.creds["otp_secret"], self.log)
        self.askpass.start()
        logpath = self.logdir / "koko_ssh.err"
        cmd = [
            "ssh", "-F", "/dev/null", "-T", "-v",
            "-o", "BatchMode=no",
            "-o", "NumberOfPasswordPrompts=2",
            "-o", "PreferredAuthentications=password,keyboard-interactive",
            "-o", "PubkeyAuthentication=no",
            "-o", "KbdInteractiveAuthentication=yes",
            "-o", "IdentitiesOnly=yes",
            "-o", "IdentityFile=none",
            "-o", "ExitOnForwardFailure=yes",
            "-o", "ConnectTimeout=10",
            "-o", "StrictHostKeyChecking=accept-new",
            "-o", f"UserKnownHostsFile={self.known_hosts_koko}",
            "-p", str(self.args.koko_port),
            "-l", self.koko_user,
        ] + self.forward_options("koko") + [self.koko_host]
        env = {k: os.environ[k] for k in ("PATH", "HOME", "USER", "LOGNAME", "TMPDIR", "LANG", "LC_ALL", "SHELL") if k in os.environ}
        env.update({
            "SSH_ASKPASS": str(SCRIPTS / "askpass_client.py"),
            "SSH_ASKPASS_REQUIRE": "force",
            "DISPLAY": "none",
            "JMS_BENCH_ASKPASS_SOCK": str(sockpath),
        })
        with logpath.open("wb") as errf:
            proc = subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.DEVNULL, stderr=errf, env=env,
                                    start_new_session=True)
        self.procs["koko"] = proc
        self.wait_local_port(proc, self.ports["koko"]["bench"], 35, logpath, "koko")
        # KoKo registers its VS Code/tunnel session asynchronously after auth;
        # wait for that registration before using direct-tcpip forwarding.
        time.sleep(self.args.koko_settle_seconds)
        self.wait_path_health("koko", 20, logpath)
        self.log(f"KoKo no-PTY SSH forward ready on local port {self.ports['koko']['bench']} (pid {proc.pid}, settled {self.args.koko_settle_seconds}s)")

    def wait_path_health(self, path: str, timeout: float, logpath=None) -> None:
        ep = self.endpoints[path]["bench"]
        deadline = time.time() + timeout
        last = ""
        while time.time() < deadline:
            proc = self.procs.get(path)
            if proc is not None and proc.poll() is not None:
                raise RuntimeError(f"{path} ssh exited rc={proc.returncode}: {self.log_tail(logpath) if logpath else ''}")
            rc, out, err, _ = self.run_cmd(
                [str(self.benchclient), "latency", "-addr", ep, "-label", f"health-{path}",
                 "-count", "1", "-warmup", "0", "-timeout", "5s"],
                timeout=8,
            )
            if rc == 0 and out.strip():
                try:
                    d = json.loads(out.decode("utf-8"))
                    if len(d.get("samples_ms") or []) == 1 and not d.get("errors"):
                        return
                    last = str(d.get("errors") or "bad health response")[:200]
                except Exception:  # noqa: BLE001
                    last = "invalid health JSON"
            else:
                last = tail_text(err or out, 200)
            time.sleep(0.5)
        raise RuntimeError(f"{path} endpoint health check failed: {last}; log: {self.log_tail(logpath) if logpath else ''}")

    def start_jms(self) -> None:
        if "jms" not in self.paths:
            return
        assert self.jms_bin is not None and self.jms_target and self.remote_helper_path
        cmd = [
            str(self.jms_bin), "tunnel", "up", self.jms_target,
            "--serve-command", self.remote_helper_path,
            "--stdin-window", self.args.stdin_window,
            "--json",
        ]
        rc, out, err, elapsed = self.run_cmd(cmd, timeout=120, env=os.environ)
        (self.outdir / "owner_up.json").write_bytes(out)
        (self.outdir / "owner_up.err").write_bytes(err)
        if rc != 0:
            raise RuntimeError(f"jms tunnel up failed rc={rc}: {tail_text(err, 300)}")
        try:
            status = json.loads(out.decode("utf-8"))
        except Exception:  # noqa: BLE001
            raise RuntimeError("jms tunnel up returned invalid JSON") from None
        self.owner_up = status
        self.jms_owner_pid = status.get("pid")
        if status.get("state") != "ready" or status.get("compatible") is not True:
            raise RuntimeError(
                f"jms tunnel not ready/compatible: state={status.get('state')} compatible={status.get('compatible')}"
            )
        self.meta.setdefault("jms", {}).update({
            "jms_bin": str(self.jms_bin),
            "version": status.get("client_version"),
            "revision": status.get("client_revision"),
            "daemon_version": status.get("daemon_version"),
            "daemon_revision": status.get("daemon_revision"),
            "helper_version": status.get("helper_version"),
            "helper_revision": status.get("helper_revision"),
            "protocol_version": status.get("protocol_version"),
            "helper_protocol_version": status.get("helper_protocol_version"),
            "state": status.get("state"),
            "link": status.get("link"),
            "owner_pid": status.get("pid"),
            "serve_pid": status.get("serve_pid"),
            "owner_up_seconds": round(elapsed, 3),
        })
        self.log(
            f"jms tunnel up ready in {elapsed:.2f}s: version={status.get('client_version')} "
            f"revision={str(status.get('client_revision'))[:12]} state={status.get('state')} "
            f"link={status.get('link')} pid={status.get('pid')}"
        )

        args = [str(self.jms_bin), "forward", "up"]
        self.jms_mappings = []
        p = self.ports["jms"]
        mapping_defs = [(p["bench"], self.args.bench_port)]
        if p.get("iperf"):
            mapping_defs.append((p["iperf"], self.args.iperf_port))
        if p.get("nested"):
            mapping_defs.append((p["nested"], 22))
        for local_port, remote_port in mapping_defs:
            args += ["-L", f"127.0.0.1:{local_port}:127.0.0.1:{remote_port}"]
            self.jms_mappings.append({"local": f"127.0.0.1:{local_port}", "remote": f"127.0.0.1:{remote_port}"})
        args += [self.jms_target]
        rc, out, err, elapsed = self.run_cmd(args, timeout=60, env=os.environ)
        (self.logdir / "forward_up.out").write_bytes(out)
        (self.logdir / "forward_up.err").write_bytes(err)
        if rc != 0:
            raise RuntimeError(f"jms forward up failed rc={rc}: {tail_text(err, 300)}")
        self.log(f"jms forward mappings added: {len(self.jms_mappings)} mappings in {elapsed:.2f}s")

        # Verify owner and mappings through read-only status, then health probe.
        rc, out, err, _ = self.run_cmd([str(self.jms_bin), "forward", "status", "--json"], timeout=25, env=os.environ)
        if rc != 0:
            raise RuntimeError(f"jms forward status failed rc={rc}: {tail_text(err, 200)}")
        try:
            fwd = json.loads(out.decode("utf-8"))
        except Exception:  # noqa: BLE001
            raise RuntimeError("jms forward status returned invalid JSON") from None
        self.meta["jms"]["forward_status"] = fwd if isinstance(fwd, (list, dict)) else []
        self.wait_path_health("jms", 20)
        self.log(f"jms forward endpoint ready on local port {p['bench']}")

    # ---------- environments and health ----------

    def build_endpoints(self) -> None:
        raw_ep = f"{self.args.raw_host}:{self.args.bench_port}"
        raw_iperf = f"{self.args.raw_host}:{self.args.iperf_port}" if {"iperf", "parallel"} & set(self.phases) else None
        self.endpoints = {
            "raw": {"bench": raw_ep, "iperf": raw_iperf, "nested": None},
        }
        for path in self.paths:
            if path == "raw":
                continue
            p = self.ports[path]
            self.endpoints[path] = {
                "bench": f"127.0.0.1:{p['bench']}",
                "iperf": f"127.0.0.1:{p['iperf']}" if p.get("iperf") else None,
                "nested": f"127.0.0.1:{p['nested']}" if p.get("nested") else None,
            }
        self.meta["endpoints"] = self.endpoints

    def collect_environment(self) -> None:
        env = {"collected_at": now_iso(), "local": {}, "remote": {}}
        def cap(cmd, timeout=10):
            rc, out, err, _ = self.run_cmd(cmd, timeout=timeout)
            return tail_text(out or err, 400)
        env["local"] = {
            "platform": sys.platform,
            "uname": cap(["uname", "-srm"]),
            "ssh": cap(["ssh", "-V"]),
            "go": cap(["go", "version"]),
            "python": sys.version.split()[0],
            "jms_version": cap([str(self.jms_bin), "--version"]) if self.jms_bin else "",
            "jms_go_buildinfo": cap(["go", "version", "-m", str(self.jms_bin)]) if self.jms_bin else "",
            "iperf3": cap([str(self.iperf3_local), "--version"]) if self.iperf3_local.exists() else "",
            "sshping": cap([str(self.sshping_bin), "--version"]) if self.sshping_bin.exists() else "",
        }
        try:
            rc, out, err, _ = self.ssh_run(
                "printf 'hostname=%s\\n' \"$(hostname)\"; printf 'uname=%s\\n' \"$(uname -srm)\"; "
                "printf 'user=%s\\n' \"$(id -un)\"",
                timeout=15,
            )
            env["remote"]["identity"] = out.strip()
            rc, out, err, _ = self.ssh_run(f"{shlex.quote(self.remote_helper_path)} --version" if self.remote_helper_path else "true", timeout=15)
            env["remote"]["helper_version"] = out.strip()
        except Exception as e:  # noqa: BLE001
            env["remote"]["error"] = str(e)[:200]
        env["network"] = {
            "ssh_host": self.args.ssh_host,
            "ssh_user": self.args.ssh_user,
            "bench_port": self.args.bench_port,
            "iperf_port": self.args.iperf_port,
        }
        (self.outdir / "environment.json").write_text(json.dumps(env, indent=2, ensure_ascii=False), encoding="utf-8")
        self.meta["environment"] = env

    def health_check(self, label: str = "") -> None:
        for path in self.paths:
            ep = self.endpoints[path]["bench"]
            last = ""
            for attempt in range(1, 4):
                rc, out, err, _ = self.run_cmd(
                    [str(self.benchclient), "latency", "-addr", ep, "-label", f"health-{path}",
                     "-count", "1", "-warmup", "0", "-timeout", "8s"],
                    timeout=12,
                )
                ok = rc == 0 and bool(out.strip())
                if ok:
                    try:
                        d = json.loads(out.decode("utf-8"))
                        ok = len(d.get("samples_ms") or []) == 1 and not d.get("errors")
                    except Exception:  # noqa: BLE001
                        ok = False
                if ok:
                    break
                last = f"rc={rc} {tail_text(err, 200)}"
                if attempt < 3:
                    self.log(f"health check transient failure for {path} ({label}), attempt {attempt}/3: {last}; retrying")
                    time.sleep(1.0)
            else:
                msg = f"health check failed for {path} ({label}): {last}"
                self.failures.append(msg)
                self.log(msg)
                raise RuntimeError(msg)
        self.log(f"health check complete{(' ' + label) if label else ''}")
        time.sleep(0.2)

    # ---------- result recording ----------

    def record(self, rec: dict) -> None:
        with (self.outdir / "index.jsonl").open("a", encoding="utf-8") as f:
            f.write(json.dumps(rec, ensure_ascii=False) + "\n")

    def save_failed_attempt(self, name: str, attempt: int, out: bytes, err: bytes) -> None:
        d = self.outdir / "failed"
        d.mkdir(exist_ok=True)
        (d / f"{name}.attempt{attempt}.out").write_bytes(out)
        (d / f"{name}.attempt{attempt}.err").write_bytes(err)

    def run_bench(self, name: str, phase: str, path: str, round_no: int, args: list[str], timeout: float,
                  validate, direction: str = "", retries: int = 1) -> dict:
        outname = f"{name}.json"
        cmd = [str(self.benchclient)] + args
        attempts = 0
        last_err = ""
        while attempts <= retries:
            attempts += 1
            rc, out, err, elapsed = self.run_cmd(cmd, timeout=timeout)
            data = None
            problem = ""
            if rc != 0:
                problem = f"exit {rc}: {tail_text(err, 300)}"
            elif not out.strip():
                problem = f"empty stdout; stderr={tail_text(err, 200)}"
            else:
                try:
                    data = json.loads(out.decode("utf-8"))
                except Exception as e:  # noqa: BLE001
                    problem = f"invalid JSON: {e}"
                else:
                    problem = validate(data) or ""
            rec = {
                "ts": now_iso(), "phase": phase, "round": round_no, "path": path,
                "direction": direction, "attempt": attempts, "argv": args,
                "elapsed_s": round(elapsed, 3), "rc": rc, "problem": problem, "file": outname,
            }
            if problem == "":
                (self.outdir / outname).write_bytes(out)
                self.record(rec)
                self.log(f"{name}: ok ({elapsed:.2f}s, attempt {attempts})")
                return data
            self.save_failed_attempt(name, attempts, out, err)
            last_err = problem
            self.log(f"{name}: FAILED attempt {attempts}: {problem}")
            if attempts <= retries:
                time.sleep(2.0)
        rec.update({"problem": last_err, "failed": True})
        self.record(rec)
        self.failures.append(f"{name}: {last_err}")
        if not self.args.keep_going:
            raise RuntimeError(f"{name} failed: {last_err}")
        return {}

    def run_iperf(self, phase: str, name: str, path: str, round_no: int, direction: str, parallel: int,
                  seconds: int, retries: int = 1) -> dict:
        ep = self.endpoints[path]["iperf"]
        if not ep:
            raise RuntimeError(f"no iperf endpoint for {path}")
        host, port = ep.rsplit(":", 1)
        cmd = [
            str(self.iperf3_local), "-c", host, "-p", port,
            "-t", str(seconds), "-P", str(parallel), "-J", "--connect-timeout", "8000",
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
                problem = f"exit {rc}: {tail_text(err, 300)}"
            else:
                try:
                    data = json.loads(out.decode("utf-8"))
                except Exception as e:  # noqa: BLE001
                    problem = f"json: {e}"
                else:
                    if data.get("error"):
                        problem = f"iperf error: {tail_text(str(data['error']), 200)}"
                    elif not data.get("end", {}).get("sum_received"):
                        problem = "missing end.sum_received"
            rec = {
                "ts": now_iso(), "phase": phase, "round": round_no, "path": path,
                "direction": direction, "parallel": parallel, "attempt": attempts,
                "cmd": " ".join(cmd), "elapsed_s": round(elapsed, 3), "rc": rc,
                "problem": problem, "file": outname,
            }
            if problem == "":
                (self.outdir / outname).write_bytes(out)
                rec["summary"] = iperf_summary(data)
                self.record(rec)
                sm = rec["summary"]
                self.log(f"{name}: ok ({elapsed:.2f}s, {sm['mib_per_s']:.1f} MiB/s, retrans={sm['retransmits']}, attempt {attempts})")
                return data
            self.save_failed_attempt(name, attempts, out, err)
            last_err = problem
            self.log(f"{name}: FAILED attempt {attempts}: {problem}")
            if attempts <= retries:
                time.sleep(2.0)
        rec.update({"problem": last_err, "failed": True})
        self.record(rec)
        self.failures.append(f"{name}: {last_err}")
        if not self.args.keep_going:
            raise RuntimeError(f"{name} failed: {last_err}")
        return {}

    # ---------- validators ----------

    @staticmethod
    def check_latency_seq(d: dict) -> str:
        if d.get("errors"):
            return f"errors: {d['errors'][:1]}"
        n = len(d.get("samples_ms") or [])
        if n < 70:
            return f"only {n} samples"
        if d.get("mode") != "seq":
            return f"unexpected mode {d.get('mode')}"
        return ""

    @staticmethod
    def check_burst(d: dict) -> str:
        if d.get("errors"):
            return f"errors: {d['errors'][:1]}"
        bursts = d.get("bursts") or []
        if len(bursts) < 5 or any(len(b.get("response_ms") or []) != 50 for b in bursts):
            return f"incomplete bursts: {len(bursts)}"
        return ""

    @staticmethod
    def check_connect(expected: int):
        def check(d: dict) -> str:
            if d.get("errors"):
                return f"errors: {d['errors'][:1]}"
            n = len(d.get("samples_ms") or [])
            if n != expected:
                return f"got {n} samples, want {expected}"
            return ""
        return check

    @staticmethod
    def check_load(d: dict) -> str:
        if (d.get("load") or {}).get("errors"):
            return f"load errors: {d['load']['errors'][:1]}"
        if (d.get("load") or {}).get("bytes", 0) <= 0:
            return "load transferred no bytes"
        if (d.get("probe") or {}).get("errors"):
            return f"probe errors: {d['probe']['errors'][:1]}"
        if len((d.get("probe") or {}).get("samples_ms") or []) < 5:
            return "too few probe samples"
        return ""

    # ---------- phases ----------

    def phase_connect(self) -> None:
        rounds = self.args.rounds
        for rnd in range(rounds):
            self.health_check(f"connect r{rnd}")
            order = rotate(self.paths, rnd)
            tests = [("seq", 15, 1, 3), ("c8", 8, 8, 1), ("c16", 16, 16, 1)]
            tests = rotate(tests, rnd)
            for path in order:
                for tag, count, conc, warm in tests:
                    name = f"connect_r{rnd}_{path}_{tag}"
                    self.run_bench(
                        name, "connect", path, rnd,
                        ["connect", "-addr", self.endpoints[path]["bench"], "-label", path,
                         "-count", str(count), "-concurrency", str(conc),
                         "-warmup", str(warm), "-timeout", "25s"],
                        timeout=60, validate=self.check_connect(count),
                    )
                    time.sleep(0.3)

    def phase_latency(self) -> None:
        rounds = self.args.rounds
        for rnd in range(rounds):
            self.health_check(f"latency r{rnd}")
            order = rotate(self.paths, rnd)
            for path in order:
                base = f"latency_r{rnd}_{path}"
                tasks = [
                    ("seq", ["latency", "-addr", self.endpoints[path]["bench"], "-label", path,
                             "-size", "64", "-count", "80", "-gap", "10ms",
                             "-warmup", "10", "-timeout", "8s"], 30, self.check_latency_seq),
                    ("burst", ["latency", "-addr", self.endpoints[path]["bench"], "-label", path,
                               "-size", "64", "-burst", "50", "-rounds", "5",
                               "-warmup", "10", "-timeout", "8s"], 30, self.check_burst),
                ]
                if rnd % 2 == 1:
                    tasks.reverse()
                for tag, argv, timeout, validate in tasks:
                    self.run_bench(f"{base}_{tag}", "latency", path, rnd, argv, timeout=timeout, validate=validate)

    def phase_iperf(self) -> None:
        rounds = self.args.rounds
        for rnd in range(rounds):
            self.health_check(f"iperf r{rnd}")
            order = rotate(self.paths, rnd)
            dirs = ["upload", "download"]
            if rnd % 2 == 1:
                dirs.reverse()
            for path in order:
                for direction in dirs:
                    name = f"iperf_r{rnd}_{path}_{direction}"
                    self.run_iperf("iperf", name, path, rnd, direction, 1, self.args.iperf_seconds)
                    time.sleep(1.0)

    def phase_parallel(self) -> None:
        rounds = self.args.parallel_rounds
        for rnd in range(rounds):
            self.health_check(f"parallel r{rnd}")
            order = rotate(self.paths, rnd)
            dirs = ["upload", "download"]
            if rnd % 2 == 1:
                dirs.reverse()
            for path in order:
                for direction in dirs:
                    name = f"parallel_r{rnd}_{path}_{direction}_p4"
                    self.run_iperf("parallel", name, path, rnd, direction, 4, self.args.parallel_seconds)
                    time.sleep(1.0)

    def phase_load(self) -> None:
        rounds = self.args.load_rounds
        for rnd in range(rounds):
            self.health_check(f"load r{rnd}")
            order = rotate(self.paths, rnd)
            dirs = ["upload", "download"]
            if rnd % 2 == 1:
                dirs.reverse()
            for path in order:
                for direction in dirs:
                    name = f"load_r{rnd}_{path}_{direction}"
                    ep = self.endpoints[path]["bench"]
                    self.run_bench(
                        name, "load", path, rnd,
                        ["load", "-probe-addr", ep, "-load-addr", ep, "-label", path,
                         "-direction", direction, "-duration", "10s",
                         "-ramp", "1s", "-tail", "500ms",
                         "-probe-gap", "10ms", "-probe-size", "64",
                         "-probe-timeout", "5s", "-warmup", "10",
                         "-chunk", "32768", "-timeout", "30s"],
                        timeout=45, validate=self.check_load, direction=direction,
                    )
                    time.sleep(1.0)

    def phase_sshping(self) -> None:
        if not self.sshping_bin.exists():
            raise RuntimeError("sshping binary missing")
        outdir = self.outdir / "sshping"
        outdir.mkdir(parents=True, exist_ok=True)
        cfg = self.run_dir / "sshping_config"
        cfg.write_text(
            "Host *\n"
            "  StrictHostKeyChecking accept-new\n"
            f"  UserKnownHostsFile {self.known_hosts_sshping}\n"
            f"  IdentityFile {self.identity}\n"
            "  IdentitiesOnly yes\n"
            "  LogLevel ERROR\n",
            encoding="utf-8",
        )
        cfg.chmod(0o600)
        targets = {"native_direct": f"{self.args.ssh_user}@{self.args.ssh_host}"}
        if "direct" in self.paths and self.endpoints.get("direct", {}).get("nested"):
            host, port = self.endpoints["direct"]["nested"].rsplit(":", 1)
            targets["direct_forward_nested"] = f"{self.args.ssh_user}@{host}:{port}"
        if "koko" in self.paths and self.endpoints.get("koko", {}).get("nested"):
            host, port = self.endpoints["koko"]["nested"].rsplit(":", 1)
            targets["koko_forward_nested"] = f"{self.args.ssh_user}@{host}:{port}"
        if "jms" in self.paths and self.endpoints.get("jms", {}).get("nested"):
            host, port = self.endpoints["jms"]["nested"].rsplit(":", 1)
            targets["jms_forward_nested"] = f"{self.args.ssh_user}@{host}:{port}"
        if not self.remote_dir:
            raise RuntimeError("remote directory missing for sshping")
        remote_file = f"{self.remote_dir}/sshping-test.tmp"
        summary = {"targets": {}, "failures": [], "tool": "sshping 0.6.0", "params": {
            "reps": self.args.sshping_reps,
            "echo_chars": 200, "size": "2MiB", "chunk": "512KiB", "remote_file": remote_file,
        }}
        for target_name, target in targets.items():
            summary["targets"][target_name] = []
            for r in range(self.args.sshping_reps):
                cmd = [
                    str(self.sshping_bin), "-A", "false", "-f", str(cfg), "-o", "json",
                    "-T", "20", "-c", "200", "-s", "2MiB", "-u", "512KiB",
                    "-z", remote_file, target,
                ]
                attempt = 0
                while True:
                    attempt += 1
                    rc, out, err, elapsed = self.run_cmd(cmd, timeout=60)
                    fname = f"{target_name}_r{r}.json"
                    if rc == 0 and out.strip():
                        try:
                            d = json.loads(out.decode("utf-8"))
                        except Exception as e:  # noqa: BLE001
                            err += f"\njson: {e}".encode()
                        else:
                            (outdir / fname).write_bytes(out)
                            s = summarize_sshping(d)
                            s.update({"round": r, "attempt": attempt, "elapsed_s": round(elapsed, 3)})
                            summary["targets"][target_name].append(s)
                            self.log(
                                f"sshping {target_name} r{r}: echo med {s['echo_median_ms']:.2f} "
                                f"p95 {s['echo_p95_ms']:.2f} ms; up {s['upload_mb_s']:.1f} "
                                f"down {s['download_mb_s']:.1f} MB/s; connect {s['connect_ms']:.0f} ms"
                            )
                            break
                    (outdir / f"{target_name}_r{r}.err").write_text(
                        f"attempt={attempt} rc={rc} elapsed={elapsed:.2f}\n{tail_text(err, 1500)}\n", encoding="utf-8")
                    self.log(f"sshping {target_name} r{r} attempt {attempt} FAILED rc={rc}: {tail_text(err, 180)}")
                    if attempt >= 2:
                        summary["failures"].append({"target": target_name, "round": r, "error": tail_text(err, 400)})
                        self.failures.append(f"sshping {target_name} r{r}: failed")
                        break
                    time.sleep(2.0)
        (outdir / "summary.json").write_text(json.dumps(summary, indent=2, ensure_ascii=False), encoding="utf-8")
        (outdir / "summary.md").write_text(render_sshping_markdown(summary), encoding="utf-8")
        self.sshping_summary = summary
        self.meta["sshping"] = summary
        self.log(f"sshping done: failures={len(summary['failures'])}")

    # ---------- analysis / cleanup ----------

    def run_analysis(self) -> None:
        analyze = SCRIPTS / "analyze.py"
        cmd = [sys.executable, str(analyze), "--dir", str(self.outdir)]
        rc, out, err, elapsed = self.run_cmd(cmd, timeout=60, env=os.environ)
        (self.outdir / "summary_stdout.txt").write_bytes(out)
        if rc != 0:
            msg = f"analyze.py failed rc={rc}: {tail_text(err, 300)}"
            self.log(msg)
            self.failures.append(msg)
        else:
            self.log(f"analyze.py summary generated ({elapsed:.2f}s)")
        if self.sshping_summary is not None:
            self.log("sshping summary written under sshping/")

    def stop_remote(self) -> None:
        info = {}
        pid_values = [str(p) for p in self.remote_pids.values()]
        pids = " ".join(pid_values)
        rdir = self.remote_dir
        valid_rdir = bool(rdir and re.fullmatch(r"/tmp/jms-bench\.[A-Za-z0-9]+", rdir))
        parts = []
        if pids:
            parts.append(
                f"for p in {pids}; do kill -TERM \"$p\" 2>/dev/null || true; done; "
                f"sleep 0.7; for p in {pids}; do kill -KILL \"$p\" 2>/dev/null || true; done"
            )
        if valid_rdir:
            parts.append(f"rm -rf -- {shlex.quote(rdir)}")
        if parts:
            combined = "; ".join(parts)
            # The asset control link is occasionally lossy; retry idempotent
            # cleanup commands and verify with a single follow-up probe.
            command_ok = False
            retry_errors = []
            for attempt in range(1, 4):
                rc, out, err, _ = self.run_cmd(self.ssh_base() + [combined], timeout=30)
                if rc == 0:
                    command_ok = True
                    break
                retry_errors.append(f"attempt {attempt}: rc={rc}")
                time.sleep(2)
            if retry_errors:
                info["cleanup_retry_errors"] = retry_errors
            if not command_ok:
                msg = f"remote cleanup command failed after retries: {'; '.join(retry_errors)}"
                self.failures.append(msg)
                self.log(msg)
        check_parts = []
        if pids:
            check_parts.append(
                "for p in " + " ".join(str(p) for p in self.remote_pids.values()) +
                "; do if kill -0 \"$p\" 2>/dev/null; then echo \"$p alive\"; fi; done"
            )
        if valid_rdir:
            check_parts.append(f"test ! -e {shlex.quote(rdir)} && echo removed || echo present")
        if check_parts:
            check_cmd = "; ".join(check_parts)
            check_out = ""
            for attempt in range(1, 3):
                rc, out, err, _ = self.run_cmd(self.ssh_base() + [check_cmd], timeout=20)
                if rc == 0:
                    check_out = out.decode("utf-8", "replace").strip()
                    break
                time.sleep(2)
            else:
                check_out = "check-error: control link unavailable"
            info["check"] = check_out
            lines = [line.strip() for line in check_out.splitlines() if line.strip()]
            info["remaining_pids"] = "; ".join(line for line in lines if "alive" in line)
            if info["remaining_pids"]:
                msg = f"remote cleanup left processes alive: {info['remaining_pids']}"
                self.failures.append(msg)
                self.log(msg)
            if valid_rdir:
                info["dir_removed"] = "removed" in lines
                if not info["dir_removed"]:
                    info["dir_error"] = check_out[:200]
                    msg = f"remote cleanup did not remove {rdir}: {check_out[:200]}"
                    self.failures.append(msg)
                    self.log(msg)
            if check_out.startswith("check-error"):
                msg = f"remote cleanup verification failed: {check_out}"
                self.failures.append(msg)
                self.log(msg)
        info["pids"] = dict(self.remote_pids)
        if self.remote_dir and not valid_rdir:
            info["dir_removed"] = False
            info["dir_error"] = "refusing to remove unexpected path"
            msg = f"remote cleanup refused unexpected path: {self.remote_dir}"
            self.failures.append(msg)
            self.log(msg)
        self.cleanup_info["remote"] = info
        if self.external_control:
            info["control_master_external"] = True
        else:
            # Close the setup/cleanup control master if it is still alive; it
            # is independent of all measured forwarding connections.
            try:
                self.run_cmd(
                    ["ssh", "-S", str(self.control_path), "-O", "exit",
                     f"{self.args.ssh_user}@{self.args.ssh_host}"],
                    timeout=10,
                )
            except Exception:  # noqa: BLE001
                pass
            try:
                self.control_path.unlink()
            except FileNotFoundError:
                pass
            info["control_master_closed"] = not self.control_path.exists()
        self.remote_pids = {}

    def stop_jms(self) -> None:
        info = {}
        if "jms" not in self.paths:
            self.cleanup_info["jms"] = {"skipped": True}
            return
        assert self.jms_bin is not None and self.jms_target
        # Remove only the exact mappings this run created, then stop this target owner.
        for m in self.jms_mappings:
            rc, out, err, _ = self.run_cmd(
                [str(self.jms_bin), "forward", "down", "--local", m["local"], self.jms_target],
                timeout=30, env=os.environ,
            )
            self.log(f"jms forward down {m['local']}: rc={rc}{(' ' + tail_text(err, 160)) if rc else ''}")
        rc, out, err, _ = self.run_cmd(
            [str(self.jms_bin), "tunnel", "down", self.jms_target], timeout=30, env=os.environ
        )
        info["tunnel_down_rc"] = rc
        info["tunnel_down_err"] = tail_text(err, 200) if rc else ""
        self.log(f"jms tunnel down {self.jms_target}: rc={rc}{(' ' + tail_text(err, 160)) if rc else ''}")
        # Verify our owner is gone and our local ports are closed.
        time.sleep(0.5)
        deadline = time.time() + 8
        remaining = None
        while time.time() < deadline:
            rc, out, err, _ = self.run_cmd([str(self.jms_bin), "tunnel", "status", "--json"], timeout=20, env=os.environ)
            if rc == 0:
                try:
                    entries = json.loads(out.decode("utf-8"))
                    entries = entries if isinstance(entries, list) else ([entries] if isinstance(entries, dict) else [])
                    remaining = [e for e in entries if isinstance(e, dict) and e.get("pid") == self.jms_owner_pid]
                except Exception:  # noqa: BLE001
                    remaining = None
            if remaining == []:
                break
            time.sleep(0.5)
        info["owner_remaining"] = remaining
        closed = True
        for m in self.jms_mappings:
            host, port = m["local"].rsplit(":", 1)
            try:
                with socket.create_connection((host, int(port)), timeout=0.4):
                    closed = False
            except OSError:
                pass
        info["local_ports_closed"] = closed
        info["mappings_removed"] = len(self.jms_mappings)
        self.cleanup_info["jms"] = info
        if remaining not in (None, []):
            self.failures.append(f"jms owner pid {self.jms_owner_pid} still present after tunnel down")
        if not closed:
            self.failures.append("jms forward local ports remained open after cleanup")
        self.jms_mappings = []

    def stop_local_endpoints(self) -> None:
        info = {}
        for name in ("koko", "direct"):
            self.stop_local_proc(name)
        if self.askpass is not None:
            self.askpass.stop()
            self.askpass = None
        self.creds = None
        closed_ports = {}
        open_ports = []
        for path in ("direct", "koko"):
            if path in self.ports:
                for kind, port in self.ports[path].items():
                    if not port:
                        continue
                    try:
                        with socket.create_connection(("127.0.0.1", port), timeout=0.4):
                            closed = False
                    except OSError:
                        closed = True
                    closed_ports[f"{path}_{kind}"] = closed
                    if not closed:
                        open_ports.append(f"{path}_{kind}:{port}")
        info["ports_closed"] = closed_ports
        if open_ports:
            msg = f"local forward ports remained open after cleanup: {', '.join(open_ports)}"
            self.failures.append(msg)
            self.log(msg)
        info["procs"] = {name: (p.poll() is not None) for name, p in self.procs.items()}
        for name, p in list(self.procs.items()):
            if p.poll() is None:
                self.failures.append(f"local {name} ssh process still running after cleanup")
        self.cleanup_info["local"] = info

    def cleanup(self) -> None:
        if self.cleanup_info.get("done"):
            return
        self.log("cleaning up benchmark endpoints and remote temporary artifacts")
        try:
            self.stop_local_endpoints()
        except Exception as e:  # noqa: BLE001
            self.failures.append(f"local cleanup error: {e}")
            self.log(f"local cleanup error: {e}")
        try:
            self.stop_jms()
        except Exception as e:  # noqa: BLE001
            self.failures.append(f"jms cleanup error: {e}")
            self.log(f"jms cleanup error: {e}")
        try:
            self.stop_remote()
        except Exception as e:  # noqa: BLE001
            self.failures.append(f"remote cleanup error: {e}")
            self.log(f"remote cleanup error: {e}")
        self.cleanup_info["done"] = True
        self.log(f"cleanup complete: {json.dumps(self.cleanup_info, ensure_ascii=False)}")

    # ---------- main run ----------

    def run(self) -> int:
        try:
            self.prepare()
            self.allocate_ports()
            self.build_endpoints()
            # Remote benchserver is needed for raw and health checks.
            self.start_remote_services()
            if "direct" in self.paths:
                self.start_direct()
            if "koko" in self.paths:
                self.start_koko()
            if "jms" in self.paths:
                self.start_jms()
            # Final readiness probe across all selected paths before measuring.
            self.health_check("setup")
            self.collect_environment()

            phase_funcs = {
                "connect": self.phase_connect,
                "latency": self.phase_latency,
                "iperf": self.phase_iperf,
                "parallel": self.phase_parallel,
                "load": self.phase_load,
                "sshping": self.phase_sshping,
            }
            for phase in self.phases:
                if phase not in phase_funcs:
                    raise RuntimeError(f"unknown phase {phase}")
                self.log(f"=== phase {phase} ===")
                t0 = time.monotonic()
                phase_funcs[phase]()
                self.log(f"=== phase {phase} done in {time.monotonic() - t0:.1f}s ===")

            self.run_analysis()
            if self.failures:
                self.exit_code = 2
        except KeyboardInterrupt:
            self._interrupted = "KeyboardInterrupt"
            self.failures.append("interrupted")
            self.exit_code = 130
        except Exception as e:  # noqa: BLE001
            self.log(f"ERROR: {e}")
            self.failures.append(str(e)[:500])
            self.exit_code = 1
        finally:
            try:
                self.cleanup()
            except Exception as e:  # noqa: BLE001
                self.log(f"cleanup error: {e}")
                self.failures.append(f"cleanup error: {e}")
                self.exit_code = max(self.exit_code, 1)
            if self.failures and self.exit_code == 0:
                self.exit_code = 2
            if self._outdir_owned:
                self.meta.update({
                    "finished": now_iso(),
                    "phases": self.phases,
                    "paths": self.paths,
                    "rounds": self.args.rounds,
                    "endpoints": self.endpoints,
                    "local_ports": self.ports,
                    "failures": self.failures,
                    "cleanup": self.cleanup_info,
                    "exit_code": self.exit_code,
                })
                try:
                    (self.outdir / "meta.json").write_text(json.dumps(self.meta, indent=2, ensure_ascii=False), encoding="utf-8")
                except OSError:
                    pass
            # Log a final concise state line without any credential material.
            self.log(f"finished exit_code={self.exit_code} failures={len(self.failures)}")
            if self._suite_log is not None:
                try:
                    self._suite_log.close()
                except OSError:
                    pass
        return self.exit_code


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
            "start": s.get("start"), "end": s.get("end"),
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


def summarize_sshping(d: dict) -> dict:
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


def render_sshping_markdown(summary: dict) -> str:
    lines = ["# sshping summary\n", "| Target | Reps | echo median ms (range) | echo p95 ms (range) | upload MB/s | download MB/s | connect ms |",
             "|---|---:|---:|---:|---:|---:|---:|"]
    for target, rows in summary.get("targets", {}).items():
        if not rows:
            lines.append(f"| {target} | 0 | – | – | – | – | – |")
            continue
        med = sorted(r["echo_median_ms"] for r in rows)
        p95 = sorted(r["echo_p95_ms"] for r in rows)
        up = sorted(r["upload_mb_s"] for r in rows)
        down = sorted(r["download_mb_s"] for r in rows)
        conn = sorted(r["connect_ms"] for r in rows)
        def med_of(xs):
            return xs[len(xs) // 2] if len(xs) % 2 else (xs[len(xs) // 2 - 1] + xs[len(xs) // 2]) / 2
        lines.append(
            f"| {target} | {len(rows)} | {med_of(med):.2f} ({min(med):.2f}–{max(med):.2f}) | "
            f"{med_of(p95):.2f} ({min(p95):.2f}–{max(p95):.2f}) | {med_of(up):.1f} | {med_of(down):.1f} | {med_of(conn):.0f} |"
        )
    if summary.get("failures"):
        lines.append("\nFailures: " + json.dumps(summary["failures"], ensure_ascii=False))
    return "\n".join(lines) + "\n"


def build_parser() -> argparse.ArgumentParser:
    ap = argparse.ArgumentParser(description="Orchestrated tunnel/forward benchmark runner (new, non-destructive).")
    ap.add_argument("--jms-bin", default="", help="local jms CLI binary; required when jms path is selected")
    ap.add_argument("--serve-command", default="", help="pre-uploaded Linux helper path on the asset (never modified)")
    ap.add_argument("--helper-bin", default="", help="local Linux amd64 helper binary; uploaded to this run's remote temp dir")
    ap.add_argument("--server", default="", help="jms config alias (default: config default alias)")
    ap.add_argument("--asset", default="", help="jms asset name; required when the jms path is selected")
    ap.add_argument("--target", default="", help="explicit jms target override (asset[@server])")
    ap.add_argument("--config", default="", help="jms config path for read-only credential resolution")
    ap.add_argument("--ssh-host", default="", help="asset SSH host for direct OpenSSH and remote setup; required")
    ap.add_argument("--ssh-port", type=int, default=22, help="asset SSH port")
    ap.add_argument("--ssh-user", default="", help="asset SSH/account user; required")
    ap.add_argument("--identity-file", default="", help="SSH key for direct asset access/nested sshping; required")
    ap.add_argument("--koko-host", default="", help="KoKo host (default --ssh-host)")
    ap.add_argument("--koko-port", type=int, default=2222, help="KoKo SSH port")
    ap.add_argument("--koko-user", default="", help="full KoKo direct-login username; default <jms-user>@<ssh-user>@<koko-host>")
    ap.add_argument("--koko-asset-address", default="", help="asset address embedded in the default KoKo username")
    ap.add_argument("--koko-settle-seconds", type=float, default=2.5, help="wait after KoKo NO-PTY session auth before forwarding")
    ap.add_argument("--raw-host", default="", help="host for raw path and remote server checks (default --ssh-host)")
    ap.add_argument("--bench-port", type=int, default=5202, help="asset-side benchserver port")
    ap.add_argument("--iperf-port", type=int, default=5201, help="asset-side iperf3 server port")
    ap.add_argument("--stdin-window", default="1MiB", help="jms tunnel --stdin-window value")
    ap.add_argument("--phases", default=",".join(DEFAULT_PHASES), help="comma list: connect,latency,iperf,parallel,load,sshping or all")
    ap.add_argument("--paths", default=",".join(ALL_PATHS), help="comma list: raw,direct,koko,jms")
    ap.add_argument("--rounds", type=int, default=3, help="rounds for connect/latency/iperf/load")
    ap.add_argument("--parallel-rounds", type=int, default=1, help="rounds for 4-stream iperf (default 1)")
    ap.add_argument("--load-rounds", type=int, default=3, help="rounds for load latency probes")
    ap.add_argument("--sshping-reps", type=int, default=3, help="repetitions per sshping target")
    ap.add_argument("--iperf-seconds", type=int, default=10, help="seconds per single-stream iperf3 run")
    ap.add_argument("--parallel-seconds", type=int, default=10, help="seconds per 4-stream iperf3 run")
    ap.add_argument("--keep-going", action="store_true", help="record failed measurements and continue where possible")
    ap.add_argument("--outdir", default="", help="result directory (must be fresh); default results/run-<timestamp>")
    ap.add_argument("--benchclient", default="", help="local benchclient binary")
    ap.add_argument("--benchserver-bin", default="", help="Linux amd64 benchserver binary to upload")
    ap.add_argument("--iperf3-bin", default="", help="local iperf3 binary")
    ap.add_argument("--iperf3-linux-bin", default="", help="Linux amd64 iperf3 binary to upload")
    ap.add_argument("--sshping-bin", default="", help="local sshping binary")
    ap.add_argument("--no-build", action="store_true", help="do not auto-build missing bench tools/helpers")
    return ap


def main(argv=None) -> int:
    ap = build_parser()
    args = ap.parse_args(argv)
    args.argv = list(sys.argv)
    if args.no_build:
        # Kept for interface compatibility; prepare() still checks tools exist.
        pass
    phases = []
    for raw in [p.strip() for p in args.phases.split(",") if p.strip()]:
        if raw == "all":
            for p in ["connect", "latency", "iperf", "parallel", "load"]:
                if p not in phases:
                    phases.append(p)
        else:
            if raw not in ALL_PHASES:
                ap.error(f"unknown phase: {raw}")
            if raw not in phases:
                phases.append(raw)
    if not phases:
        ap.error("at least one phase is required")
    paths = [p.strip() for p in args.paths.split(",") if p.strip()]
    unknown = [p for p in paths if p not in ALL_PATHS]
    if unknown:
        ap.error(f"unknown paths: {unknown}")
    if not paths:
        ap.error("at least one path is required")
    if not args.ssh_host:
        ap.error("--ssh-host is required")
    if not args.ssh_user:
        ap.error("--ssh-user is required")
    if not args.identity_file:
        ap.error("--identity-file is required")
    if "jms" in paths and not args.target and not args.asset:
        ap.error("--asset or --target is required when the jms path is selected")
    if args.rounds < 1 or args.iperf_seconds < 1 or args.parallel_seconds < 1 or args.load_rounds < 1 or args.sshping_reps < 1:
        ap.error("rounds/durations/reps must be positive")
    if args.outdir:
        outdir = args.outdir
    else:
        outdir = str(ROOT / "results" / ("run-" + datetime.now().strftime("%Y%m%d-%H%M%S")))
    args.outdir = outdir
    if args.raw_host == "":
        args.raw_host = args.ssh_host
    if args.koko_host == "":
        args.koko_host = args.ssh_host
    runner = BenchRunner(args)
    runner.paths = paths
    runner.phases = phases
    # Signal-safe cleanup: KeyboardInterrupt is caught in run(); SIGTERM raises SystemExit.
    def _sigterm(signum, frame):  # noqa: ARG001
        raise KeyboardInterrupt
    old_term = signal.signal(signal.SIGTERM, _sigterm)
    try:
        rc = runner.run()
    finally:
        signal.signal(signal.SIGTERM, old_term)
    return rc


if __name__ == "__main__":
    sys.exit(main())

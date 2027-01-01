#!/usr/bin/env python3
"""SSH_ASKPASS client for the benchmark's memory-only credential agent.

OpenSSH passes the prompt as argv[1]. The response (password or TOTP) is read
from the owner-only Unix socket named by JMS_BENCH_ASKPASS_SOCK and written to
stdout. Neither the response nor any credential ever appears in argv, the
environment, logs, or on disk.
"""
import os
import socket
import sys


def main() -> int:
    sock_path = os.environ.get("JMS_BENCH_ASKPASS_SOCK")
    if not sock_path:
        return 1
    prompt = sys.argv[1] if len(sys.argv) > 1 else ""
    try:
        with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as s:
            s.settimeout(10)
            s.connect(sock_path)
            s.sendall(prompt.encode("utf-8", "replace") + b"\n")
            data = b""
            while not data.endswith(b"\n"):
                chunk = s.recv(4096)
                if not chunk:
                    break
                data += chunk
        if not data.endswith(b"\n"):
            return 1
        sys.stdout.write(data.decode("utf-8"))
        sys.stdout.flush()
        return 0
    except OSError:
        return 1


if __name__ == "__main__":
    raise SystemExit(main())

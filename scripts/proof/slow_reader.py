#!/usr/bin/env python3
"""A client of a terminal session that reads slowly when the program ends.

Usage: slow_reader.py <sandbox> rate <bytes> <bytes a second>
       slow_reader.py <sandbox> pause <bytes> <seconds>

The program of the session prints NEAR-END, waits 2 seconds, prints <bytes>
of numbered lines, then LAST-LINE, and exits with 5. The client reads all
up to NEAR-END. Then, with "rate", it reads no faster than the rate; with
"pause", it reads nothing for the seconds, then all. Its socket has a small
receive buffer, so that the program ends while its last lines still wait
on the way.

Env URL and KEY, as for shell.sh; for an https URL, SSL_CERT_FILE where the
authority is not one of the system. It prints one line:
  lines=<got>/<want> lost=<n> last_line=<yes|no> exit=<code> cut=<text>
Decision 45: what the program wrote before it ended reaches a reader of any
speed, on each engine.
"""
import json
import os
import re
import socket
import ssl
import struct
import sys
import time
import urllib.parse

DATA, EXIT, CUT = 0, 2, 5
LINE = 80


def program(size):
    """The shell line of the program: awk is in each image of the proof."""
    return ("printf 'NEAR-END\\n'; sleep 2; "
            "awk 'BEGIN { for (i = 0; i < %d; i++) printf \"%%08d %%s\\n\", i, \"%s\"; print \"LAST-LINE\" }'; exit 5"
            % (size // LINE, "x" * 70))


def connect(url, key, sandbox, body):
    """Open the session over HTTP, or over TLS for https: a control service
    takes TLS. The authority is the one of SSL_CERT_FILE, as for the other
    clients of the proof."""
    u = urllib.parse.urlparse(url)
    s = socket.socket()
    s.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 16384)
    s.connect((u.hostname, u.port or (443 if u.scheme == "https" else 80)))
    if u.scheme == "https":
        ctx = ssl.create_default_context()
        ctx.minimum_version = ssl.TLSVersion.TLSv1_2
        s = ctx.wrap_socket(s, server_hostname=u.hostname)
    s.sendall((
        "POST /v1/sandboxes/%s/shell HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\n"
        "Connection: Upgrade\r\nUpgrade: boxfork-shell\r\nContent-Type: application/json\r\n"
        "Content-Length: %d\r\n\r\n" % (sandbox, u.hostname, key, len(body))).encode() + body)
    f = s.makefile("rb", buffering=0)
    head = b""
    while not head.endswith(b"\r\n\r\n"):
        c = f.read(1)
        if not c:
            raise SystemExit("the daemon closed the connection: %r" % head)
        head += c
    if b" 101 " not in head.split(b"\r\n")[0]:
        raise SystemExit("the daemon did not upgrade: %r" % head)
    return s, f


def read_exact(f, n):
    b = b""
    while len(b) < n:
        c = f.read(n - len(b))
        if not c:
            raise EOFError
        b += c
    return b


def main(argv):
    if len(argv) != 4 or argv[1] not in ("rate", "pause"):
        sys.stderr.write(__doc__)
        return 2
    sandbox, mode, size, arg = argv[0], argv[1], int(argv[2]), float(argv[3])
    body = json.dumps({"argv": ["sh", "-c", program(size)], "tty": True, "cols": 200, "rows": 50}).encode()
    s, f = connect(os.environ["URL"], os.environ["KEY"], sandbox, body)
    data = bytearray()
    near = paused = False
    code, cut = None, ""
    while True:
        try:
            head = read_exact(f, 5)
            payload = read_exact(f, struct.unpack(">I", head[1:])[0])
        except EOFError:
            break
        if head[0] == DATA:
            data += payload
            if not near and b"NEAR-END" in data:
                near = True
            elif near and mode == "pause" and not paused:
                paused = True
                time.sleep(arg)
            elif near and mode == "rate":
                time.sleep(len(payload) / arg)
        elif head[0] == EXIT:
            code = struct.unpack(">i", payload)[0]
        elif head[0] == CUT:
            cut = payload.decode("utf-8", "replace")
    s.close()
    text = data.decode("utf-8", "replace").replace("\r\n", "\n")
    got = {int(m) for m in re.findall(r"^(\d{8}) x", text, re.M)}
    want = size // LINE
    print("lines=%d/%d lost=%d last_line=%s exit=%s cut=%s" % (
        len(got), want, want - len(got & set(range(want))), "yes" if "LAST-LINE" in text else "no",
        code, cut.replace("\n", " ") or "none"))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))

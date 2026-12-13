"""Run after make build. Uses a fresh store and does not start a proxy."""
import fcntl
import json
import os
from pathlib import Path
import pty
import select
import struct
import subprocess
import tempfile
import termios
import time


def smoke(root):
    binary = Path(__file__).resolve().parents[1] / "bin" / "ratbox"
    master, slave = pty.openpty()
    fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 12, 72, 0, 0))
    fifo = root / "keys"
    os.mkfifo(fifo, 0o600)
    env = dict(os.environ, XDG_DATA_HOME=str(root), HOME=str(root),
               RATBOX_TEST_INPUT=str(fifo), TERM="xterm-256color")
    keys = os.open(fifo, os.O_RDWR | os.O_NONBLOCK)
    child = subprocess.Popen([binary], stdin=slave, stdout=slave, stderr=slave,
                             env=env, cwd=root)
    os.close(slave)
    output = bytearray()

    def expect(text, key=b""):
        start = len(output)
        if key:
            os.write(keys, key)
        until = time.monotonic() + 5
        while time.monotonic() < until:
            if select.select([master], [], [], 0.1)[0]:
                output.extend(os.read(master, 16384))
                if text in output[start:]:
                    return
        raise AssertionError(f"missing terminal output {text!r}")

    try:
        expect(b"No nodes yet")
        expect(b"Keyboard help", b"?")
        expect(b"leave config", b"G")
        expect(b"No nodes yet", b"?")
        expect(b"No subscriptions", b"2")
        expect(b"Add subscription", b"a")
        expect(b"****", b"https://example.test/fixture-token")
        expect(b"cancelled", b"\x1b")
        assert b"fixture-token" not in output
        os.write(keys, b"q")
        assert child.wait(timeout=5) == 0
        data = json.loads((root / "ratbox" / "store.json").read_text())
        assert not data.get("subs") and not data.get("nodes")
    finally:
        if child.poll() is None:
            child.terminate()
            child.wait(timeout=5)
        os.close(keys)
        os.close(master)


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as tmp:
        smoke(Path(tmp))
    print("Terminal smoke test passed")

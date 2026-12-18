#!/usr/bin/env python3
"""A stand-in for `jac daemon`, to drive the Omarchy plugin without the real one.

Serves docs/PROTOCOL.md (v1) on a unix socket and loops through a scripted
session: listening (with microphone levels at 20 Hz), transcribing, thinking,
acting, a reply, idle. `ask`, `stop` and `wake` commands are honoured.

    python3 fake-daemon.py                       # socket in a temp dir, path printed
    JAC_SOCKET=/tmp/jac-fake.sock python3 fake-daemon.py
    JAC_SOCKET=/tmp/jac-fake.sock quickshell ... # start the shell with the same variable

Flags: --state idle|listening|transcribing|thinking|acting|error   hold one state
       --no-loop                                                   stay idle until `ask`
"""
import argparse, json, math, os, socket, socketserver, sys, tempfile, threading, time

parser = argparse.ArgumentParser()
parser.add_argument("--socket", default=os.environ.get("JAC_SOCKET", ""))
parser.add_argument("--state", default="", help="hold this state instead of looping")
parser.add_argument("--no-loop", action="store_true")
args = parser.parse_args()

path = args.socket
if not path:
    path = os.path.join(tempfile.mkdtemp(prefix="jac-fake-"), "control.sock")
if os.path.exists(path):
    os.unlink(path)
os.makedirs(os.path.dirname(path), exist_ok=True)

lock = threading.Lock()
subscribers = []
status = {"state": "idle", "wake": True, "ready": True, "model": "anthropic/claude-haiku-5.5",
          "transcript": "", "reply": "", "error": "", "step": 0, "since": int(time.time() * 1000)}
interrupt = threading.Event()
pending_ask = []


def broadcast(event):
    line = (json.dumps(event) + "\n").encode()
    with lock:
        for conn in list(subscribers):
            try:
                conn.sendall(line)
            except OSError:
                subscribers.remove(conn)


def set_state(state, **extra):
    status.update(state=state, since=int(time.time() * 1000), **extra)
    broadcast({"type": "status", "status": dict(status)})


class Handler(socketserver.StreamRequestHandler):
    def handle(self):
        for raw in self.rfile:
            try:
                req = json.loads(raw)
            except ValueError:
                self.reply({"ok": False, "error": "bad json"})
                continue
            cmd = req.get("cmd")
            if cmd == "subscribe":
                self.reply({"ok": True})
                with lock:
                    subscribers.append(self.request)
                self.request.sendall((json.dumps({"type": "status", "status": dict(status)}) + "\n").encode())
                try:  # hold the connection until the client leaves
                    while self.request.recv(4096):
                        pass
                except OSError:
                    pass
                with lock:
                    if self.request in subscribers:
                        subscribers.remove(self.request)
                return
            if cmd == "ping":
                self.reply({"ok": True, "version": "0.0.0-fake"})
            elif cmd == "status":
                self.reply({"ok": True, "status": dict(status)})
            elif cmd == "ask":
                pending_ask.append(str(req.get("text", "")))
                interrupt.set()
                self.reply({"ok": True})
            elif cmd == "stop":
                interrupt.set()
                self.reply({"ok": True})
            elif cmd == "wake":
                status["wake"] = bool(req["enabled"]) if "enabled" in req else not status["wake"]
                broadcast({"type": "status", "status": dict(status)})
                self.reply({"ok": True, "wake": status["wake"]})
            elif cmd in ("ptt_start", "ptt_stop", "config_reload"):
                self.reply({"ok": True})
            else:
                self.reply({"ok": False, "error": "unknown cmd"})
            return

    def reply(self, obj):
        self.wfile.write((json.dumps(obj) + "\n").encode())


class Server(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
    daemon_threads = True


def nap(seconds):
    """Sleep, returning True if a stop/ask cut it short."""
    if interrupt.wait(seconds):
        interrupt.clear()
        return True
    return False


def session(text):
    set_state("listening")
    t0 = time.time()
    while time.time() - t0 < 3.0:
        level = max(0.0, min(1.0, 0.45 + 0.4 * math.sin((time.time() - t0) * 7) + 0.15 * math.sin((time.time() - t0) * 19)))
        broadcast({"type": "level", "value": round(level, 3)})
        if nap(0.05):
            return set_state("idle")
    set_state("transcribing")
    if nap(1.0):
        return set_state("idle")
    broadcast({"type": "transcript", "text": text, "final": True})
    set_state("thinking", transcript=text, step=1)
    if nap(1.5):
        return set_state("idle")
    set_state("acting", step=2)
    for op, summary in (("key", "super+space"), ("type", "youtube"), ("key", "Return")):
        broadcast({"type": "action", "op": op, "summary": summary})
        if nap(0.8):
            return set_state("idle")
    reply = "Opened YouTube and searched for it."
    status["reply"] = reply
    broadcast({"type": "reply", "text": reply})
    set_state("idle", reply=reply, step=0)


def main_loop():
    if args.state:
        set_state(args.state, error="fake error" if args.state == "error" else "")
        if args.state == "listening":
            while True:
                broadcast({"type": "level", "value": round(0.5 + 0.4 * math.sin(time.time() * 6), 3)})
                time.sleep(0.05)
        while True:
            time.sleep(3600)
    while True:
        if pending_ask:
            text = pending_ask.pop(0)
            interrupt.clear()
            session(text)
            continue
        if args.no_loop:
            interrupt.wait(1)
            continue
        if nap(4.0):
            continue
        session("open youtube")
        if nap(3.0):
            continue
        set_state("error", error="OpenRouter request failed")
        broadcast({"type": "error", "message": "OpenRouter request failed"})
        if nap(3.0):
            pass
        set_state("idle", error="")


server = Server(path, Handler)
os.chmod(path, 0o600)
print("JAC_SOCKET=" + path, flush=True)
threading.Thread(target=server.serve_forever, daemon=True).start()
try:
    main_loop()
except KeyboardInterrupt:
    pass
finally:
    server.shutdown()
    if os.path.exists(path):
        os.unlink(path)

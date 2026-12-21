#!/usr/bin/env python3
"""A stand-in for `omadive daemon`, to drive the Omarchy plugin without the real one.

Serves docs/PROTOCOL.md (v1) on a unix socket and loops through a scripted
session: listening (with microphone levels at 20 Hz), transcribing, thinking,
acting (with `cursor` events and click actions that carry x,y), a reply, idle,
then an error. Before each task, always-on "hearing" is shown. `ask`, `stop`,
`wake`, `always_on` and `live` commands are honoured.

    python3 fake-daemon.py                       # socket in a temp dir, path printed
    python3 fake-daemon.py --provider gemini --no-loop  # test the Always live toggle
    OMADIVE_SOCKET=/tmp/omadive-fake.sock python3 fake-daemon.py
    OMADIVE_SOCKET=/tmp/omadive-fake.sock quickshell ... # start the shell with the same variable

Flags: --state idle|listening|transcribing|thinking|acting|error   hold one state
       --no-loop                                                   stay idle until `ask`
       --hearing                                                   hold always-on hearing
       --screen WxH[+X+Y]                                          layout the cursor events roam over (default 2560x1440+0+0)
       --character pill|raindrop|octagon|dots  --palette aurora|iris|...  --pill-position bottom-center|...  --no-pill
"""
import argparse, json, math, os, re, socket, socketserver, sys, tempfile, threading, time

parser = argparse.ArgumentParser()
parser.add_argument("--socket", default=os.environ.get("OMADIVE_SOCKET", ""))
parser.add_argument("--state", default="", help="hold this state instead of looping")
parser.add_argument("--no-loop", action="store_true")
parser.add_argument("--provider", default="openrouter", choices=("openrouter", "gemini", "openai"))
parser.add_argument("--no-wake-model", action="store_true", help="reject wake word activation")
parser.add_argument("--screen", default="2560x1440+0+0")
parser.add_argument("--character", default="pill")
parser.add_argument("--palette", default="aurora")
parser.add_argument("--pill-position", default="bottom-center")
parser.add_argument("--hearing", action="store_true", help="hold always-on hearing while idle")
parser.add_argument("--no-pill", action="store_true")
args = parser.parse_args()

path = args.socket
if not path:
    path = os.path.join(tempfile.mkdtemp(prefix="omadive-fake-"), "control.sock")
if os.path.exists(path):
    os.unlink(path)
os.makedirs(os.path.dirname(path), exist_ok=True)

lock = threading.Lock()
subscribers = []
models = {"openrouter": "anthropic/claude-haiku-5.5", "gemini": "gemini-4-live", "openai": "gpt-realtime"}
status = {"state": "idle", "wake": not args.no_wake_model, "ready": True, "model": models[args.provider],
          "provider": args.provider, "always_live": False, "stream_connected": False, "stream_fps": 0,
          "transcript": "", "reply": "", "error": "", "step": 0, "since": int(time.time() * 1000),
          "always_on": args.provider == "openrouter", "hearing": False,
          "pill": {"enabled": not args.no_pill, "character": args.character, "palette": args.palette, "position": args.pill_position}}

m = re.match(r"(\d+)x(\d+)(?:\+(-?\d+)\+(-?\d+))?$", args.screen)
if not m:
    sys.exit("--screen wants WxH or WxH+X+Y")
SW, SH, SX, SY = int(m[1]), int(m[2]), int(m[3] or 0), int(m[4] or 0)


def pt(fx, fy):
    """A point at fractions of the screen, in global layout coordinates."""
    return round(SX + SW * fx), round(SY + SH * fy)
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
    if args.provider != "openrouter":
        connected = status["always_live"] or state not in ("idle", "error")
        status.update(stream_connected=connected, stream_fps=4.5 if connected else 0)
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
                if args.provider != "openrouter":
                    set_state("idle", always_live=False)
                interrupt.set()
                self.reply({"ok": True})
            elif cmd == "live" and args.provider != "openrouter":
                enabled = bool(req.get("enabled", not status["always_live"]))
                set_state("idle", always_live=enabled)
                self.reply({"ok": True, "wake": enabled})
            elif cmd == "wake":
                enabled = bool(req.get("enabled", not status["wake"]))
                if enabled and args.no_wake_model:
                    self.reply({"ok": False, "error": "install the optional wake model with omadive setup"})
                    return
                status["wake"] = enabled
                broadcast({"type": "status", "status": dict(status)})
                self.reply({"ok": True, "wake": status["wake"]})
            elif cmd == "always_on":
                status["always_on"] = bool(req["enabled"]) if "enabled" in req else not status["always_on"]
                if not status["always_on"]:
                    status["hearing"] = False
                broadcast({"type": "status", "status": dict(status)})
                self.reply({"ok": True, "wake": status["always_on"]})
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


def hearing_blip():
    """Always-on: someone starts talking, not yet judged a command."""
    if not status["always_on"]:
        return False
    status["hearing"] = True
    broadcast({"type": "status", "status": dict(status)})
    cut = nap(2.0)
    status["hearing"] = False
    broadcast({"type": "status", "status": dict(status)})
    return cut


def glide(fx, fy, ms):
    x, y = pt(fx, fy)
    broadcast({"type": "cursor", "x": x, "y": y, "ms": ms})
    return nap(ms / 1000 + 0.15)


def act(op, summary, fx=None, fy=None):
    event = {"type": "action", "op": op, "summary": summary}
    if fx is not None:
        event["x"], event["y"] = pt(fx, fy)
    broadcast(event)
    return nap(0.7)


def session(text):
    if hearing_blip():
        return set_state("idle")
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
    steps = (
        lambda: act("key", "super+space"),
        lambda: glide(0.5, 0.85, 500),
        lambda: glide(0.2, 0.3, 700),
        lambda: act("click", "click Search", 0.2, 0.3),
        lambda: act("type", "youtube"),
        lambda: glide(0.82, 0.22, 600),
        lambda: act("double_click", "double click Result", 0.82, 0.22),
        lambda: glide(0.6, 0.6, 450),
        lambda: act("right_click", "right click Video", 0.6, 0.6),
        lambda: glide(0.05, 0.9, 900),
        lambda: act("key", "Return"),
    )
    for step in steps:
        if step():
            return set_state("idle")
    reply = "Opened YouTube and searched for it."
    status["reply"] = reply
    broadcast({"type": "reply", "text": reply})
    set_state("idle", reply=reply, step=0)


def main_loop():
    if args.hearing:
        status["hearing"] = True
    if args.state or args.hearing:
        held = args.state or "idle"
        set_state(held, error="fake error" if held == "error" else "")
        if held == "listening":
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
            nap(1)
            continue
        if nap(4.0):
            continue
        session("open youtube")
        if nap(3.0):
            continue
        set_state("error", error="Provider request failed")
        broadcast({"type": "error", "message": "Provider request failed"})
        if nap(3.0):
            pass
        set_state("idle", error="")


server = Server(path, Handler)
os.chmod(path, 0o600)
print("OMADIVE_SOCKET=" + path, flush=True)
threading.Thread(target=server.serve_forever, daemon=True).start()
try:
    main_loop()
except KeyboardInterrupt:
    pass
finally:
    server.shutdown()
    if os.path.exists(path):
        os.unlink(path)

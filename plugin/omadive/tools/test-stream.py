"""Exercise the bar widget and control socket offscreen without the user's daemon."""
import os
from pathlib import Path
import subprocess
import sys
import tempfile


plugin = Path(__file__).resolve().parent.parent
shell = Path(os.environ.get("OMARCHY_PATH", "/usr/share/omarchy")) / "shell"

test = """
import QtQuick
import Quickshell

ShellRoot {
  id: root
  property var widget
  property int step: -1
  Item { id: host }
  Timer {
    interval: 50
    repeat: true
    running: true
    onTriggered: {
      if (!root.widget) {
        var component = Qt.createComponent(Quickshell.env("WIDGET_URL"))
        root.widget = component.createObject(host)
        if (!root.widget) throw new Error(component.errorString())
      }
      var widget = root.widget
      var client = widget.omadive
      var provider = Quickshell.env("TEST_PROVIDER")
      if (!client.connected || client.provider !== provider) return
      var direct = provider !== "openrouter"
      if (widget.direct !== direct || widget.streamLabel.toLowerCase().indexOf(provider) < 0)
        throw new Error("missing provider label")
      if (root.step === -1 || root.step === 1) {
        if (!client.listeningEnabled || widget.liveState !== "listening") return
        if (client.streamConnected !== direct || client.streamFPS !== (direct ? 4.5 : 0))
          throw new Error("unexpected initial stream state")
        if (direct && widget.streamLabel.indexOf("FPS") < 0) throw new Error("missing send rate")
        if (root.step === -1) client.setLive(false)
        else client.stop()
      } else if (root.step === 0 || root.step === 2) {
        if (client.listeningEnabled || client.streamConnected || client.streamFPS !== 0) return
        if (widget.liveState !== "paused") throw new Error("missing paused state")
        if (root.step === 0) client.setLive(true)
        else client.send({ cmd: "unsupported" })
      } else if (root.step === 3) {
        if (!widget.popupError) return
        client.applyStatus({provider: provider, state: "idle", ready: true, error: ""})
        if (widget.popupError.indexOf("unknown cmd") < 0)
          throw new Error("missing rejected command explanation")
        client.ask("typed test")
      } else {
        if (client.transcript !== "typed test" || client.state !== "thinking") return
        if (client.listeningEnabled || client.streamConnected !== direct)
          throw new Error("typed command changed listening mode")
        if (widget.popupError) throw new Error("stale command rejection")
        client.applyStatus({provider: "openai", ready: true, state: "idle", always_live: true})
        if (widget.liveState !== "connecting") throw new Error("lost reconnect state")
        client.applyStatus({provider: "openai", ready: true, state: "listening", always_live: true})
        if (widget.liveState !== "connecting") throw new Error("listening before connection")
        client.applyStatus({provider: "openai", ready: true, always_live: true, stream_connected: true, stream_fps: 0})
        if (widget.streamLabel.indexOf("OpenAI") < 0 || widget.streamLabel.indexOf("FPS") < 0)
          throw new Error("missing static session")
        var markup = "<img src='https://example.invalid/widget'>"
        client.applyStatus({provider: markup, state: markup})
        if (widget.direct || client.listeningEnabled || client.streamConnected || widget.providerName !== "")
          throw new Error("stale direct session")
        var button = widget.children.find(item => "tooltipText" in item)
        if (!button || button.tooltipText.indexOf("<") >= 0) throw new Error("unsafe tooltip")
        console.log("STREAM_TEST_OK")
        Qt.quit()
      }
      root.step++
    }
  }
}
"""

with tempfile.TemporaryDirectory() as tmp:
    work = Path(tmp)
    for entry in shell.iterdir():
        if entry.name != "shell.qml":
            (work / entry.name).symlink_to(entry)
    (work / "shell.qml").write_text(test)
    env = dict(os.environ, OMADIVE_SOCKET=str(work / "fake.sock"),
               WIDGET_URL=(plugin / "BarWidget.qml").as_uri(),
               QT_QPA_PLATFORM="offscreen", QT_QUICK_BACKEND="software",
               QT_QPA_PLATFORMTHEME="", QT_STYLE_OVERRIDE="", XDG_RUNTIME_DIR=tmp)
    for provider in ("openai", "gemini", "openrouter"):
        env["TEST_PROVIDER"] = provider
        with subprocess.Popen([sys.executable, plugin / "tools/fake-daemon.py",
                               "--provider", provider, "--no-loop"], env=env) as daemon:
            try:
                result = subprocess.run(["timeout", "10", "quickshell", "-p", work, "--no-color"],
                                        env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
                if result.returncode != 0 or "STREAM_TEST_OK" not in result.stdout:
                    sys.exit(result.stdout or "widget did not load")
                print(provider, "listening controls passed")
            finally:
                daemon.terminate()

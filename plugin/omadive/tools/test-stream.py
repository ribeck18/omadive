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
      if (!client.connected || client.provider !== "gemini") return
      if (!widget.direct || widget.streamLabel.indexOf("Gemini") < 0)
        throw new Error("missing direct provider label")
      if (root.step === -1) {
        client.setWake(true)
      } else if (root.step === 0 || root.step === 2) {
        if (client.streamConnected || client.alwaysLive || client.streamFPS !== 0) return
        if (root.step === 0) {
          if (!widget.popupError) return
          client.applyStatus({provider: "gemini", state: "idle", error: ""})
          if (client.wake || widget.popupError.indexOf("omadive setup") < 0)
            throw new Error("missing rejected wake explanation")
        }
        client.setLive(true)
      } else if (root.step === 1 || root.step === 3) {
        if (!client.streamConnected || !client.alwaysLive || client.streamFPS !== 4.5) return
        if (widget.popupError) throw new Error("stale command rejection")
        if (widget.streamLabel.indexOf("FPS") < 0) throw new Error("missing send rate")
        if (root.step === 1) client.setLive(false)
        else client.stop()
      } else {
        if (client.streamConnected || client.alwaysLive || client.streamFPS !== 0) return
        client.applyStatus({provider: "openai", stream_connected: true, stream_fps: 0})
        if (widget.streamLabel.indexOf("OpenAI") < 0 || widget.streamLabel.indexOf("FPS") < 0)
          throw new Error("missing static session")
        var markup = "<img src='https://example.invalid/widget'>"
        client.applyStatus({provider: markup, state: markup})
        if (widget.direct || client.streamConnected || widget.providerName !== "")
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
    with subprocess.Popen([sys.executable, plugin / "tools/fake-daemon.py",
                           "--provider", "gemini", "--no-loop", "--no-wake-model"], env=env) as daemon:
        try:
            result = subprocess.run(["timeout", "10", "quickshell", "-p", work, "--no-color"],
                                    env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
            if result.returncode != 0 or "STREAM_TEST_OK" not in result.stdout:
                sys.exit(result.stdout or "widget did not load")
            print("Direct stream controls passed")
        finally:
            daemon.terminate()

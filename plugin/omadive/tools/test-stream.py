"""Exercise the bar widget, floating pill, and control socket offscreen without the user's daemon."""
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile


plugin = Path(__file__).resolve().parent.parent
shell = Path(os.environ.get("OMARCHY_PATH", "/usr/share/omarchy")) / "shell"

test = """
import QtQuick
import Quickshell
import qs.Commons as Commons

ShellRoot {
  id: root
  property var widget
  property int step: -1
  Item { id: host }
  Commons.Translations { id: catalog; directory: Quickshell.env("CATALOG_URL") }

  function displayed(item) {
    let values = "text" in item ? [item.text] : []
    for (const child of item.children) values = values.concat(displayed(child))
    return values
  }

  function checkUsage(client) {
    const component = Qt.createComponent(Quickshell.env("USAGE_URL"))
    if (component.status !== Component.Ready) throw new Error(component.errorString())
    const u = client.usage
    if (!u) throw new Error("missing usage")
    const markup = "<img src='https://example.invalid/usage'>"
    const view = component.createObject(host, {width: 280, catalog: catalog, usage: u})
    const cases = [
      [{}, "$0.48|Est. per active min|$2.91|Session|$1.86 canceled · 51% cached|Low effort · Fast"],
      [{active_seconds: 0, session_usd: 0, canceled_usd: 0.003, input_tokens: 0, effort: "none", tier: "default"},
       "—|Est. per active min|$0.00|Session|<$0.01 canceled · — cached|No reasoning · Standard"],
      [{incomplete: true, canceled_usd: 0}, "$0.48+|Partial est. per active min|$2.91+|Session|— canceled · 51% cached|Low effort · Fast"],
      [{missing: 2, session_usd: 0}, "$0.48+|Partial est. per active min|—|Session|$1.86+ canceled · 51% cached|Low effort · Fast"],
      [{session_usd: markup, active_per_min: -1, canceled_usd: null, cached_tokens: markup, effort: markup, tier: markup},
       "—|Est. per active min|—|Session|— canceled · — cached|"],
    ]
    for (const [change, want] of cases) {
      view.usage = Object.assign({}, u, change)
      const got = displayed(view).join("|")
      if (got !== want) throw new Error("usage shows " + got + ", want " + want)
    }
    view.usage = null
    if (/undefined|NaN/.test(displayed(view).join("|"))) throw new Error("unmarked unknown usage")
    view.destroy()
    for (const s of [{provider: "openai"}, {provider: "openai", usage: markup}, {provider: "openrouter", usage: u}]) {
      client.applyStatus({provider: "openai", usage: u})
      client.applyStatus(s)
      if (client.usage !== null) throw new Error("stale usage")
    }
  }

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
      if (root.step === 6) {
        if (client.connected) return
        if (client.usage !== null || client.stt !== "") throw new Error("state survived a disconnect")
        console.log("STREAM_TEST_OK")
        Qt.quit()
        return
      }
      if (!client.connected || client.provider !== provider) return
      var isOpenAI = provider === "openai"
      var direct = true
      var button = widget.children.find(item => "tooltipText" in item)
      var dot = widget.children.find(item => item.z === 0 && "radius" in item)
      if (!button) throw new Error("missing bar button")
      if (widget.direct !== direct || widget.streamLabel.toLowerCase().indexOf(provider) < 0)
        throw new Error("missing provider label")
      if (root.step === -1 || root.step === 1) {
        if (!client.listeningEnabled || widget.liveState !== "listening") return
        if (widget.glyph !== "\\u{F036C}") throw new Error("unexpected listening glyph")
        if (client.streamConnected !== direct || client.streamFPS !== 4.5)
          throw new Error("unexpected initial stream state")
        if (widget.streamLabel.indexOf("FPS") < 0) throw new Error("missing send rate")
        if (!isOpenAI && (client.stt !== "inworld" || widget.sttName !== "Inworld"
            || widget.streamLabel.indexOf("Inworld") < 0
            || widget.listenDescription.indexOf("OpenRouter") < 0))
          throw new Error("unexpected openrouter inworld status: " + widget.streamLabel + " / " + widget.listenDescription)
        if (!isOpenAI && client.usage !== null) throw new Error("unexpected usage for openrouter")
        if (dot && dot.visible !== direct) throw new Error("unexpected stream dot visibility")
        if (root.step === -1) client.setLive(false)
        else client.stop()
      } else if (root.step === 0 || root.step === 2) {
        if (client.listeningEnabled || client.streamConnected || client.streamFPS !== 0) return
        if (widget.liveState !== "paused") throw new Error("missing paused state")
        if (widget.glyph !== "\\u{F036D}") throw new Error("muted idle lost microphone_off glyph")
        if (!Qt.colorEqual(widget.glyphColor, widget.dimColor)) throw new Error("muted idle should be dimmed")
        if (widget.stateLabel !== "Paused") throw new Error("unexpected muted idle label: " + widget.stateLabel)
        if (dot && dot.visible) throw new Error("stream dot visible while muted idle")
        if (root.step === 0) client.setLive(true)
        else client.send({ cmd: "unsupported" })
      } else if (root.step === 3) {
        if (!widget.popupError) return
        client.applyStatus({provider: provider, state: "idle", ready: true, error: ""})
        if (widget.popupError.indexOf("unknown cmd") < 0)
          throw new Error("missing rejected command explanation")
        client.ask("typed test")
      } else if (root.step === 4) {
        if (client.transcript !== "typed test" || client.state !== "thinking") return
        if (client.listeningEnabled || client.streamConnected !== direct)
          throw new Error("typed command changed listening mode")
        if (widget.popupError) throw new Error("stale command rejection")

        // Physical pointer pause while always-live listening remains active (OpenAI and OpenRouter).
        client.applyStatus({provider: "openai", ready: true, state: "paused", always_live: true, stream_connected: true, stream_fps: 2.5})
        if (widget.liveState !== "pointer_paused_live")
          throw new Error("wrong live pointer-pause state: " + widget.liveState)
        if (widget.glyph !== "\\u{F037D}" || widget.glyph === "\\u{F036D}")
          throw new Error("live pointer pause must show non-muted mouse glyph")
        if (!Qt.colorEqual(widget.glyphColor, widget.accentColor))
          throw new Error("live pointer pause must stay accent-colored")
        if (widget.stateLabel !== "Mouse control · still listening")
          throw new Error("unexpected live pointer-pause label: " + widget.stateLabel)
        if (!client.listeningEnabled)
          throw new Error("live pointer pause lost listeningEnabled")
        if (button.tooltipText.indexOf("Mouse control · still listening") < 0
            || button.tooltipText.indexOf("OpenAI · Connected") < 0)
          throw new Error("unexpected live pointer-pause tooltip: " + button.tooltipText)
        if (dot && !dot.visible) throw new Error("stream dot hidden during live pointer pause")

        client.applyStatus({provider: "openrouter", stt: "inworld", ready: true, state: "paused", always_on: true, always_live: true, stream_connected: true, stream_fps: 2.5})
        if (widget.liveState !== "pointer_paused_live" || !widget.direct || widget.legacyOpenRouter
            || button.tooltipText.indexOf("Mouse control · still listening") < 0
            || button.tooltipText.indexOf("OpenRouter · Inworld · Connected") < 0)
          throw new Error("unexpected openrouter live pointer-pause state: " + widget.liveState + " / " + button.tooltipText)
        if (dot && !dot.visible) throw new Error("stream dot hidden during openrouter live pointer pause")

        // Physical pointer pause during a typed command with mic muted.
        client.applyStatus({provider: "openai", ready: true, state: "paused", always_live: false, stream_connected: true, stream_fps: 1.5})
        if (widget.liveState !== "pointer_paused")
          throw new Error("wrong muted pointer-pause state: " + widget.liveState)
        if (widget.glyph !== "\\u{F037D}" || widget.glyph === "\\u{F036D}")
          throw new Error("muted pointer pause must not show muted-idle mic glyph")
        if (!Qt.colorEqual(widget.glyphColor, widget.baseColor))
          throw new Error("muted pointer pause should use foreground color, not dimColor")
        if (widget.stateLabel !== "Mouse control")
          throw new Error("unexpected muted pointer-pause label: " + widget.stateLabel)
        if (client.listeningEnabled)
          throw new Error("muted pointer pause reported listeningEnabled")
        if (button.tooltipText.indexOf("Mouse control") < 0
            || button.tooltipText.indexOf("still listening") >= 0
            || button.tooltipText.indexOf("OpenAI · Connected") < 0)
          throw new Error("unexpected muted pointer-pause tooltip: " + button.tooltipText)
        if (dot && !dot.visible) throw new Error("stream dot hidden during typed pointer pause")

        // A disconnected direct session never claims "still listening" during pointer pause.
        client.applyStatus({provider: "openai", ready: true, state: "paused", always_live: true, stream_connected: false, stream_fps: 0})
        if (widget.liveState !== "pointer_paused" || widget.stateLabel !== "Mouse control"
            || button.tooltipText.indexOf("still listening") >= 0)
          throw new Error("disconnected direct pointer pause claimed still listening")

        client.applyStatus({provider: "openrouter", stt: "inworld", ready: true, state: "paused", always_on: true, always_live: true, stream_connected: false, stream_fps: 0})
        if (widget.liveState !== "pointer_paused" || widget.stateLabel !== "Mouse control"
            || button.tooltipText.indexOf("still listening") >= 0)
          throw new Error("disconnected openrouter pointer pause claimed still listening")

        // OpenRouter STT modes (inworld, local, deepgram) avoid misleading descriptions and sanitize unknown values.
        client.applyStatus({provider: "openrouter", stt: "inworld", ready: false, state: "idle", always_on: true, always_live: true, stream_connected: false})
        if (widget.liveState !== "connecting" || widget.sttName !== "Inworld"
            || widget.notReadyLabel !== "Not ready"
            || widget.listenDescription.indexOf("Share your microphone and screen with OpenRouter") < 0)
          throw new Error("inworld openrouter status mismatch: " + widget.notReadyLabel + " / " + widget.listenDescription)

        client.applyStatus({provider: "openrouter", stt: "local", ready: false, state: "idle", always_on: true, always_live: true, stream_connected: true, stream_fps: 0})
        if (widget.sttName !== "Local speech" || widget.notReadyLabel !== "Loading speech models"
            || widget.streamLabel.indexOf("OpenRouter · Local speech · Connected") < 0
            || widget.listenDescription.indexOf("Keep speech local") < 0)
          throw new Error("local openrouter status mismatch: " + widget.streamLabel + " / " + widget.listenDescription)

        client.applyStatus({provider: "openrouter", stt: "deepgram", ready: false, state: "idle", always_on: true, always_live: true, stream_connected: true, stream_fps: 2.0})
        if (widget.sttName !== "Deepgram" || widget.notReadyLabel !== "Not ready"
            || widget.streamLabel.indexOf("OpenRouter · Deepgram · Connected") < 0
            || widget.listenDescription.indexOf("Deepgram") < 0)
          throw new Error("deepgram openrouter status mismatch: " + widget.streamLabel + " / " + widget.listenDescription)

        client.applyStatus({provider: "openrouter", stt: "<img src='x'>", ready: true, state: "idle", always_on: true, always_live: true, stream_connected: true, stream_fps: 0})
        if (widget.sttName !== "" || widget.streamLabel.indexOf("<") >= 0 || button.tooltipText.indexOf("<") >= 0
            || widget.listenDescription.indexOf("<") >= 0)
          throw new Error("unsafe stt leaked into labels")

        // Preview hook (forceState) supports muted idle and both pointer-pause modes.
        widget.forceState = "paused"
        if (widget.glyph !== "\\u{F036D}" || widget.stateLabel !== "Paused")
          throw new Error("forceState=paused regressed")
        widget.forceState = "pointer_paused"
        if (widget.glyph !== "\\u{F037D}" || widget.stateLabel !== "Mouse control")
          throw new Error("forceState=pointer_paused failed")
        widget.forceState = "pointer_paused_live"
        if (widget.glyph !== "\\u{F037D}" || widget.stateLabel !== "Mouse control · still listening"
            || !Qt.colorEqual(widget.glyphColor, widget.accentColor))
          throw new Error("forceState=pointer_paused_live failed")
        widget.forceState = ""

        // Reconnect and static 0 FPS session states remain intact.
        client.applyStatus({provider: "openai", ready: true, state: "idle", always_live: true})
        if (widget.liveState !== "connecting") throw new Error("lost reconnect state")
        client.applyStatus({provider: "openai", ready: true, state: "listening", always_live: true})
        if (widget.liveState !== "connecting") throw new Error("listening before connection")
        client.applyStatus({provider: "openai", ready: true, state: "idle", always_live: true, stream_connected: true, stream_fps: 0})
        if (widget.liveState !== "listening" || widget.streamLabel.indexOf("OpenAI") < 0 || widget.streamLabel.indexOf("FPS") < 0)
          throw new Error("missing static session")

        // Legacy and OpenRouter muted-idle and listening states remain intact.
        client.applyStatus({provider: "", ready: true, state: "idle", always_live: false, always_on: false})
        if (widget.liveState !== "paused" || widget.glyph !== "\\u{F036D}" || widget.stateLabel !== "Paused")
          throw new Error("legacy muted idle regressed")
        client.applyStatus({provider: "openrouter", ready: true, state: "idle", always_on: false})
        if (widget.liveState !== "paused" || widget.glyph !== "\\u{F036D}" || widget.stateLabel !== "Paused")
          throw new Error("openrouter muted idle regressed")
        client.applyStatus({provider: "openrouter", ready: true, state: "idle", always_on: true})
        if (!widget.legacyOpenRouter || widget.direct || widget.liveState !== "listening"
            || widget.glyph !== "\\u{F036C}" || widget.stateLabel !== "Listening"
            || widget.streamLabel !== "OpenRouter" || (dot && dot.visible))
          throw new Error("legacy openrouter listening regressed: " + widget.liveState + " / " + widget.streamLabel)

        // Emergency stop from live pointer pause returns cleanly to muted idle.
        client.applyStatus({provider: provider, stt: isOpenAI ? "" : "inworld", ready: true, state: "paused", always_on: !isOpenAI, always_live: true, stream_connected: true, stream_fps: 2.0})
        if (widget.liveState !== "pointer_paused_live") throw new Error("failed to re-enter live pointer pause")
        client.stop()
      } else {
        if (client.state !== "idle" || client.listeningEnabled || client.streamConnected) return
        if (widget.liveState !== "paused" || widget.glyph !== "\\u{F036D}" || widget.stateLabel !== "Paused")
          throw new Error("emergency stop from pointer pause did not return to muted idle")
        if (isOpenAI) checkUsage(client)
        else {
          client.applyStatus({provider: "openrouter", usage: {session_usd: 1}})
          if (client.usage !== null) throw new Error("usage shown for " + provider)
        }
        var markup = "<img src='https://example.invalid/widget'>"
        client.applyStatus({provider: markup, stt: markup, state: markup})
        if (widget.direct || client.listeningEnabled || client.streamConnected || widget.providerName !== "" || widget.sttName !== "")
          throw new Error("stale direct session")
        if (button.tooltipText.indexOf("<") >= 0) throw new Error("unsafe tooltip")
        client.applyStatus({provider: "openai", usage: {session_usd: 1}})
        client.autoConnect = false
      }
      root.step++
    }
  }
}
"""

pill_test = """
import QtQuick
import Quickshell

ShellRoot {
  id: root
  Item { id: host }

  Timer {
    interval: 10
    repeat: false
    running: true
    onTriggered: {
      // First confirm unmodified Pill.qml only fails offscreen on PanelWindow backend.
      var rawPill = Qt.createComponent(Quickshell.env("RAW_PILL_URL"))
      if (rawPill.status === Component.Error && rawPill.errorString().indexOf("No PanelWindow backend loaded") < 0)
        throw new Error("unexpected Pill.qml compile error: " + rawPill.errorString())

      var clientComp = Qt.createComponent(Quickshell.env("CLIENT_URL"))
      if (clientComp.status !== Component.Ready) throw new Error(clientComp.errorString())
      var client = clientComp.createObject(host, { autoConnect: false })
      if (!client) throw new Error(clientComp.errorString())
      client.connected = true
      client.applyStatus({
        provider: "openai", ready: true, state: "acting",
        always_live: true, stream_connected: true, stream_fps: 4.5,
        pill: { enabled: true, character: "pill", palette: "aurora", position: "bottom-center" }
      })

      var pillComp = Qt.createComponent(Quickshell.env("PILL_CTRL_URL"))
      if (pillComp.status !== Component.Ready) throw new Error(pillComp.errorString())
      var pill = pillComp.createObject(host, { client: client })
      if (!pill) throw new Error(pillComp.errorString())

      // Enter drive mode while acting.
      client.handleLine(JSON.stringify({ type: "cursor", x: 900, y: 500, ms: 300 }))
      if (!pill.drive || !pill.working
          || Math.abs(pill._toX - 900) > 0.5 || Math.abs(pill._toY - 500) > 0.5)
        throw new Error("pill did not enter drive mode: drive=" + pill.drive + " working=" + pill.working)

      // Accelerating into a short landing must never carry the tip past
      // the button. Input may already have arrived before the next frame.
      pill.onCursor(0, 0, 0)
      pill.onCursor(500, 0, 70)
      pill.step(pill._lastFrame + 35)
      if (Math.abs(pill.orbX - 250) > 0.01) throw new Error("missing intermediate frame")
      pill.flyTo(260, 0, 20)
      client.handleLine(JSON.stringify({ type: "action", op: "click", x: 260, y: 0 }))
      for (let t = 0; t < 19; t++) {
        let prev = pill.orbX
        pill.step(pill._lastFrame + 1)
        if (pill.orbX < prev || pill.orbX > 260 || pill.rings.length)
          throw new Error("overshoot or early click feedback")
      }
      pill.step(pill._lastFrame + 1)
      if (pill.orbX !== 260 || pill.flying || pill.rings.length !== 1 || pill.rings[0].x !== 260)
        throw new Error("click feedback did not land with the tip")

      // Back-to-back cursor events must leave feedback at the click.
      pill.onCursor(270, 0, 18)
      pill.onAction("click", true, 270, 0)
      pill.onCursor(260, 0, 0)
      if (pill._clickOnArrival || pill._ringList.length !== 2 || pill._ringList[1].x !== 270)
        throw new Error("rapid redirect misplaced click feedback")

      // A reversal must immediately move toward the new target.
      pill.onCursor(900, 500, 100)
      pill.step(pill._lastFrame + 30)
      let fromX = pill.orbX
      pill.flyTo(10, 500, 36)
      pill.step(pill._lastFrame + 5)
      if (pill.orbX >= fromX) throw new Error("reversal moved away from the new target")
      pill.onAction("click", true, 10, 500)

      // Physical pointer takeover sends state "paused": must endDrive() promptly, not linger.
      client.applyStatus({
        provider: "openai", ready: true, state: "paused",
        always_live: true, stream_connected: true, stream_fps: 2.0,
        pill: { enabled: true, character: "pill", palette: "aurora", position: "bottom-center" }
      })
      if (pill.drive || pill._clickOnArrival) throw new Error("pill stayed in drive mode during pointer pause")
      if (pill.working) throw new Error("pill reported working during pointer pause")
      if (Math.abs(pill._toX - pill.homeX) > 0.5 || Math.abs(pill._toY - pill.homeY) > 0.5
          || (!pill.flying && (Math.abs(pill.orbX - pill.homeX) > 0.5 || Math.abs(pill.orbY - pill.homeY) > 0.5)))
        throw new Error("pill did not fly home promptly on pointer pause")
      if (pill.look !== "idle" || pill.happyLook)
        throw new Error("unexpected pill look during pointer pause: " + pill.look)
      if (client.driving) throw new Error("OmadiveClient.driving stayed true during pointer pause")

      // Stale cursor events while paused must be ignored so the real user pointer stays alone.
      client.handleLine(JSON.stringify({ type: "cursor", x: 700, y: 300, ms: 200 }))
      if (pill.drive) throw new Error("pill re-entered drive mode while paused")

      // Returning to muted idle from pointer pause preserves existing mute-off behavior.
      client.applyStatus({
        provider: "openai", ready: true, state: "idle",
        always_live: false, stream_connected: false, stream_fps: 0,
        pill: { enabled: true, character: "pill", palette: "aurora", position: "bottom-center" }
      })
      if (pill.drive || pill.look !== "idle" || pill.happyLook || client.listeningEnabled)
        throw new Error("muted idle after pointer pause regressed")

      // Resuming a task after pause can drive again, and normal idle still lingers without reply.
      client.applyStatus({
        provider: "openai", ready: true, state: "thinking",
        always_live: true, stream_connected: true, stream_fps: 3.0,
        pill: { enabled: true, character: "pill", palette: "aurora", position: "bottom-center" }
      })
      client.applyStatus({
        provider: "openai", ready: true, state: "acting",
        always_live: true, stream_connected: true, stream_fps: 3.0,
        pill: { enabled: true, character: "pill", palette: "aurora", position: "bottom-center" }
      })
      client.handleLine(JSON.stringify({ type: "cursor", x: 820, y: 420, ms: 250 }))
      if (!pill.drive) throw new Error("pill could not resume driving after pause")
      client.applyStatus({
        provider: "openai", ready: true, state: "idle",
        always_live: true, stream_connected: true, stream_fps: 0,
        pill: { enabled: true, character: "pill", palette: "aurora", position: "bottom-center" }
      })
      if (!pill.drive) throw new Error("normal acting->idle without reply lost linger")

      // Pointer pause during linger also cancels linger and returns home immediately.
      client.applyStatus({
        provider: "openai", ready: true, state: "paused",
        always_live: true, stream_connected: true, stream_fps: 2.0,
        pill: { enabled: true, character: "pill", palette: "aurora", position: "bottom-center" }
      })
      if (pill.drive) throw new Error("pointer pause did not cancel linger")

      // Error state still ends drive immediately.
      client.applyStatus({
        provider: "openai", ready: true, state: "acting",
        always_live: true, stream_connected: true, stream_fps: 3.0,
        pill: { enabled: true, character: "pill", palette: "aurora", position: "bottom-center" }
      })
      client.handleLine(JSON.stringify({ type: "cursor", x: 640, y: 360, ms: 200 }))
      if (!pill.drive) throw new Error("pill failed to drive before error check")
      client.applyStatus({
        provider: "openai", ready: true, state: "error", error: "test error",
        always_live: true, stream_connected: false, stream_fps: 0,
        pill: { enabled: true, character: "pill", palette: "aurora", position: "bottom-center" }
      })
      if (pill.drive) throw new Error("error did not end drive")

      // OpenRouter direct session mirrors always_on/always_live and ends drive on pointer pause.
      client.applyStatus({
        provider: "openrouter", stt: "inworld", ready: true, state: "acting",
        always_on: true, always_live: true, stream_connected: true, stream_fps: 3.0,
        pill: { enabled: true, character: "pill", palette: "aurora", position: "bottom-center" }
      })
      client.handleLine(JSON.stringify({ type: "cursor", x: 700, y: 400, ms: 200 }))
      if (!pill.drive) throw new Error("pill failed to drive for openrouter")
      client.applyStatus({
        provider: "openrouter", stt: "inworld", ready: true, state: "paused",
        always_on: true, always_live: true, stream_connected: true, stream_fps: 2.0,
        pill: { enabled: true, character: "pill", palette: "aurora", position: "bottom-center" }
      })
      if (pill.drive || !client.listeningEnabled) throw new Error("openrouter pointer pause did not end drive cleanly")

      console.log("PILL_TEST_OK")
      Qt.quit()
    }
  }
}
"""


def run_pill_test():
    pill_src = (plugin / "Pill.qml").read_text()
    marker = "  // ---- the windows ---------------------------------------------------------------\n"
    if marker not in pill_src:
        sys.exit("could not locate windows section in Pill.qml")
    headless_pill = pill_src.split(marker, 1)[0] + "}\n"

    with tempfile.TemporaryDirectory() as tmp:
        work = Path(tmp)
        for entry in shell.iterdir():
            if entry.name != "shell.qml":
                (work / entry.name).symlink_to(entry)
        pill_dir = work / "pill"
        pill_dir.mkdir()
        (pill_dir / "Looks.js").symlink_to(plugin / "Looks.js")
        ctrl_path = pill_dir / "PillController.qml"
        ctrl_path.write_text(headless_pill)
        (work / "shell.qml").write_text(pill_test)
        env = dict(os.environ,
                   RAW_PILL_URL=(plugin / "Pill.qml").as_uri(),
                   CLIENT_URL=(plugin / "OmadiveClient.qml").as_uri(),
                   PILL_CTRL_URL=ctrl_path.as_uri(),
                   QT_QPA_PLATFORM="offscreen", QT_QUICK_BACKEND="software",
                   QT_QPA_PLATFORMTHEME="", QT_STYLE_OVERRIDE="", XDG_RUNTIME_DIR=tmp)
        result = subprocess.run(["timeout", "10", "quickshell", "-p", work, "--no-color"],
                                env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        if result.returncode != 0 or "PILL_TEST_OK" not in result.stdout:
            sys.exit(result.stdout or "Pill.qml offscreen test failed")
        print("pill pointer-pause controls passed")


with tempfile.TemporaryDirectory() as tmp:
    work = Path(tmp)
    for entry in shell.iterdir():
        if entry.name != "shell.qml":
            (work / entry.name).symlink_to(entry)
    (work / "shell.qml").write_text(test)
    env = dict(os.environ, OMADIVE_SOCKET=str(work / "fake.sock"),
               WIDGET_URL=(plugin / "BarWidget.qml").as_uri(),
               USAGE_URL=(plugin / "UsageView.qml").as_uri(),
               CATALOG_URL=(plugin / "i18n").as_uri(),
               QT_QPA_PLATFORM="offscreen", QT_QUICK_BACKEND="software",
               QT_QPA_PLATFORMTHEME="", QT_STYLE_OVERRIDE="", XDG_RUNTIME_DIR=tmp)
    for provider in ("openai", "openrouter"):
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

def run_start_test():
    """start.sh runs the checkout's newest build, or the installed command without one."""
    with tempfile.TemporaryDirectory() as tmp:
        root, installed = Path(tmp, "checkout"), Path(tmp, "path")
        for folder in ("plugin/omadive", "cmd/omadive", "bin"):
            (root / folder).mkdir(parents=True)
        installed.mkdir()
        (root / "go.mod").touch()
        (root / "cmd/omadive/main.go").touch()
        shutil.copy(plugin / "start.sh", root / "plugin/omadive")
        env = dict(os.environ, PATH=f"{installed}:{os.environ['PATH']}")

        def build(path, age):
            path.write_text(f'#!/bin/bash\necho "{path.relative_to(tmp)} $1"\n')
            path.chmod(0o755)
            os.utime(path, (age, age))

        def expect(want):
            got = subprocess.check_output(["bash", root / "plugin/omadive/start.sh"], env=env, text=True).strip()
            if got != want + " start":
                sys.exit(f"start.sh ran {got}, want {want}")

        build(installed / "omadive", 9000)
        expect("path/omadive")
        build(root / "bin/omadive-fast", 1000)
        expect("checkout/bin/omadive-fast")
        link = root / "bin/omadive"
        link.symlink_to("omadive-fast")
        expect("checkout/bin/omadive-fast")
        link.unlink()
        for age, name in ((2000, "bin/omadive"), (3000, "omadive"), (4000, "bin/omadive-fast")):
            build(root / name, age)
            expect("checkout/" + name)
        print("start.sh build selection passed")


run_pill_test()
run_start_test()

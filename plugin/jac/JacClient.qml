import QtQuick
import Quickshell
import Quickshell.Io

// Speaks the JAC control protocol (docs/PROTOCOL.md): one long-lived
// subscription socket that the daemon pushes NDJSON events down, plus a
// short-lived socket per command. Reconnects with backoff while the daemon is
// not running, so nothing here polls a running daemon.
Item {
  id: root

  // JAC_SOCKET overrides the path, so the plugin can be driven by
  // tools/fake-daemon.py.
  readonly property string socketPath: {
    var override = Quickshell.env("JAC_SOCKET")
    if (override) return override
    var runtime = Quickshell.env("XDG_RUNTIME_DIR") || ("/run/user/" + Quickshell.env("UID"))
    return runtime + "/jac/control.sock"
  }

  // Connected and subscribed.
  property bool connected: false
  property string state: "idle"
  property bool wake: false
  property bool ready: false
  property string model: ""
  property string transcript: ""
  property string reply: ""
  property string errorText: ""
  property string actionSummary: ""
  property int step: 0
  property real since: 0
  // Microphone level 0..1, smoothed; falls back to 0 when not listening.
  property real level: 0

  readonly property bool driving: connected
    && (state === "listening" || state === "transcribing" || state === "thinking" || state === "acting")

  signal replyReceived(string text)
  signal errorReceived(string message)

  // Off while another client (the plugin's service) owns the connection.
  property bool autoConnect: true
  property int _backoff: 500

  onAutoConnectChanged: {
    if (autoConnect) {
      connectNow()
    } else {
      retry.stop()
      sub.connected = false
    }
  }

  function send(request) {
    var payload = Object.assign({ v: 1 }, request)
    var sock = oneShot.createObject(root, { line: JSON.stringify(payload) })
    sock.connected = true
  }

  function stop() { send({ cmd: "stop" }) }
  function ask(text) { send({ cmd: "ask", text: String(text) }) }
  function setWake(enabled) { send({ cmd: "wake", enabled: enabled === true }) }
  function startDaemon() { Quickshell.execDetached(["jac", "start"]) }

  function applyStatus(s) {
    if (!s) return
    if (typeof s.state === "string") state = s.state
    if (typeof s.wake === "boolean") wake = s.wake
    if (typeof s.ready === "boolean") ready = s.ready
    if (typeof s.model === "string") model = s.model
    if (typeof s.transcript === "string") transcript = s.transcript
    if (typeof s.reply === "string") reply = s.reply
    if (typeof s.error === "string") errorText = s.error
    if (typeof s.step === "number") step = s.step
    if (typeof s.since === "number") since = s.since
    if (state !== "listening") level = 0
  }

  function handleLine(line) {
    var msg
    try { msg = JSON.parse(line) } catch (e) { return }
    if (!msg || typeof msg !== "object") return
    switch (msg.type) {
    case "status": applyStatus(msg.status); break
    case "level":
      if (typeof msg.value === "number") level = Math.max(0, Math.min(1, msg.value))
      break
    case "transcript":
      if (typeof msg.text === "string") transcript = msg.text
      break
    case "action":
      actionSummary = typeof msg.summary === "string" ? msg.summary : ""
      break
    case "reply":
      if (typeof msg.text === "string") {
        reply = msg.text
        replyReceived(msg.text)
      }
      break
    case "error":
      errorText = typeof msg.message === "string" ? msg.message : ""
      errorReceived(errorText)
      break
    }
  }

  function connectNow() {
    if (!autoConnect || sub.connected) return
    sub.connected = true
  }

  Socket {
    id: sub
    path: root.socketPath

    parser: SplitParser {
      onRead: function(data) { root.handleLine(data) }
    }

    onConnectedChanged: {
      if (connected) {
        root._backoff = 500
        write(JSON.stringify({ v: 1, cmd: "subscribe" }) + "\n")
        flush()
        root.connected = true
      } else {
        root.connected = false
        root.state = "idle"
        root.level = 0
        if (root.autoConnect) {
          retry.interval = root._backoff
          root._backoff = Math.min(root._backoff * 2, 8000)
          retry.restart()
        }
      }
    }
    onError: function(error) {
      if (!connected && root.autoConnect) {
        retry.interval = root._backoff
        root._backoff = Math.min(root._backoff * 2, 8000)
        retry.restart()
      }
    }
  }

  Timer {
    id: retry
    repeat: false
    onTriggered: root.connectNow()
  }

  Component {
    id: oneShot
    Socket {
      id: shot
      property string line: ""
      path: root.socketPath
      parser: SplitParser {
        onRead: function(data) {
          shot.connected = false
          shot.destroy(50)
        }
      }
      onConnectedChanged: {
        if (connected) {
          write(shot.line + "\n")
          flush()
        } else {
          shot.destroy(50)
        }
      }
      onError: function(error) { shot.destroy(50) }
      property Timer guard: Timer {
        interval: 4000
        running: true
        onTriggered: shot.destroy()
      }
    }
  }

  Component.onCompleted: connectNow()
}

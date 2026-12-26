import QtQuick
import Quickshell
import Quickshell.Io

// Speaks the Omadive control protocol (docs/PROTOCOL.md): one long-lived
// subscription socket that the daemon pushes NDJSON events down, plus a
// short-lived socket per command. Reconnects with backoff while the daemon is
// not running, so nothing here polls a running daemon.
Item {
  id: root

  // OMADIVE_SOCKET overrides the path, so the plugin can be driven by
  // tools/fake-daemon.py.
  readonly property string socketPath: {
    var override = Quickshell.env("OMADIVE_SOCKET")
    if (override) return override
    var runtime = Quickshell.env("XDG_RUNTIME_DIR") || ("/run/user/" + Quickshell.env("UID"))
    return runtime + "/omadive/control.sock"
  }

  // Connected and subscribed.
  property bool connected: false
  property string state: "idle"
  property bool ready: false
  property string model: ""
  // A daemon can be connected while the provider session is idle.
  property string provider: ""
  property string stt: ""
  property bool alwaysLive: false
  property bool streamConnected: false
  property real streamFPS: 0
  // OpenAI cost estimate from the latest status, or null when there is none.
  property var usage: null
  property string transcript: ""
  property string reply: ""
  property string errorText: ""
  // A rejected switch leaves daemon state unchanged. Keep its explanation
  // separate so routine status pushes (e.g. FPS) cannot immediately erase it.
  property string commandError: ""
  property int _commandID: 0
  property string actionSummary: ""
  property int step: 0
  property real since: 0
  // Microphone level 0..1, smoothed; falls back to 0 when not listening.
  property real level: 0
  // OpenRouter retains always_on and mirrors always_live on direct sessions;
  // legacy OpenRouter daemons set only always_on.
  property bool alwaysOn: false
  property bool hearing: false
  readonly property bool listeningEnabled: connected && (provider === "openrouter" ? (alwaysOn || alwaysLive) : alwaysLive)
  // The floating companion (Pill.qml), from the daemon's config.toml.
  property bool pillEnabled: false
  property string pillCharacter: "pill"  // see Looks.js characterNames
  property string pillPalette: "aurora"  // see Looks.js paletteNames
  property string pillPosition: "bottom-center"

  readonly property bool driving: connected
    && (state === "listening" || state === "transcribing" || state === "thinking" || state === "acting")

  signal replyReceived(string text)
  signal errorReceived(string message)
  // The agent's pointer glides to (x, y) over ms milliseconds (global logical
  // layout coordinates).
  signal cursorReceived(real x, real y, int ms)
  // An action the agent took; hasPoint says whether x, y are meaningful.
  signal actionReceived(string op, string summary, bool hasPoint, real x, real y)
  // Temporary click-through screen annotation (line/arrow/box/circle/clear/expire).
  signal annotationReceived(var annotation)

  // Off while another client (the plugin's service) owns the connection.
  property bool autoConnect: true
  // Set only on the service instance that hosts Annotations.qml.
  property bool supportsAnnotations: false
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
    commandError = ""
    _commandID++
    var sock = oneShot.createObject(root, { line: JSON.stringify(payload), commandID: _commandID })
    sock.connected = true
  }

  function handleCommandReply(id, line) {
    if (id !== _commandID) return
    var result
    try { result = JSON.parse(line) } catch (e) { return }
    if (result && result.ok === false && typeof result.error === "string") {
      commandError = result.error.slice(0, 512)
      dismissError.restart()
    }
  }

  Timer {
    id: dismissError
    interval: 8000
    onTriggered: root.commandError = ""
  }

  function stop() { send({ cmd: "stop" }) }
  function ask(text) { send({ cmd: "ask", text: String(text) }) }
  function setLive(enabled) { send({ cmd: "live", enabled: enabled === true }) }
  function startDaemon() {
    // A development checkout can coexist with an older system package.
    const launcher = Qt.resolvedUrl("start.sh").toString()
    if (launcher.startsWith("file://"))
      Quickshell.execDetached(["bash", decodeURIComponent(launcher.slice(7))])
    else
      Quickshell.execDetached(["omadive", "start"])
  }

  function applyStatus(s) {
    if (!s) return
    if (typeof s.state === "string") state = s.state
    ready = s.ready === true
    if (typeof s.model === "string") model = s.model
    provider = typeof s.provider === "string" ? s.provider : ""
    stt = typeof s.stt === "string" ? s.stt : ""
    usage = provider === "openai" && s.usage && typeof s.usage === "object" ? s.usage : null
    alwaysLive = s.always_live === true
    streamConnected = s.stream_connected === true
    streamFPS = streamConnected && typeof s.stream_fps === "number" && isFinite(s.stream_fps)
      ? Math.max(0, s.stream_fps) : 0
    if (typeof s.transcript === "string") transcript = s.transcript
    if (typeof s.reply === "string") reply = s.reply
    if (typeof s.error === "string") errorText = s.error
    if (typeof s.step === "number") step = s.step
    if (typeof s.since === "number") since = s.since
    alwaysOn = s.always_on === true
    hearing = s.hearing === true
    var p = s.pill
    if (p && typeof p === "object") {
      if (typeof p.enabled === "boolean") pillEnabled = p.enabled
      if (typeof p.character === "string" && p.character !== "") pillCharacter = p.character
      if (typeof p.palette === "string" && p.palette !== "") pillPalette = p.palette
      if (typeof p.position === "string" && p.position !== "") pillPosition = p.position
    }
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
      actionReceived(typeof msg.op === "string" ? msg.op : "", actionSummary,
        typeof msg.x === "number" && typeof msg.y === "number",
        typeof msg.x === "number" ? msg.x : 0, typeof msg.y === "number" ? msg.y : 0)
      break
    case "cursor":
      if (typeof msg.x === "number" && typeof msg.y === "number")
        cursorReceived(msg.x, msg.y, typeof msg.ms === "number" ? Math.max(0, Math.round(msg.ms)) : 0)
      break
    case "annotation":
      if (msg.annotation && typeof msg.annotation === "object")
        annotationReceived(msg.annotation)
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
        var req = { v: 1, cmd: "subscribe" }
        if (root.supportsAnnotations) req.annotations = true
        write(JSON.stringify(req) + "\n")
        flush()
        root.connected = true
      } else {
        root.connected = false
        root._commandID++
        root.commandError = ""
        root.provider = ""
        root.stt = ""
        root.ready = false
        root.alwaysOn = false
        root.alwaysLive = false
        root.streamConnected = false
        root.streamFPS = 0
        root.usage = null
        root.state = "idle"
        root.level = 0
        root.hearing = false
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
      property int commandID
      path: root.socketPath
      parser: SplitParser {
        onRead: function(data) {
          root.handleCommandReply(shot.commandID, data)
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

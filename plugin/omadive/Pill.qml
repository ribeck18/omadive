import QtQuick
import Quickshell
import Quickshell.Hyprland
import Quickshell.Wayland
import qs.Commons
import qs.Commons as Commons
import "Looks.js" as Looks

// Omadive's floating companion. At rest it is a small character with a face on
// the focused monitor; while the agent drives it turns into a pointer in the
// same style that glides to each point the agent moves to. The daemon hides
// the real cursor in drive mode, so this pointer is the cursor. The character
// and its palette come from config.toml (see Looks.js).
//
// This item holds the shared state (one companion, one cursor, in global layout
// coordinates). Every screen gets a click-through layer window that draws its
// part. A window is only as big as it needs to be: a small box around the
// companion at rest, the whole screen while the cursor flies. Frames are only
// ticked while the cursor moves or a click ripple fades.
Item {
  id: root

  // The OmadiveClient.
  property var client: null

  // ---- what the daemon says ------------------------------------------------
  readonly property bool online: client !== null && client.connected
  readonly property bool shown: online && client.pillEnabled
  readonly property string omadiveState: client ? client.state : "idle"
  readonly property bool working: omadiveState === "thinking" || omadiveState === "acting"
  readonly property string position: client ? client.pillPosition : "bottom-center"

  // The look from config.toml: character (outline, face layout, cursor) and
  // palette (c1 light, c2 base, c3 deep, ink for the face).
  readonly property var shape: Looks.character(client ? client.pillCharacter : "")
  readonly property var pal: Looks.palette(client ? client.pillPalette : "")
  readonly property color fill: pal.c2
  readonly property color ink: pal.ink

  // ---- look of the pill ----------------------------------------------------
  // error > happy > listening > thinking > hearing > idle
  property bool errorLook: false
  property bool happyLook: false
  property bool replyPending: false
  readonly property string look: {
    if (errorLook) return "error"
    if (happyLook) return "happy"
    if (omadiveState === "listening") return "listening"
    if (omadiveState === "transcribing" || omadiveState === "thinking") return "thinking"
    if (client && client.listeningEnabled && client.hearing && omadiveState === "idle") return "hearing"
    return "idle"
  }
  readonly property real level: client ? client.level : 0

  // ---- home position (global layout coordinates) ----------------------------
  readonly property real pillW: shape.w
  readonly property real pillH: shape.h
  readonly property int edgeMargin: 28
  readonly property int bottomMargin: 28
  readonly property int topMargin: 52
  // The small window around the pill at rest.
  readonly property int boxW: 220
  readonly property int boxH: 112

  readonly property var homeScreen: {
    var name = Hyprland.focusedMonitor ? Hyprland.focusedMonitor.name : ""
    var screens = Quickshell.screens
    var chosen = screens.length > 0 ? screens[0] : null
    for (var i = 0; i < screens.length; i++) {
      if (screens[i].name === name) { chosen = screens[i]; break }
    }
    return chosen
  }
  readonly property bool atTop: position.indexOf("top") === 0
  readonly property bool atLeft: position.indexOf("left") > 0
  readonly property bool atRight: position.indexOf("right") > 0
  readonly property real homeX: {
    var s = homeScreen
    if (!s) return 0
    if (atLeft) return s.x + edgeMargin + pillW / 2
    if (atRight) return s.x + s.width - edgeMargin - pillW / 2
    return s.x + s.width / 2
  }
  readonly property real homeY: {
    var s = homeScreen
    if (!s) return 0
    return atTop ? s.y + topMargin + pillH / 2 : s.y + s.height - bottomMargin - pillH / 2
  }

  // ---- drive mode ------------------------------------------------------------
  property bool drive: false       // the agent is steering the cursor
  property real morph: 0           // 0 companion .. 1 cursor
  property real orbX: homeX        // the entity's centre
  property real orbY: homeY
  property bool flying: false
  property bool ticking: false
  property real tick: 0            // bumped every frame so windows re-check what they show

  property var rings: []           // click ripples [{x, y, r, a}]

  readonly property int ringMax: 4

  // The windows run at full screen size while anything of the cursor is live.
  readonly property bool fullScreen: drive || ticking || morph > 0.001

  // Where the entity is drawn, with the look's own offsets added in the view.
  onHomeXChanged: syncHome()
  onHomeYChanged: syncHome()
  function syncHome() {
    if (!drive && !flying && !ticking) { orbX = homeX; orbY = homeY }
  }

  // Short one-shot animations; each is restarted by an event.
  property real hopT: 1            // 0..1 companion hop / cursor pulse
  property bool hopIsPoint: false
  property real clickT: 1          // 0..1 cursor squash on a click
  NumberAnimation { id: hopAnim; target: root; property: "hopT"; from: 0; to: 1
    duration: Style.duration(220) }
  NumberAnimation { id: clickAnim; target: root; property: "clickT"; from: 0; to: 1
    duration: Style.duration(280); easing.type: Easing.OutCubic }

  NumberAnimation { id: morphIn; target: root; property: "morph"; to: 1
    duration: Style.duration(60); easing.type: Easing.OutCubic }
  SequentialAnimation {
    id: morphOut
    PauseAnimation { duration: Style.duration(140) }
    NumberAnimation { target: root; property: "morph"; to: 0
      duration: Style.duration(260); easing.type: Easing.OutCubic }
  }

  // ---- flight & per-frame work -------------------------------------------------
  property real _fromX: 0
  property real _fromY: 0
  property real _toX: 0
  property real _toY: 0
  property real _flightMs: 1
  property real _startVX: 0        // starting speed, in px per flight
  property real _startVY: 0
  property real _flown: 0          // ms of the flight shown so far
  property real _velX: 0           // px per ms, carried into the next flight
  property real _velY: 0
  property double _lastMove: 0
  property double _lastFrame: 0
  property var _ringList: []
  property bool _clickOnArrival: false
  property bool _returnAfterClick: false

  function flyTo(x, y, ms) {
    _fromX = orbX
    _fromY = orbY
    _toX = x
    _toY = y
    var d = Style.duration(ms)
    if (!flying) { _velX = 0; _velY = 0 }
    if (d <= 0) {
      orbX = x
      orbY = y
      _velX = 0
      _velY = 0
      flying = false
      _lastMove = Date.now()
    } else {
      _flightMs = d
      _flown = 0
      // Keep forward momentum on a redirect. Carrying the old velocity
      // through a reversal or a short landing can overshoot the control.
      var dx = x - orbX, dy = y - orbY
      var dist2 = dx * dx + dy * dy
      var v = dist2 > 0 ? d * (_velX * dx + _velY * dy) / dist2 : 0
      v = Math.max(0, Math.min(2, v))
      _startVX = dx * v
      _startVY = dy * v
      _lastFrame = Date.now()
      flying = true
    }
    wake()
  }

  function wake() {
    if (!ticking) {
      _lastFrame = Date.now()
      ticking = true
    }
  }

  // Minimum-jerk motion: speeds up and slows down like a hand, and keeps its
  // speed `v` when a flight is redirected partway. Offset from the start for
  // progress t, distance d.
  function glide(t, d, v) {
    return t * (v + t * t * ((10 * d - 6 * v) + t * ((8 * v - 15 * d) + t * (6 * d - 3 * v))))
  }
  function glideSpeed(t, d, v) {
    return v + t * t * (3 * (10 * d - 6 * v) + t * (4 * (8 * v - 15 * d) + t * 5 * (6 * d - 3 * v)))
  }

  function land(now) {
    orbX = _toX
    orbY = _toY
    _velX = 0
    _velY = 0
    flying = false
    if (_clickOnArrival) {
      _clickOnArrival = false
      showClick(orbX, orbY, now)
      if (_returnAfterClick) endDrive()
    }
  }

  function step(now) {
    // Growing the window to the whole screen can stall a frame. Slow down for
    // it instead of skipping part of the flight.
    var dt = Math.min(40, Math.max(0, now - _lastFrame))
    _lastFrame = now

    if (flying) {
      _flown += dt
      var t = Math.min(1, _flown / _flightMs)
      if (t >= 1) {
        land(now)
      } else {
        var dx = _toX - _fromX, dy = _toY - _fromY
        orbX = _fromX + glide(t, dx, _startVX)
        orbY = _fromY + glide(t, dy, _startVY)
        _velX = glideSpeed(t, dx, _startVX) / _flightMs
        _velY = glideSpeed(t, dy, _startVY) / _flightMs
      }
      _lastMove = now
    }

    // Ripples.
    var rg = []
    var rkeep = []
    for (var m = 0; m < _ringList.length; m++) {
      var q = _ringList[m]
      var duration = Style.duration(460)
      if (duration <= 0) continue
      var ra = Math.max(0, now - q.t0) / duration
      if (ra >= 1) continue
      rkeep.push(q)
      var re = 1 - Math.pow(1 - ra, 3)
      rg.push({ x: q.x, y: q.y, r: 5 + 30 * re, a: 0.85 * (1 - ra) })
    }
    _ringList = rkeep
    rings = rg

    tick = now

    if (!flying && now - _lastMove > 450 && rkeep.length === 0) {
      ticking = false
      rings = []
      if (!drive) syncHome()
    }
  }

  FrameAnimation { running: root.ticking; onTriggered: root.step(Date.now()) }

  // ---- events --------------------------------------------------------------------
  // Stay out for a moment in case another request follows, then head home.
  readonly property int lingerMs: 1500
  Timer { id: linger; interval: root.lingerMs; onTriggered: root.endDrive() }

  function endDrive() {
    linger.stop()
    if (!drive) return
    _clickOnArrival = false
    _returnAfterClick = false
    drive = false
    morphIn.stop()
    if (!shown) {
      morphOut.stop()
      morph = 0
      flying = false
      orbX = homeX
      orbY = homeY
      return
    }
    var far = Math.sqrt(Math.pow(homeX - orbX, 2) + Math.pow(homeY - orbY, 2))
    flyTo(homeX, homeY, Math.min(520, 260 + 0.18 * far))
    morphOut.restart()
  }

  function hop(isPoint) {
    hopIsPoint = isPoint
    hopAnim.restart()
  }

  function onCursor(x, y, ms) {
    if (!shown || !working) return
    linger.stop()
    _returnAfterClick = false
    // If two actions arrive within a frame, start the next move at the
    // previous click, never transfer its feedback to the new destination.
    var now = Date.now()
    if (_clickOnArrival) land(now)
    else if (flying) step(now)
    morphOut.stop()
    if (!drive) {
      drive = true
      if (!flying) { orbX = homeX; orbY = homeY }
      morphIn.restart()
    }
    flyTo(x, y, ms)
  }

  function showClick(x, y, now) {
    _ringList.push({ x: x, y: y, t0: now })
    if (_ringList.length > ringMax) _ringList.shift()
    clickAnim.restart()
    wake()
  }

  function onAction(op, hasPoint, x, y) {
    if (!shown) return
    if (drive) {
      if (hasPoint && op !== "move" && op !== "scroll" && op !== "drag") {
        // Input never waits on us. Start both effects on the landing frame.
        if (flying && x === _toX && y === _toY) _clickOnArrival = true
        else showClick(x, y, Date.now())
      } else if (!hasPoint || op === "scroll") {
        hop(false)
      }
    } else {
      hop(true)
    }
  }

  Connections {
    target: root.client
    function onCursorReceived(x, y, ms) { root.onCursor(x, y, ms) }
    function onActionReceived(op, summary, hasPoint, x, y) { root.onAction(op, hasPoint, x, y) }
    function onReplyReceived(text) { root.replyPending = true }
  }

  property string _prevState: "idle"
  onOmadiveStateChanged: {
    var prev = _prevState
    _prevState = omadiveState
    if (omadiveState === "idle" || omadiveState === "error" || omadiveState === "paused") {
      var wasDriving = drive
      // The companion needs to be back before it shows a reply or an error,
      // and must return home promptly on physical pointer takeover.
      if (drive && omadiveState === "idle" && !replyPending) linger.restart()
      else if (omadiveState === "idle" && _clickOnArrival) _returnAfterClick = true
      else endDrive()
      if (omadiveState === "paused") {
        happyLook = false
        happyTimer.stop()
        happyDelay.stop()
      } else if (omadiveState === "error") {
        // Wait for the cursor to be the companion again before it frowns.
        if (wasDriving) errorDelay.restart()
        else { shake(); errorLook = true; errorTimer.restart() }
      } else if (replyPending && prev !== "idle") {
        replyPending = false
        errorLook = false
        if (wasDriving) happyDelay.restart()
        else happyOn()
      } else if (prev === "error") {
        // state recovered; the error look runs out on its own timer
      }
    } else {
      happyLook = false
      happyTimer.stop()
      happyDelay.stop()
      if (omadiveState === "listening" || omadiveState === "transcribing") replyPending = false
    }
  }
  onShownChanged: {
    if (!shown) {
      endDrive()
      happyLook = false
      errorLook = false
    }
  }

  function happyOn() { happyLook = true; happyTimer.restart() }

  Timer { id: happyDelay; interval: 380; onTriggered: root.happyOn() }
  Timer { id: happyTimer; interval: 1500; onTriggered: root.happyLook = false }
  Timer { id: errorTimer; interval: 4000; onTriggered: root.errorLook = false }
  Timer { id: errorDelay; interval: 380
    onTriggered: { root.shake(); root.errorLook = true; errorTimer.restart() } }

  // A short shake, run by the pill body.
  property real shakeT: 1
  function shake() { shakeAnim.restart() }
  NumberAnimation { id: shakeAnim; target: root; property: "shakeT"; from: 0; to: 1
    duration: Style.duration(320) }

  // ---- the windows ---------------------------------------------------------------
  Variants {
    model: Quickshell.screens

    PanelWindow {
      id: win
      required property var modelData
      screen: modelData

      readonly property bool isHome: root.homeScreen === modelData
      readonly property bool full: root.fullScreen
      // Where this window's top-left sits on its screen.
      readonly property real originX: full ? 0 : (root.atLeft ? 0 : (root.atRight ? screen.width - root.boxW : (screen.width - root.boxW) / 2))
      readonly property real originY: full ? 0 : (root.atTop ? 0 : screen.height - root.boxH)

      // Which of this screen's parts are live, so other monitors stay unmapped.
      function holds(gx, gy) {
        var m = 70
        return gx > screen.x - m && gx < screen.x + screen.width + m
          && gy > screen.y - m && gy < screen.y + screen.height + m
      }
      readonly property bool orbHere: {
        root.tick
        if (!root.fullScreen) return false
        if (holds(root.orbX, root.orbY)) return true
        var r = root.rings
        for (var j = 0; j < r.length; j++) if (holds(r[j].x, r[j].y)) return true
        return false
      }
      readonly property bool needed: root.shown && (isHome || orbHere) || fade.opacity > 0.01

      visible: needed
      color: "transparent"
      anchors {
        top: full || root.atTop
        bottom: full || !root.atTop
        left: full || root.atLeft
        right: full || root.atRight
      }
      implicitWidth: full ? screen.width : root.boxW
      implicitHeight: full ? screen.height : root.boxH
      exclusionMode: ExclusionMode.Ignore
      // An empty input region: every click and pointer move goes through.
      mask: Region {}
      WlrLayershell.layer: WlrLayer.Overlay
      WlrLayershell.keyboardFocus: WlrKeyboardFocus.None
      WlrLayershell.namespace: "omadive-pill"

      // Hidden together with the daemon or the setting.
      Item {
        id: fade
        anchors.fill: parent
        opacity: root.shown ? 1 : 0
        Behavior on opacity { NumberAnimation { duration: Style.duration(root.shown ? 180 : 120); easing.type: Easing.OutCubic } }

        // Local coordinates of a global point.
        function lx(gx) { return gx - win.screen.x - win.originX }
        function ly(gy) { return gy - win.screen.y - win.originY }

        // Click ripples.
        Repeater {
          model: root.ringMax
          Rectangle {
            required property int index
            readonly property var p: index < root.rings.length ? root.rings[index] : null
            visible: p !== null && p.a > 0.01
            width: p ? p.r * 2 : 0
            height: width
            radius: width / 2
            color: "transparent"
            border.width: 2
            border.color: Qt.alpha(root.pal.c1, p ? p.a : 0)
            x: p ? fade.lx(p.x) - width / 2 : 0
            y: p ? fade.ly(p.y) - height / 2 : 0
          }
        }

        // The companion, at rest and while it turns into the cursor.
        PillBody {
          visible: win.isHome ? root.morph < 0.995 : root.drive && root.morph < 0.995 && win.orbHere
          ctrl: root
          cx: fade.lx(root.orbX)
          cy: fade.ly(root.orbY)
          opacity: 1 - root.morph
          scale: 1 - 0.55 * root.morph
        }

        // The cursor. Its click point is the entity's centre.
        Cursor {
          visible: root.morph > 0.005 && win.orbHere
          ctrl: root
          cx: fade.lx(root.orbX)
          cy: fade.ly(root.orbY)
          opacity: root.morph
          scale: 0.55 + 0.45 * root.morph
        }
      }
    }
  }
}

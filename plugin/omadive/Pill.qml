import QtQuick
import Quickshell
import Quickshell.Hyprland
import Quickshell.Wayland
import qs.Commons
import qs.Commons as Commons

// Omadive's floating companion. At rest it is a small smiley pill on the focused
// monitor; while the agent drives it turns into a glowing orb (the "fairy")
// that flies to each point the agent moves to and trails sparkles behind it.
// The daemon hides the real cursor in drive mode, so the orb is the cursor.
//
// This item holds the shared state (one pill, one orb, in global layout
// coordinates). Every screen gets a click-through layer window that draws its
// part. A window is only as big as it needs to be: a small box around the
// pill at rest, the whole screen while the orb flies. Frames are only ticked
// while the orb moves or its trail fades.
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

  readonly property color accent: Commons.Color.accent
  readonly property color fill: {
    var c = client ? client.pillColor : ""
    return /^#[0-9a-fA-F]{6}$/.test(c) ? Qt.color(c) : accent
  }
  // Face ink: whichever of the theme's background and foreground contrasts more.
  readonly property color ink: luminance(fill) > 0.45 ? darkInk : lightInk
  readonly property color darkInk: luminance(Commons.Color.background) < luminance(Commons.Color.foreground)
    ? Commons.Color.background : Commons.Color.foreground
  readonly property color lightInk: luminance(Commons.Color.background) < luminance(Commons.Color.foreground)
    ? Commons.Color.foreground : Commons.Color.background

  function luminance(c) { return 0.2126 * c.r + 0.7152 * c.g + 0.0722 * c.b }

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
    if (client && client.alwaysOn && client.hearing && omadiveState === "idle") return "hearing"
    return "idle"
  }
  readonly property real level: client ? client.level : 0

  // ---- home position (global layout coordinates) ----------------------------
  readonly property int pillW: 54
  readonly property int pillH: 24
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
  property bool drive: false       // the agent is steering the orb
  property real morph: 0           // 0 pill .. 1 orb
  property real orbX: homeX        // the entity's centre
  property real orbY: homeY
  property bool flying: false
  property bool ticking: false
  property real tick: 0            // bumped every frame so windows re-check what they show

  property var trail: []           // [{x, y, s, a}]
  property var sparks: []          // [{x, y, s, a, r}]
  property var rings: []           // [{x, y, r, a}]

  readonly property int trailCount: 18
  readonly property int sparkMax: 12
  readonly property int ringMax: 4

  // The windows run at full screen size while anything of the orb is live.
  readonly property bool fullScreen: drive || ticking || morph > 0.001

  // Where the entity is drawn, with the look's own offsets added in the view.
  onHomeXChanged: syncHome()
  onHomeYChanged: syncHome()
  function syncHome() {
    if (!drive && !flying && !ticking) { orbX = homeX; orbY = homeY }
  }

  // Short one-shot animations; each is restarted by an event.
  property real hopT: 1            // 0..1 pill hop / orb pulse
  property bool hopIsPoint: false
  property real clickT: 1          // 0..1 orb squash on a click
  NumberAnimation { id: hopAnim; target: root; property: "hopT"; from: 0; to: 1
    duration: Style.duration(220) }
  NumberAnimation { id: clickAnim; target: root; property: "clickT"; from: 0; to: 1
    duration: Style.duration(280); easing.type: Easing.OutCubic }

  NumberAnimation { id: morphIn; target: root; property: "morph"; to: 1
    duration: Style.duration(200); easing.type: Easing.OutCubic }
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
  property double _flightT0: 0
  property double _lastMove: 0
  property double _lastFrame: 0
  property real _spawnAcc: 0
  property var _hist: []
  property var _sparkList: []
  property var _ringList: []

  function flyTo(x, y, ms) {
    _fromX = orbX
    _fromY = orbY
    _toX = x
    _toY = y
    var d = Style.duration(ms)
    if (d <= 0) {
      orbX = x
      orbY = y
      flying = false
      _lastMove = Date.now()
    } else {
      _flightMs = d
      _flightT0 = Date.now()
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

  function pushSpark(x, y, speed) {
    if (_sparkList.length >= sparkMax) _sparkList.shift()
    var a = Math.random() * 2 * Math.PI
    _sparkList.push({ x: x + (Math.random() - 0.5) * 8, y: y + (Math.random() - 0.5) * 8,
      vx: Math.cos(a) * speed * (0.4 + Math.random()), vy: Math.sin(a) * speed * (0.4 + Math.random()) - 8,
      born: Date.now(), life: 450 + Math.random() * 350, size: 1.6 + Math.random() * 1.8 })
  }

  function step() {
    var now = Date.now()
    var dt = Math.min(0.05, (now - _lastFrame) / 1000)
    _lastFrame = now

    if (flying) {
      var t = Math.min(1, (now - _flightT0) / _flightMs)
      var e = 1 - Math.pow(1 - t, 3)
      orbX = _fromX + (_toX - _fromX) * e
      orbY = _fromY + (_toY - _fromY) * e
      _lastMove = now
      if (t >= 1) flying = false
    }

    var mo = Math.max(0, Math.min(1, morph))
    var visible = mo > 0.05
    if (visible) {
      _hist.push({ x: orbX, y: orbY, t: now })
      while (_hist.length > 2 && now - _hist[0].t > 420) _hist.shift()
    }

    // Trail: samples of recent positions, newest first, shrinking and fading.
    var tr = []
    if (visible && _hist.length > 0) {
      var idx = _hist.length - 1
      for (var i = 1; i <= trailCount; i++) {
        var when = now - i * 19
        while (idx > 0 && _hist[idx].t > when) idx--
        var f = 1 - i / (trailCount + 1)
        tr.push({ x: _hist[idx].x, y: _hist[idx].y, s: 2 + 8 * f * f, a: 0.7 * f * f * mo })
      }
    }
    trail = tr

    // Sparkles: a few tiny motes shed while flying, drifting and fading.
    if (flying && visible) {
      _spawnAcc += dt * 42
      while (_spawnAcc >= 1) { _spawnAcc -= 1; pushSpark(orbX, orbY, 26) }
    }
    var sp = []
    var keep = []
    for (var j = 0; j < _sparkList.length; j++) {
      var k = _sparkList[j]
      var age = Math.max(0, (now - k.born) / k.life)
      if (age >= 1) continue
      k.x += k.vx * dt
      k.y += k.vy * dt
      k.vy += 14 * dt
      keep.push(k)
      sp.push({ x: k.x, y: k.y, s: k.size * (1 - 0.6 * age), a: (1 - age) * mo, r: 45 + age * 90 })
    }
    _sparkList = keep
    sparks = sp

    // Ripples.
    var rg = []
    var rkeep = []
    for (var m = 0; m < _ringList.length; m++) {
      var q = _ringList[m]
      var ra = (now - q.t0) / Style.duration(460)
      if (ra >= 1) continue
      rkeep.push(q)
      var re = 1 - Math.pow(1 - ra, 3)
      rg.push({ x: q.x, y: q.y, r: 5 + 30 * re, a: 0.85 * (1 - ra) })
    }
    _ringList = rkeep
    rings = rg

    tick = now

    if (!flying && now - _lastMove > 450 && keep.length === 0 && rkeep.length === 0) {
      ticking = false
      _hist = []
      trail = []
      sparks = []
      rings = []
      if (!drive) syncHome()
    }
  }

  FrameAnimation { running: root.ticking; onTriggered: root.step() }

  // ---- events --------------------------------------------------------------------
  function endDrive() {
    if (!drive) return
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
    flyTo(homeX, homeY, 400)
    morphOut.restart()
  }

  function hop(isPoint) {
    hopIsPoint = isPoint
    hopAnim.restart()
  }

  function onCursor(x, y, ms) {
    if (!shown || !working) return
    morphOut.stop()
    if (!drive) {
      drive = true
      if (!flying) { orbX = homeX; orbY = homeY }
      morphIn.restart()
    }
    flyTo(x, y, ms)
  }

  function onAction(op, hasPoint, x, y) {
    if (!shown) return
    if (drive && morph > 0.5) {
      if (hasPoint && op !== "move") {
        _ringList.push({ x: x, y: y, t0: Date.now() })
        if (_ringList.length > ringMax) _ringList.shift()
        for (var i = 0; i < 5; i++) pushSpark(x, y, 55)
        clickAnim.restart()
        wake()
      } else if (!hasPoint) {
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
    if (omadiveState === "idle" || omadiveState === "error") {
      var wasDriving = drive
      endDrive()
      if (omadiveState === "error") {
        // Wait for the orb to be a pill again before it frowns.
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
        var t = root.trail
        for (var i = 0; i < t.length; i += 4) if (holds(t[i].x, t[i].y)) return true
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

        // Comet trail.
        Repeater {
          model: root.trailCount
          Rectangle {
            required property int index
            readonly property var p: index < root.trail.length ? root.trail[index] : null
            visible: p !== null && p.a > 0.01
            width: p ? p.s : 0
            height: width
            radius: width / 2
            x: p ? fade.lx(p.x) - width / 2 : 0
            y: p ? fade.ly(p.y) - height / 2 : 0
            color: Qt.alpha(Qt.lighter(root.fill, 1.25), p ? p.a : 0)
          }
        }

        // Sparkles.
        Repeater {
          model: root.sparkMax
          Rectangle {
            required property int index
            readonly property var p: index < root.sparks.length ? root.sparks[index] : null
            visible: p !== null && p.a > 0.02
            width: p ? p.s : 0
            height: width
            rotation: p ? p.r : 45
            x: p ? fade.lx(p.x) - width / 2 : 0
            y: p ? fade.ly(p.y) - height / 2 : 0
            color: Qt.alpha(Qt.lighter(root.fill, 1.7), p ? p.a : 0)
          }
        }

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
            border.color: Qt.alpha(Qt.lighter(root.fill, 1.3), p ? p.a : 0)
            x: p ? fade.lx(p.x) - width / 2 : 0
            y: p ? fade.ly(p.y) - height / 2 : 0
          }
        }

        // The pill, at rest and while it turns into the orb.
        PillBody {
          visible: win.isHome ? root.morph < 0.995 : root.drive && root.morph < 0.995 && win.orbHere
          ctrl: root
          cx: fade.lx(root.orbX)
          cy: fade.ly(root.orbY)
          opacity: 1 - root.morph
          scale: 1 - 0.55 * root.morph
        }

        // The orb.
        Orb {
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

import QtQuick
import QtQuick.Shapes
import qs.Commons

// The companion at rest: body, tight glow, face, listening rings and the
// working spark, drawn centred on (cx, cy) in the layer window's coordinates.
// Its outline comes from the configured character (Looks.js) and its colors
// from the palette; all of its expression comes from the controller's `look`.
Item {
  id: body

  property var ctrl: null
  property real cx: 0
  property real cy: 0

  readonly property string look: ctrl ? ctrl.look : "idle"
  readonly property var pal: ctrl ? ctrl.pal : ({ c1: "#A8FFF0", c2: "#2EE6C5", c3: "#0E9C8A", ink: "#062A26" })
  readonly property color ink: pal.ink
  readonly property var shape: ctrl ? ctrl.shape : null
  readonly property bool isDots: shape !== null && shape.name === "dots"
  readonly property bool live: visible && ctrl && ctrl.shown && !Style.reduceMotion

  // The mic level, smoothed so the bounce doesn't flutter.
  property real level: ctrl ? ctrl.level : 0
  property real smoothLevel: look === "listening" ? level : 0
  Behavior on smoothLevel { NumberAnimation { duration: 80 } }

  width: shape ? shape.w : 30
  height: shape ? shape.h : 46
  readonly property real ringR: Math.max(width, height) * 0.62

  // ---- motion -------------------------------------------------------------
  property real bobPhase: 0
  NumberAnimation on bobPhase {
    from: 0; to: 1; loops: Animation.Infinite; duration: 3200
    running: body.live
  }
  readonly property real bob: Math.sin(bobPhase * 2 * Math.PI) * (look === "listening" ? 0.8 : 2)

  // Hop: anticipation squash, stretch in the air, squash on landing.
  readonly property var hopPose: {
    var t = ctrl ? ctrl.hopT : 1
    if (t >= 1) return { y: 0, sx: 1, sy: 1 }
    if (t < 0.18) {
      var a = t / 0.18
      return { y: 0, sx: 1 + 0.12 * a, sy: 1 - 0.2 * a }
    }
    if (t < 0.82) {
      var u = (t - 0.18) / 0.64
      var e = 1 - Math.abs(2 * u - 1)
      return { y: -10 * 4 * u * (1 - u), sx: 1 - 0.09 * e, sy: 1 + 0.16 * e }
    }
    var w = (t - 0.82) / 0.18
    return { y: 0, sx: 1 + 0.14 * (1 - w), sy: 1 - 0.2 * (1 - w) }
  }
  readonly property real shakeX: ctrl && ctrl.shakeT < 1 ? Math.sin(ctrl.shakeT * 2 * Math.PI * 3) * 4 * (1 - ctrl.shakeT) : 0

  x: cx - width / 2 + shakeX
  y: cy - height / 2 + bob + hopPose.y - smoothLevel * 3

  // Tight glow: about 12 px past the body, fading out fast.
  Shape {
    id: glow
    readonly property real r: Math.max(body.width, body.height) / 2 + 12
    width: r * 2
    height: r * 2
    anchors.centerIn: parent
    scale: 1 + 0.12 * body.smoothLevel
    ShapePath {
      strokeColor: "transparent"
      fillGradient: RadialGradient {
        centerX: glow.r; centerY: glow.r; centerRadius: glow.r; focalX: glow.r; focalY: glow.r
        GradientStop { position: 0.0; color: Qt.alpha(body.pal.c2, 0.45) }
        GradientStop { position: 0.6; color: Qt.alpha(body.pal.c2, 0.22) }
        GradientStop { position: 1.0; color: Qt.alpha(body.pal.c2, 0) }
      }
      PathSvg { path: "M 0 0 L " + glow.width + " 0 L " + glow.width + " " + glow.height + " L 0 " + glow.height + " Z" }
    }
  }

  // Listening: two rings pulse outward from the body.
  Item {
    id: rings
    anchors.centerIn: parent
    width: 0; height: 0
    opacity: body.look === "listening" ? 1 : 0
    Behavior on opacity { NumberAnimation { duration: Style.duration(150); easing.type: Easing.OutCubic } }
    property real phase: 0
    NumberAnimation on phase {
      from: 0; to: 1; loops: Animation.Infinite; duration: 2000
      running: body.live && body.look === "listening"
    }
    Repeater {
      model: 2
      Rectangle {
        required property int index
        readonly property real t: (rings.phase + index * 0.5) % 1
        width: body.ringR * 2
        height: width
        radius: width / 2
        x: -width / 2
        y: -height / 2
        color: "transparent"
        border.width: 1.6
        border.color: body.pal.c2
        scale: body.live ? 0.8 + 0.4 * t + 0.1 * body.smoothLevel : 1
        opacity: body.live ? 0.7 * (1 - t) : (index === 0 ? 0.35 : 0)
      }
    }
  }

  // Working: a spark orbits the body (the dots character spins its own dots).
  Item {
    id: orbit
    anchors.centerIn: parent
    width: 0; height: 0
    visible: !body.isDots
    opacity: body.look === "thinking" ? 1 : 0
    Behavior on opacity { NumberAnimation { duration: Style.duration(150); easing.type: Easing.OutCubic } }
    RotationAnimation on rotation {
      from: 0; to: 360; loops: Animation.Infinite; duration: 1800
      running: body.live && body.look === "thinking"
    }
    Rectangle {
      width: 5; height: 5; radius: 2.5
      x: -width / 2; y: -body.ringR - height / 2
      color: body.pal.c1
    }
    Rectangle {
      width: 3; height: 3; radius: 1.5
      x: -width / 2; y: body.ringR - height / 2
      color: Qt.alpha(body.pal.c2, 0.7)
    }
  }

  Item {
    id: inner
    anchors.fill: parent
    rotation: body.look === "hearing" ? 4 : 0
    transform: Scale {
      origin.x: body.width / 2
      origin.y: body.height
      xScale: body.hopPose.sx * (1 + 0.05 * body.smoothLevel)
      yScale: body.hopPose.sy * (1 + 0.04 * body.smoothLevel)
    }
    Behavior on rotation { NumberAnimation { duration: Style.duration(180); easing.type: Easing.Bezier; easing.bezierCurve: Style.easeOut } }

    // Floating dots around the core (dots character only).
    Item {
      id: sats
      anchors.fill: parent
      visible: body.isDots
      property real phase: 0
      NumberAnimation on phase {
        from: 0; to: 1; loops: Animation.Infinite; duration: 2800
        running: body.live && body.isDots
      }
      RotationAnimation on rotation {
        from: 0; to: 360; loops: Animation.Infinite; duration: 1800
        running: body.live && body.isDots && body.look === "thinking"
        onRunningChanged: if (!running) sats.rotation = 0
      }
      Repeater {
        model: body.isDots ? body.shape.sats : []
        Rectangle {
          required property var modelData
          required property int index
          readonly property real wave: Math.sin((sats.phase + index * 0.13) * 2 * Math.PI)
          width: modelData.r * 2
          height: width
          radius: width / 2
          x: modelData.x - width / 2 + (body.look === "listening" ? 0 : wave)
          y: modelData.y - height / 2 + (body.look === "listening" ? 0 : -1.6 * wave)
          scale: body.look === "listening" ? 1 + 0.3 * Math.max(0, wave) + 0.3 * body.smoothLevel : 1
          color: modelData.c === 1 ? body.pal.c1 : (modelData.c === 2 ? body.pal.c2 : body.pal.c3)
        }
      }
    }

    // The body.
    Shape {
      anchors.fill: parent
      preferredRendererType: Shape.CurveRenderer
      ShapePath {
        strokeColor: "transparent"
        fillGradient: LinearGradient {
          x1: 0; y1: 0; x2: body.width; y2: body.height
          GradientStop { position: 0.0; color: body.pal.c1 }
          GradientStop { position: 0.55; color: body.pal.c2 }
          GradientStop { position: 1.0; color: body.pal.c3 }
        }
        PathSvg { path: body.shape ? body.shape.path : "" }
      }
    }

    // Highlight.
    Rectangle {
      readonly property var hl: body.shape ? body.shape.hl : [8, 12, 4, 7]
      width: hl[2] * 2
      height: hl[3] * 2
      radius: Math.min(width, height) / 2
      x: hl[0] - width / 2
      y: hl[1] - height / 2
      rotation: 25
      color: Qt.alpha("#ffffff", 0.28)
    }

    // Face.
    Item {
      id: face
      anchors.fill: parent

      readonly property real eyeY: body.shape ? body.shape.eyeY : 19
      readonly property real eyeDX: body.shape ? body.shape.eyeDX : 5
      readonly property real eyeW: body.shape ? body.shape.eyeW : 3.6
      readonly property real eyeH: body.shape ? body.shape.eyeH : 5
      readonly property real mouthY: body.shape ? body.shape.mouthY : 28
      readonly property real baseMouthW: body.shape ? body.shape.mouthW : 7

      property real blink: 1
      property real glance: 0
      readonly property bool squint: body.look === "happy"
      readonly property bool focused: body.look === "thinking"
      readonly property real eyeUp: body.look === "hearing" ? 1.6 : (body.look === "listening" ? 0.8 : 0)
      readonly property real eyeBig: body.look === "hearing" ? 1.22 : (body.look === "listening" ? 1.3 : 1)
      readonly property real eyeFlat: focused ? 0.45 : 1
      readonly property real curve: {
        switch (body.look) {
        case "happy": return 3.4
        case "error": return -2.4
        case "thinking": return 0
        case "hearing": return 1.3
        default: return 2.3
        }
      }
      readonly property real mouthW: {
        switch (body.look) {
        case "happy": return baseMouthW * 1.25
        case "error": return baseMouthW * 0.8
        case "thinking": return baseMouthW * 0.55
        default: return baseMouthW
        }
      }
      property real eyeUpS: eyeUp
      property real curveS: curve
      property real mouthWS: mouthW
      property real eyeBigS: eyeBig
      property real eyeFlatS: eyeFlat
      Behavior on eyeUpS { NumberAnimation { duration: Style.duration(140); easing.type: Easing.OutCubic } }
      Behavior on curveS { NumberAnimation { duration: Style.duration(140); easing.type: Easing.OutCubic } }
      Behavior on mouthWS { NumberAnimation { duration: Style.duration(140); easing.type: Easing.OutCubic } }
      Behavior on eyeBigS { NumberAnimation { duration: Style.duration(140); easing.type: Easing.OutCubic } }
      Behavior on eyeFlatS { NumberAnimation { duration: Style.duration(140); easing.type: Easing.OutCubic } }

      Timer {
        interval: 4000 + Math.random() * 3000
        repeat: true
        running: body.live
        onTriggered: {
          interval = 4000 + Math.random() * 3000
          blinkAnim.restart()
        }
      }
      SequentialAnimation {
        id: blinkAnim
        NumberAnimation { target: face; property: "blink"; to: 0.08; duration: Style.duration(70); easing.type: Easing.OutCubic }
        NumberAnimation { target: face; property: "blink"; to: 1; duration: Style.duration(110); easing.type: Easing.OutCubic }
      }

      // Eyes glance left and right while it works.
      SequentialAnimation {
        running: body.live && face.focused
        loops: Animation.Infinite
        onRunningChanged: if (!running) face.glance = 0
        NumberAnimation { target: face; property: "glance"; to: -1.4; duration: Style.duration(240); easing.type: Easing.OutCubic }
        PauseAnimation { duration: 520 }
        NumberAnimation { target: face; property: "glance"; to: 1.4; duration: Style.duration(300); easing.type: Easing.OutCubic }
        PauseAnimation { duration: 520 }
      }

      Repeater {
        model: 2
        Item {
          required property int index
          readonly property real side: index === 0 ? -1 : 1
          x: body.width / 2 + side * face.eyeDX + face.glance
          y: face.eyeY - face.eyeUpS

          // Open eye: an oval that squashes shut when blinking and flattens
          // while working. Listening makes it round with a glint.
          Rectangle {
            width: face.eyeW * face.eyeBigS
            height: Math.max(0.6, (body.look === "listening" ? width : face.eyeH * face.eyeBigS) * face.blink * face.eyeFlatS)
            radius: Math.min(width, height) / 2
            x: -width / 2
            y: -height / 2
            color: body.ink
            opacity: face.squint ? 0 : 1
            Behavior on opacity { NumberAnimation { duration: Style.duration(100) } }
            Rectangle {
              visible: body.look === "listening"
              width: parent.width * 0.34; height: width; radius: width / 2
              x: parent.width * 0.52; y: parent.height * 0.16
              color: "#ffffff"
            }
          }
          // Working: a short brow angled in, for focus.
          Shape {
            x: 0; y: -face.eyeH * 0.95
            opacity: face.focused ? 1 : 0
            Behavior on opacity { NumberAnimation { duration: Style.duration(120) } }
            ShapePath {
              strokeColor: body.ink
              strokeWidth: 1.3
              capStyle: ShapePath.RoundCap
              fillColor: "transparent"
              startX: side * face.eyeW * 0.9; startY: -0.9
              PathLine { x: -side * face.eyeW * 0.9; y: 0.6 }
            }
          }
          // Happy eye: ^
          Shape {
            x: -face.eyeW; y: -face.eyeH * 0.5
            opacity: face.squint ? 1 : 0
            Behavior on opacity { NumberAnimation { duration: Style.duration(100) } }
            ShapePath {
              strokeColor: body.ink
              strokeWidth: 1.5
              capStyle: ShapePath.RoundCap
              joinStyle: ShapePath.RoundJoin
              fillColor: "transparent"
              startX: 0.2 * face.eyeW; startY: face.eyeH * 0.8
              PathQuad { x: face.eyeW; y: face.eyeH * 0.25; controlX: 0.55 * face.eyeW; controlY: face.eyeH * 0.25 }
              PathQuad { x: 1.8 * face.eyeW; y: face.eyeH * 0.8; controlX: 1.45 * face.eyeW; controlY: face.eyeH * 0.25 }
            }
          }
        }
      }

      // Smile, flat line or frown: one quadratic.
      Shape {
        id: mouth
        x: body.width / 2
        y: face.mouthY - face.curveS * 0.5
        opacity: body.look === "listening" ? 0 : 1
        Behavior on opacity { NumberAnimation { duration: Style.duration(120) } }
        ShapePath {
          strokeColor: body.ink
          strokeWidth: 1.5
          capStyle: ShapePath.RoundCap
          fillColor: "transparent"
          startX: -face.mouthWS / 2; startY: 0
          PathQuad { x: face.mouthWS / 2; y: 0; controlX: 0; controlY: face.curveS * 2 }
        }
      }

      // Listening: a small open mouth that breathes with the voice.
      Rectangle {
        width: face.baseMouthW * 0.55 + body.smoothLevel * 2
        height: face.baseMouthW * 0.7 + body.smoothLevel * 3
        radius: Math.min(width, height) / 2
        x: body.width / 2 - width / 2
        y: face.mouthY - height / 2
        color: body.ink
        opacity: body.look === "listening" ? 1 : 0
        Behavior on opacity { NumberAnimation { duration: Style.duration(120) } }
      }
    }
  }
}

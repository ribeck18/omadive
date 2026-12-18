import QtQuick
import QtQuick.Shapes
import qs.Commons

// The pill itself: body, glow, face, sound-wave arcs and thinking dots, drawn
// centred on (cx, cy) in the layer window's own coordinates. All of its
// expression comes from the controller's `look`.
Item {
  id: body

  property var ctrl: null
  property real cx: 0
  property real cy: 0

  readonly property string look: ctrl ? ctrl.look : "idle"
  readonly property color fill: ctrl ? ctrl.fill : "#888888"
  readonly property color ink: ctrl ? ctrl.ink : "#101010"
  readonly property bool live: visible && ctrl && ctrl.shown && !Style.reduceMotion

  // The mic level, smoothed so the bounce doesn't flutter.
  property real level: ctrl ? ctrl.level : 0
  property real smoothLevel: look === "listening" ? level : 0
  Behavior on smoothLevel { NumberAnimation { duration: 80 } }

  width: look === "listening" ? 66 : 54
  height: 24
  Behavior on width { NumberAnimation { duration: Style.duration(180); easing.type: Easing.Bezier; easing.bezierCurve: Style.easeOut } }

  // ---- motion -------------------------------------------------------------
  property real bobPhase: 0
  NumberAnimation on bobPhase {
    from: 0; to: 1; loops: Animation.Infinite; duration: 3000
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

  // Soft glow in the pill colour.
  Item {
    id: glow
    width: 150
    height: 150
    anchors.centerIn: parent
    scale: 1
    transform: Scale { origin.x: 75; origin.y: 75; xScale: 0.95 + 0.25 * body.smoothLevel; yScale: 0.5 + 0.12 * body.smoothLevel }
    Shape {
      anchors.fill: parent
      ShapePath {
        strokeColor: "transparent"
        fillGradient: RadialGradient {
          centerX: 75; centerY: 75; centerRadius: 75; focalX: 75; focalY: 75
          GradientStop { position: 0.0; color: Qt.alpha(body.fill, 0.5) }
          GradientStop { position: 0.4; color: Qt.alpha(body.fill, 0.26) }
          GradientStop { position: 1.0; color: Qt.alpha(body.fill, 0) }
        }
        startX: 0; startY: 0
        PathLine { x: 150; y: 0 }
        PathLine { x: 150; y: 150 }
        PathLine { x: 0; y: 150 }
      }
    }
  }

  Item {
    id: inner
    anchors.fill: parent
    rotation: body.look === "hearing" ? 4 : (body.look === "listening" ? 2 : 0)
    transform: Scale {
      origin.x: body.width / 2
      origin.y: body.height
      xScale: body.hopPose.sx * (1 + 0.05 * body.smoothLevel)
      yScale: body.hopPose.sy * (1 + 0.04 * body.smoothLevel)
    }
    Behavior on rotation { NumberAnimation { duration: Style.duration(180); easing.type: Easing.Bezier; easing.bezierCurve: Style.easeOut } }

    Rectangle {
      anchors.fill: parent
      radius: height / 2
      gradient: Gradient {
        GradientStop { position: 0.0; color: Qt.lighter(body.fill, 1.14) }
        GradientStop { position: 1.0; color: body.fill }
      }
      border.width: 1
      border.color: Qt.alpha(Qt.lighter(body.fill, 1.4), 0.5)
    }

    // Sound-wave arcs on both sides, pulsing with the microphone.
    Repeater {
      model: 2
      Item {
        required property int index
        anchors.fill: parent
        rotation: index * 180
        opacity: body.look === "listening" ? 1 : 0
        Behavior on opacity { NumberAnimation { duration: Style.duration(150); easing.type: Easing.OutCubic } }
        Repeater {
          model: 2
          Shape {
            required property int index
            readonly property real r: 7 + index * 5 + body.smoothLevel * 2
            anchors.fill: parent
            opacity: index === 0 ? 0.35 + 0.65 * Math.min(1, body.smoothLevel * 1.6)
                                 : Math.max(0, Math.min(1, body.smoothLevel * 1.7 - 0.12))
            ShapePath {
              strokeColor: body.fill
              strokeWidth: 1.8
              capStyle: ShapePath.RoundCap
              fillColor: "transparent"
              PathAngleArc {
                centerX: body.width + 0.5 - 2
                centerY: body.height / 2
                radiusX: r
                radiusY: r
                startAngle: -42
                sweepAngle: 84
              }
            }
          }
        }
      }
    }

    // Face.
    Item {
      id: face
      anchors.centerIn: parent
      width: 40
      height: 24

      property real blink: 1
      property real glance: 0
      readonly property bool squint: body.look === "happy"
      readonly property real eyeUp: body.look === "hearing" ? 1.8 : (body.look === "listening" ? 0.8 : 0)
      readonly property real eyeBig: body.look === "hearing" ? 1.22 : 1
      readonly property real curve: {
        switch (body.look) {
        case "happy": return 3.4
        case "error": return -2.4
        case "thinking": return 0.2
        case "hearing": return 1.3
        default: return 2.3
        }
      }
      readonly property real mouthW: {
        switch (body.look) {
        case "happy": return 11
        case "error": return 7
        case "thinking": return 5.5
        default: return 9
        }
      }
      property real eyeUpS: eyeUp
      property real curveS: curve
      property real mouthWS: mouthW
      property real eyeBigS: eyeBig
      Behavior on eyeUpS { NumberAnimation { duration: Style.duration(140); easing.type: Easing.OutCubic } }
      Behavior on curveS { NumberAnimation { duration: Style.duration(140); easing.type: Easing.OutCubic } }
      Behavior on mouthWS { NumberAnimation { duration: Style.duration(140); easing.type: Easing.OutCubic } }
      Behavior on eyeBigS { NumberAnimation { duration: Style.duration(140); easing.type: Easing.OutCubic } }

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

      // Eyes glance left and right while thinking.
      SequentialAnimation {
        running: body.live && body.look === "thinking"
        loops: Animation.Infinite
        onRunningChanged: if (!running) face.glance = 0
        NumberAnimation { target: face; property: "glance"; to: -2.4; duration: Style.duration(240); easing.type: Easing.OutCubic }
        PauseAnimation { duration: 420 }
        NumberAnimation { target: face; property: "glance"; to: 2.4; duration: Style.duration(300); easing.type: Easing.OutCubic }
        PauseAnimation { duration: 420 }
      }

      Repeater {
        model: 2
        Item {
          required property int index
          readonly property real side: index === 0 ? -1 : 1
          x: face.width / 2 + side * 8.2 + face.glance
          y: face.height / 2 - 2.6 - face.eyeUpS

          // Open eye: a dot that squashes shut when blinking.
          Rectangle {
            width: 3.8 * face.eyeBigS
            height: 4.4 * face.eyeBigS * face.blink
            radius: Math.min(width, height) / 2
            x: -width / 2
            y: -height / 2
            color: body.ink
            opacity: face.squint ? 0 : 1
            Behavior on opacity { NumberAnimation { duration: Style.duration(100) } }
          }
          // Happy eye: ^
          Shape {
            x: -4; y: -3
            width: 8; height: 6
            opacity: face.squint ? 1 : 0
            Behavior on opacity { NumberAnimation { duration: Style.duration(100) } }
            ShapePath {
              strokeColor: body.ink
              strokeWidth: 1.7
              capStyle: ShapePath.RoundCap
              joinStyle: ShapePath.RoundJoin
              fillColor: "transparent"
              startX: 1; startY: 4.6
              PathQuad { x: 4; y: 1.4; controlX: 2.4; controlY: 1.6 }
              PathQuad { x: 7; y: 4.6; controlX: 5.6; controlY: 1.6 }
            }
          }
        }
      }

      // Smile, flat line or frown: one quadratic.
      Shape {
        id: mouth
        x: face.width / 2
        y: face.height / 2 + 4.6 - face.curveS * 0.5
        opacity: body.look === "listening" ? 0 : 1
        Behavior on opacity { NumberAnimation { duration: Style.duration(120) } }
        ShapePath {
          strokeColor: body.ink
          strokeWidth: 1.7
          capStyle: ShapePath.RoundCap
          fillColor: "transparent"
          startX: -face.mouthWS / 2; startY: 0
          PathQuad { x: face.mouthWS / 2; y: 0; controlX: 0; controlY: face.curveS * 2 }
        }
      }

      // Listening: a small open mouth that breathes with the voice.
      Rectangle {
        width: 5 + body.smoothLevel * 2.5
        height: 5.5 + body.smoothLevel * 3.5
        radius: Math.min(width, height) / 2
        x: face.width / 2 - width / 2
        y: face.height / 2 + 4.6 - height / 2 + 0.6
        color: "transparent"
        border.width: 1.7
        border.color: body.ink
        opacity: body.look === "listening" ? 1 : 0
        Behavior on opacity { NumberAnimation { duration: Style.duration(120) } }
      }
    }

    // Three bouncing dots while it thinks.
    Item {
      id: dots
      property real phase: 0
      anchors.horizontalCenter: parent.horizontalCenter
      y: -11
      opacity: body.look === "thinking" ? 1 : 0
      Behavior on opacity { NumberAnimation { duration: Style.duration(150); easing.type: Easing.OutCubic } }
      NumberAnimation on phase {
        from: 0; to: 1; loops: Animation.Infinite; duration: 900
        running: body.live && body.look === "thinking"
      }
      Repeater {
        model: 3
        Rectangle {
          required property int index
          width: 3.4
          height: 3.4
          radius: 1.7
          x: (index - 1) * 7 - width / 2
          y: -3.5 * Math.max(0, Math.sin((dots.phase - index * 0.13) * 2 * Math.PI))
          color: Qt.lighter(body.fill, 1.15)
        }
      }
    }
  }
}

import QtQuick
import Quickshell
import Quickshell.Wayland
import qs.Commons
import qs.Commons as Commons

// Drive-mode border: a thin glowing frame on every monitor's edge, shown while
// Omadive has control. Click-through, never takes the keyboard, and at most 6 px
// deep so the screenshots the agent takes of the screen stay readable.
Item {
  id: root

  property bool shown: false
  property string mode: "listening"
  property real level: 0

  readonly property int ring: 2          // px per ring, three rings = 6 px
  readonly property color glowColor: Commons.Color.accent
  readonly property var ringAlpha: [1.0, 0.5, 0.2]

  property real phase: 0
  readonly property real breath: 0.5 + 0.5 * Math.sin(phase * 2 * Math.PI)
  property real smoothLevel: level
  Behavior on smoothLevel { NumberAnimation { duration: 90 } }

  readonly property real intensity: {
    if (mode === "listening") return 0.55 + 0.45 * Math.min(1, smoothLevel * 1.6)
    if (mode === "acting") return 0.8 + 0.2 * breath
    return 0.5 + 0.4 * breath
  }

  NumberAnimation on phase {
    from: 0
    to: 1
    loops: Animation.Infinite
    duration: root.mode === "listening" ? 1600 : (root.mode === "acting" ? 2000 : 2600)
    running: root.shown && !Style.reduceMotion
  }

  Variants {
    model: Quickshell.screens

    PanelWindow {
      id: win
      required property var modelData
      screen: modelData

      visible: root.shown || fade.opacity > 0.01
      color: "transparent"
      anchors { top: true; bottom: true; left: true; right: true }
      exclusionMode: ExclusionMode.Ignore
      // An empty input region: every click and pointer move goes through.
      mask: Region {}
      WlrLayershell.layer: WlrLayer.Overlay
      WlrLayershell.keyboardFocus: WlrKeyboardFocus.None
      WlrLayershell.namespace: "omadive-glow"

      Item {
        id: fade
        anchors.fill: parent
        opacity: root.shown ? 1 : 0
        Behavior on opacity { NumberAnimation { duration: Style.duration(root.shown ? 180 : 120); easing.type: Easing.OutCubic } }

        Repeater {
          model: 3
          Rectangle {
            required property int index
            anchors.fill: parent
            anchors.margins: index * root.ring
            color: "transparent"
            border.width: root.ring
            border.color: Qt.alpha(root.glowColor, root.ringAlpha[index] * root.intensity)
          }
        }
      }
    }
  }
}

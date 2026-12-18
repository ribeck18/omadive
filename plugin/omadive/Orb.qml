import QtQuick
import QtQuick.Shapes
import qs.Commons

// The fairy: a bright core with a soft halo, centred exactly on (cx, cy) so it
// can stand in for the pointer. Squashes on clicks and pulses on key presses.
Item {
  id: orb

  property var ctrl: null
  property real cx: 0
  property real cy: 0

  readonly property color fill: ctrl ? ctrl.fill : "#888888"
  readonly property color ink: ctrl ? ctrl.ink : "#101010"

  width: 40
  height: 40
  x: cx - width / 2
  y: cy - height / 2

  // Click: squash flat then spring back. Key and other actions: a pulse.
  readonly property real click: ctrl && ctrl.clickT < 1 ? Math.sin(Math.PI * ctrl.clickT) * (1 - 0.4 * ctrl.clickT) : 0
  readonly property real pulse: ctrl && ctrl.hopT < 1 ? Math.sin(Math.PI * ctrl.hopT) : 0

  Item {
    anchors.fill: parent
    transform: Scale {
      origin.x: 20; origin.y: 20
      xScale: (1 + 0.45 * orb.click) * (1 + 0.45 * orb.pulse)
      yScale: (1 - 0.35 * orb.click) * (1 + 0.45 * orb.pulse)
    }

    // Halo, ~32 px across at its visible part.
    Shape {
      anchors.fill: parent
      ShapePath {
        strokeColor: "transparent"
        fillGradient: RadialGradient {
          centerX: 20; centerY: 20; centerRadius: 20; focalX: 20; focalY: 20
          GradientStop { position: 0.0; color: Qt.alpha(orb.fill, 0.85) }
          GradientStop { position: 0.3; color: Qt.alpha(orb.fill, 0.5) }
          GradientStop { position: 0.7; color: Qt.alpha(orb.fill, 0.12) }
          GradientStop { position: 1.0; color: Qt.alpha(orb.fill, 0) }
        }
        startX: 0; startY: 0
        PathLine { x: 40; y: 0 }
        PathLine { x: 40; y: 40 }
        PathLine { x: 0; y: 40 }
      }
    }

    // Core.
    Rectangle {
      width: 10; height: 10; radius: 5
      anchors.centerIn: parent
      color: Qt.lighter(orb.fill, 1.55)
      border.width: 1
      border.color: Qt.alpha(orb.fill, 0.9)
      Rectangle {
        width: 6; height: 6; radius: 3
        anchors.centerIn: parent
        color: Qt.lighter(orb.fill, 2.2)
      }
      // Tiny eyes.
      Repeater {
        model: 2
        Rectangle {
          required property int index
          width: 1.6; height: 2; radius: 0.8
          x: 5 + (index === 0 ? -2.3 : 2.3) - width / 2
          y: 4.4 - height / 2
          color: Qt.alpha(orb.ink, 0.7)
        }
      }
    }
  }
}

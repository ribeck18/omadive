import QtQuick
import QtQuick.Shapes
import qs.Commons

// The companion's drive-mode form: a real pointer in the character's style,
// with its click point exactly on (cx, cy) so it can stand in for the hidden
// cursor. Squashes on clicks and pulses on key presses.
Item {
  id: cur

  property var ctrl: null
  property real cx: 0
  property real cy: 0

  readonly property var pal: ctrl ? ctrl.pal : ({ c1: "#A8FFF0", c2: "#2EE6C5", c3: "#0E9C8A", ink: "#062A26" })
  readonly property var look: ctrl && ctrl.shape ? ctrl.shape.cursor : null
  readonly property string style: look ? look.style : "soft"

  // Pointer units to px: about 23 px tall, a normal cursor size.
  readonly property real unit: 1.15

  // The item's origin is the click point; scale() keeps it there.
  x: cx
  y: cy
  width: 0
  height: 0
  transformOrigin: Item.TopLeft

  // Click: squash toward the tip then spring back. Key and other actions: a pulse.
  readonly property real click: ctrl && ctrl.clickT < 1 ? Math.sin(Math.PI * ctrl.clickT) * (1 - 0.4 * ctrl.clickT) : 0
  readonly property real pulse: ctrl && ctrl.hopT < 1 ? Math.sin(Math.PI * ctrl.hopT) : 0

  // A small, tight glow behind the pointer.
  Shape {
    id: glow
    readonly property real r: 16
    x: 7 * cur.unit - r
    y: 10 * cur.unit - r
    width: r * 2
    height: r * 2
    ShapePath {
      strokeColor: "transparent"
      fillGradient: RadialGradient {
        centerX: glow.r; centerY: glow.r; centerRadius: glow.r; focalX: glow.r; focalY: glow.r
        GradientStop { position: 0.0; color: Qt.alpha(cur.pal.c2, 0.35) }
        GradientStop { position: 1.0; color: Qt.alpha(cur.pal.c2, 0) }
      }
      PathSvg { path: "M 0 0 L " + glow.width + " 0 L " + glow.width + " " + glow.height + " L 0 " + glow.height + " Z" }
    }
  }

  Item {
    id: art
    transform: Scale {
      xScale: cur.unit * (1 - 0.12 * cur.click) * (1 + 0.15 * cur.pulse)
      yScale: cur.unit * (1 - 0.12 * cur.click) * (1 + 0.15 * cur.pulse)
    }

    Shape {
      preferredRendererType: Shape.CurveRenderer

      // Soft (pill): a dark rounded outline under a rounded colored body.
      ShapePath {
        strokeColor: cur.style === "soft" ? cur.pal.ink : "transparent"
        strokeWidth: 4
        joinStyle: ShapePath.RoundJoin
        fillColor: cur.style === "soft" ? cur.pal.ink : "transparent"
        PathSvg { path: cur.look ? cur.look.path : "" }
      }
      ShapePath {
        strokeColor: cur.style === "soft" ? cur.pal.c2 : (cur.style === "outline" ? cur.pal.ink : "transparent")
        strokeWidth: cur.style === "soft" ? 2.6 : (cur.look && cur.look.stroke ? cur.look.stroke : 0.7)
        joinStyle: cur.style === "soft" ? ShapePath.RoundJoin : ShapePath.MiterJoin
        fillGradient: LinearGradient {
          x1: 0; y1: 0; x2: 12; y2: 20
          GradientStop { position: 0.0; color: cur.style === "dots" ? Qt.alpha(cur.pal.c1, 0.35) : cur.pal.c1 }
          GradientStop { position: 0.55; color: cur.style === "dots" ? Qt.alpha(cur.pal.c2, 0.35) : cur.pal.c2 }
          GradientStop { position: 1.0; color: cur.style === "dots" ? Qt.alpha(cur.pal.c3, 0.35) : cur.pal.c3 }
        }
        PathSvg { path: cur.look ? cur.look.path : "" }
      }
    }

    // Dots: the outline is a ring of small dots.
    Repeater {
      model: cur.style === "dots" && cur.look ? cur.look.dots : []
      Rectangle {
        required property var modelData
        width: modelData.r * 2
        height: width
        radius: width / 2
        x: modelData.x - width / 2
        y: modelData.y - height / 2
        color: modelData.c === 1 ? cur.pal.c1 : (modelData.c === 2 ? cur.pal.c2 : cur.pal.c3)
      }
    }

    // Tiny face.
    Repeater {
      model: cur.look ? cur.look.eyes : []
      Rectangle {
        required property var modelData
        width: cur.look.eyeR * 2
        height: width
        radius: cur.look.square ? 0 : width / 2
        x: modelData.x - width / 2
        y: modelData.y - height / 2
        color: cur.pal.ink
      }
    }
  }
}

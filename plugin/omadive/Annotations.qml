import QtQuick
import Quickshell
import Quickshell.Wayland
import qs.Commons
import qs.Commons as Commons
import "Looks.js" as Looks

// Temporary click-through screen annotations (line, arrow, box, circle) sent by
// the daemon in global logical Hyprland coordinates. Each monitor gets a
// transparent overlay window that stays unmapped unless at least one live
// annotation targets that monitor. Annotations expire automatically, clear on
// explicit clear events, and clear immediately if the daemon disconnects.
Item {
  id: root

  // The OmadiveClient.
  property var client: null

  readonly property bool online: client !== null && client.connected
  readonly property var pal: Looks.palette(client ? client.pillPalette : "")
  readonly property color accentColor: pal ? pal.c2 : Commons.Color.accent
  readonly property color brightColor: pal ? pal.c1 : Commons.Color.accent

  readonly property int maxItems: 16
  readonly property int defaultMs: 6000
  readonly property int maxMs: 30000
  readonly property int fadeWindowMs: 320

  property var items: []
  property int revision: 0
  property int _nextId: 0

  onOnlineChanged: {
    if (!online) clear("")
  }

  function clear(monitor) {
    const target = typeof monitor === "string" ? monitor : ""
    if (target === "") {
      sweepTimer.stop()
      if (items.length === 0) return
      items = []
      revision++
      return
    }
    const kept = []
    for (let i = 0; i < items.length; i++) {
      if (items[i].monitor !== target) kept.push(items[i])
    }
    if (kept.length !== items.length) {
      items = kept
      revision++
      scheduleSweep()
    }
  }

  function removeById(id) {
    if (!id) return
    const kept = []
    for (let i = 0; i < items.length; i++) {
      if (items[i].id !== id) kept.push(items[i])
    }
    if (kept.length !== items.length) {
      items = kept
      revision++
      scheduleSweep()
    }
  }

  function validCoord(v) {
    return typeof v === "number" && isFinite(v)
  }

  function handleAnnotation(ann) {
    if (!ann || typeof ann !== "object" || typeof ann.shape !== "string") return
    const shape = ann.shape.toLowerCase().trim()
    if (shape === "clear") {
      clear(typeof ann.monitor === "string" ? ann.monitor : "")
      return
    }
    if (shape === "expire") {
      removeById(typeof ann.id === "string" ? ann.id : "")
      return
    }
    if (shape !== "line" && shape !== "arrow" && shape !== "box" && shape !== "circle") return
    if (!validCoord(ann.x) || !validCoord(ann.y) || !validCoord(ann.end_x) || !validCoord(ann.end_y)) return

    const ms = (typeof ann.ms === "number" && isFinite(ann.ms) && ann.ms > 0)
      ? Math.min(maxMs, Math.max(1, Math.round(ann.ms)))
      : defaultMs
    const now = Date.now()
    const id = (typeof ann.id === "string" && ann.id !== "") ? ann.id : ("local-" + (++_nextId))
    const monitor = typeof ann.monitor === "string" ? ann.monitor : ""

    const next = []
    for (let i = 0; i < items.length; i++) {
      const cur = items[i]
      if (cur.expiresAt > now && cur.id !== id) next.push(cur)
    }
    next.push({
      id: id,
      monitor: monitor,
      shape: shape,
      x: ann.x,
      y: ann.y,
      endX: ann.end_x,
      endY: ann.end_y,
      expiresAt: now + ms
    })
    while (next.length > maxItems) next.shift()
    items = next
    revision++
    scheduleSweep()
  }

  function sweep() {
    const now = Date.now()
    const kept = []
    let fading = false
    let nextWake = 0
    for (let i = 0; i < items.length; i++) {
      const it = items[i]
      if (it.expiresAt <= now) continue
      kept.push(it)
      const wakeAt = Style.reduceMotion ? it.expiresAt : Math.max(now, it.expiresAt - fadeWindowMs)
      if (!Style.reduceMotion && now >= it.expiresAt - fadeWindowMs) {
        fading = true
      } else if (nextWake === 0 || wakeAt < nextWake) {
        nextWake = wakeAt
      }
    }
    const changed = kept.length !== items.length
    if (changed) items = kept
    if (changed || fading) revision++
    if (kept.length === 0) {
      sweepTimer.stop()
      return
    }
    sweepTimer.interval = fading ? 33 : Math.max(16, Math.min(60000, nextWake - now))
    sweepTimer.restart()
  }

  function scheduleSweep() {
    if (items.length === 0) {
      sweepTimer.stop()
      return
    }
    const now = Date.now()
    let fading = false
    let nextWake = 0
    for (let i = 0; i < items.length; i++) {
      const it = items[i]
      if (it.expiresAt <= now) {
        sweep()
        return
      }
      const wakeAt = Style.reduceMotion ? it.expiresAt : Math.max(now, it.expiresAt - fadeWindowMs)
      if (!Style.reduceMotion && now >= it.expiresAt - fadeWindowMs) {
        fading = true
      } else if (nextWake === 0 || wakeAt < nextWake) {
        nextWake = wakeAt
      }
    }
    sweepTimer.interval = fading ? 33 : Math.max(16, Math.min(60000, nextWake - now))
    sweepTimer.restart()
  }

  // Match each annotation strictly to its target monitor (by output name when
  // supplied, falling back to midpoint containment only when monitor is empty).
  function matchesScreen(item, scr) {
    if (!item || !scr) return false
    if (item.monitor !== "") return item.monitor === scr.name
    const mx = (item.x + item.endX) / 2
    const my = (item.y + item.endY) / 2
    return mx >= scr.x && mx < scr.x + scr.width && my >= scr.y && my < scr.y + scr.height
  }

  function itemsForScreen(scr) {
    const _dep = root.revision
    if (!root.online || !scr || root.items.length === 0) return []
    const now = Date.now()
    const out = []
    for (let i = 0; i < root.items.length; i++) {
      const it = root.items[i]
      if (it.expiresAt > now && matchesScreen(it, scr)) out.push(it)
    }
    return out
  }

  function rgbaCss(c, a) {
    return "rgba(" + Math.round(c.r * 255) + "," + Math.round(c.g * 255) + "," + Math.round(c.b * 255) + "," + a + ")"
  }

  Timer {
    id: sweepTimer
    repeat: false
    onTriggered: root.sweep()
  }

  Connections {
    target: root.client
    function onAnnotationReceived(ann) { root.handleAnnotation(ann) }
  }

  Variants {
    model: Quickshell.screens

    PanelWindow {
      id: win
      required property var modelData
      screen: modelData

      readonly property var screenItems: root.itemsForScreen(win.modelData)
      readonly property bool active: root.online && screenItems.length > 0

      visible: active
      color: "transparent"
      anchors { top: true; bottom: true; left: true; right: true }
      exclusionMode: ExclusionMode.Ignore
      // Empty input region: every click, scroll, and pointer move passes through.
      mask: Region {}
      WlrLayershell.layer: WlrLayer.Overlay
      WlrLayershell.keyboardFocus: WlrKeyboardFocus.None
      WlrLayershell.namespace: "omadive-annotations"

      onActiveChanged: if (active) canvas.requestPaint()

      Canvas {
        id: canvas
        anchors.fill: parent
        antialiasing: true

        onAvailableChanged: if (available && win.active) requestPaint()
        onWidthChanged: if (win.active) requestPaint()
        onHeightChanged: if (win.active) requestPaint()

        Connections {
          target: root
          function onRevisionChanged() { if (win.active) canvas.requestPaint() }
        }

        function drawRoundedRect(ctx, x, y, w, h, r) {
          const rad = Math.min(r, w / 2, h / 2)
          ctx.beginPath()
          ctx.moveTo(x + rad, y)
          ctx.lineTo(x + w - rad, y)
          ctx.arcTo(x + w, y, x + w, y + rad, rad)
          ctx.lineTo(x + w, y + h - rad)
          ctx.arcTo(x + w, y + h, x + w - rad, y + h, rad)
          ctx.lineTo(x + rad, y + h)
          ctx.arcTo(x, y + h, x, y + h - rad, rad)
          ctx.lineTo(x, y + rad)
          ctx.arcTo(x, y, x + rad, y, rad)
          ctx.closePath()
        }

        function drawEllipse(ctx, cx, cy, rx, ry) {
          ctx.save()
          ctx.translate(cx, cy)
          ctx.scale(rx, ry)
          ctx.beginPath()
          ctx.arc(0, 0, 1, 0, Math.PI * 2, false)
          ctx.restore()
        }

        onPaint: {
          const ctx = getContext("2d")
          ctx.clearRect(0, 0, width, height)
          const scr = win.modelData
          if (!win.active || !scr) return

          const list = win.screenItems
          const now = Date.now()
          const sx = scr.x
          const sy = scr.y
          const strokeCss = root.rgbaCss(root.accentColor, 1.0)
          const fillCss = root.rgbaCss(root.accentColor, 0.14)
          const brightCss = root.rgbaCss(root.brightColor, 1.0)
          const haloCss = "rgba(0,0,0,0.55)"

          for (let i = 0; i < list.length; i++) {
            const it = list[i]
            const rem = it.expiresAt - now
            if (rem <= 0) continue

            let alpha = 1.0
            if (!Style.reduceMotion && rem < root.fadeWindowMs) {
              alpha = Math.max(0, Math.min(1, rem / root.fadeWindowMs))
            }

            const x1 = it.x - sx
            const y1 = it.y - sy
            const x2 = it.endX - sx
            const y2 = it.endY - sy

            ctx.save()
            ctx.globalAlpha = alpha
            ctx.lineCap = "round"
            ctx.lineJoin = "round"

            if (it.shape === "line") {
              ctx.beginPath()
              ctx.moveTo(x1, y1)
              ctx.lineTo(x2, y2)
              ctx.strokeStyle = haloCss
              ctx.lineWidth = 7
              ctx.stroke()

              ctx.strokeStyle = strokeCss
              ctx.lineWidth = 3.5
              ctx.stroke()
            } else if (it.shape === "arrow") {
              const dx = x2 - x1
              const dy = y2 - y1
              const dist = Math.sqrt(dx * dx + dy * dy)
              if (dist < 2) {
                ctx.beginPath()
                ctx.arc(x2, y2, 7, 0, Math.PI * 2, false)
                ctx.fillStyle = haloCss
                ctx.fill()
                ctx.beginPath()
                ctx.arc(x2, y2, 4.5, 0, Math.PI * 2, false)
                ctx.fillStyle = strokeCss
                ctx.fill()
              } else {
                const angle = Math.atan2(dy, dx)
                const headLen = Math.min(20, Math.max(11, dist * 0.25))
                const headSpread = Math.PI / 6
                const shaftX2 = x2 - Math.cos(angle) * (headLen * 0.55)
                const shaftY2 = y2 - Math.sin(angle) * (headLen * 0.55)
                const wing1X = x2 - Math.cos(angle - headSpread) * headLen
                const wing1Y = y2 - Math.sin(angle - headSpread) * headLen
                const wing2X = x2 - Math.cos(angle + headSpread) * headLen
                const wing2Y = y2 - Math.sin(angle + headSpread) * headLen

                ctx.strokeStyle = haloCss
                ctx.lineWidth = 7
                ctx.beginPath()
                ctx.moveTo(x1, y1)
                ctx.lineTo(shaftX2, shaftY2)
                ctx.stroke()

                ctx.beginPath()
                ctx.moveTo(wing1X, wing1Y)
                ctx.lineTo(x2, y2)
                ctx.lineTo(wing2X, wing2Y)
                ctx.closePath()
                ctx.fillStyle = haloCss
                ctx.fill()
                ctx.lineWidth = 3
                ctx.stroke()

                ctx.strokeStyle = strokeCss
                ctx.lineWidth = 3.5
                ctx.beginPath()
                ctx.moveTo(x1, y1)
                ctx.lineTo(shaftX2, shaftY2)
                ctx.stroke()

                ctx.beginPath()
                ctx.moveTo(wing1X, wing1Y)
                ctx.lineTo(x2, y2)
                ctx.lineTo(wing2X, wing2Y)
                ctx.closePath()
                ctx.fillStyle = brightCss
                ctx.fill()
                ctx.strokeStyle = strokeCss
                ctx.lineWidth = 1.5
                ctx.stroke()
              }
            } else if (it.shape === "box") {
              const bx = Math.min(x1, x2)
              const by = Math.min(y1, y2)
              const bw = Math.max(4, Math.abs(x2 - x1))
              const bh = Math.max(4, Math.abs(y2 - y1))
              drawRoundedRect(ctx, bx, by, bw, bh, 8)
              ctx.fillStyle = fillCss
              ctx.fill()
              ctx.strokeStyle = haloCss
              ctx.lineWidth = 6.5
              ctx.stroke()
              ctx.strokeStyle = strokeCss
              ctx.lineWidth = 3.5
              ctx.stroke()
            } else if (it.shape === "circle") {
              const cx = (x1 + x2) / 2
              const cy = (y1 + y2) / 2
              let rx = Math.abs(x2 - x1) / 2
              let ry = Math.abs(y2 - y1) / 2
              if (rx < 3 && ry < 3) {
                rx = 14
                ry = 14
              } else {
                rx = Math.max(3, rx)
                ry = Math.max(3, ry)
              }
              drawEllipse(ctx, cx, cy, rx, ry)
              ctx.fillStyle = fillCss
              ctx.fill()
              ctx.strokeStyle = haloCss
              ctx.lineWidth = 6.5
              ctx.stroke()
              ctx.strokeStyle = strokeCss
              ctx.lineWidth = 3.5
              ctx.stroke()
            }

            ctx.restore()
          }
        }
      }
    }
  }
}

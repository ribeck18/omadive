import QtQuick
import Quickshell
import Quickshell.Hyprland
import Quickshell.Wayland
import qs.Commons
import qs.Commons as Commons
import qs.Ui

// The agent's message, top centre of the focused monitor. Hides itself after
// holdMs; the pointer over the card pauses the countdown, a click dismisses.
Item {
  id: root

  property string text: ""
  property bool shown: false
  property int holdMs: 8000
  property real progress: 1
  property var targetScreen: null

  function pickScreen() {
    var name = Hyprland.focusedMonitor ? Hyprland.focusedMonitor.name : ""
    var screens = Quickshell.screens
    var chosen = screens.length > 0 ? screens[0] : null
    for (var i = 0; i < screens.length; i++) {
      if (screens[i].name === name) { chosen = screens[i]; break }
    }
    targetScreen = chosen
  }

  function show(message) {
    var body = String(message || "").trim()
    if (body === "") return
    text = body.length > 600 ? body.slice(0, 600) + "…" : body
    pickScreen()
    progress = 1
    shown = true
    countdown.restart()
  }

  function hide() {
    countdown.stop()
    shown = false
  }

  NumberAnimation {
    id: countdown
    target: root
    property: "progress"
    from: 1
    to: 0
    duration: root.holdMs
    paused: area.containsMouse
    onFinished: root.hide()
  }

  PanelWindow {
    id: win
    screen: root.targetScreen
    visible: root.shown || card.opacity > 0.01
    color: "transparent"
    anchors { top: true }
    margins { top: Style.gapsOut }
    implicitWidth: card.width
    implicitHeight: card.height
    exclusionMode: ExclusionMode.Normal
    WlrLayershell.layer: WlrLayer.Overlay
    WlrLayershell.keyboardFocus: WlrKeyboardFocus.None
    WlrLayershell.namespace: "omadive-reply"

    BorderSurface {
      id: card
      width: Math.min(Style.space(420), (win.screen ? win.screen.width : 800) - Style.gapsOut * 2)
      height: body.implicitHeight + contentTopInset + contentBottomInset
      radius: Style.cornerRadius
      color: Commons.Color.notifications.background
      borderSpec: Border.surfaceSpec("notifications", "border", Commons.Color.notifications.border, Math.max(1, Style.space(2)))
      padding: Style.space(12)
      clip: true

      opacity: root.shown ? 1 : 0
      scale: root.shown ? 1 : 0.97
      transformOrigin: Item.Top
      Behavior on opacity { NumberAnimation { duration: Style.duration(root.shown ? 180 : 120); easing.type: Easing.OutCubic } }
      Behavior on scale {
        NumberAnimation { duration: Style.duration(180); easing.type: Easing.Bezier; easing.bezierCurve: Style.easeOut }
      }

      Column {
        id: body
        x: card.contentLeftInset
        y: card.contentTopInset
        width: card.width - card.contentLeftInset - card.contentRightInset
        spacing: Style.space(4)

        Text {
          textFormat: Text.PlainText
          text: "Omadive"
          color: Commons.Color.accent
          font.family: Style.font.family
          font.pixelSize: Style.font.caption
          font.bold: true
        }
        Text {
          textFormat: Text.PlainText
          width: parent.width
          text: root.text
          wrapMode: Text.Wrap
          maximumLineCount: 10
          elide: Text.ElideRight
          color: Commons.Color.notifications.text
          font.family: Style.font.family
          font.pixelSize: Style.font.body
        }
      }

      Rectangle {
        anchors { left: parent.left; bottom: parent.bottom }
        height: Math.max(1, Style.space(2))
        width: parent.width * root.progress
        color: Commons.Color.notifications.countdown
      }

      MouseArea {
        id: area
        anchors.fill: parent
        hoverEnabled: true
        onClicked: root.hide()
      }
    }
  }
}

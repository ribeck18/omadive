import QtQuick
import Quickshell
import Quickshell.Wayland
import qs.Commons
import qs.Commons as Commons
import qs.Ui

// Typed command bar. Summoned from a Hyprland bind with
//   omarchy-shell shell toggle omadive.panel
// Enter sends {"v":1,"cmd":"ask","text":...} to the daemon, Esc closes.
Item {
  id: root

  // Injected by omarchy-shell.
  property string omarchyPath: Quickshell.env("OMARCHY_PATH")
  property var shell: null
  property var manifest: null
  property var service: null

  property bool opened: false

  Translations { id: strings; directory: Qt.resolvedUrl("i18n") }

  ClientLink {
    id: link
    shell: root.shell
    service: root.service
  }
  readonly property var omadive: link.client

  readonly property color background: Commons.Color.menu.background
  readonly property color foreground: Commons.Color.menu.text
  readonly property color scrim: Commons.Color.menu.scrim
  readonly property var borderSpec: Border.surfaceSpec("menu", "border", Commons.Color.menu.border, Math.max(1, Style.space(2)))

  function open(payloadJson) {
    input.text = ""
    root.opened = true
    Qt.callLater(function() { input.forceActiveFocus() })
  }

  function close() { root.opened = false }

  function dismiss() {
    root.opened = false
    if (root.shell && typeof root.shell.hide === "function")
      root.shell.hide((root.manifest && root.manifest.id) || "omadive.panel")
  }

  function toggle() {
    if (root.opened) root.dismiss()
    else root.open("{}")
  }

  function submit() {
    var text = input.text.trim()
    if (text === "") return
    if (!root.omadive.connected) return
    root.omadive.ask(text)
    root.dismiss()
  }

  OverlayWindow {
    id: panel
    shown: root.opened
    WlrLayershell.namespace: "omadive-command-bar"

    Rectangle {
      anchors.fill: parent
      color: root.scrim
    }

    MouseArea {
      anchors.fill: parent
      onClicked: root.dismiss()
    }

    BorderSurface {
      id: card
      width: Math.min(Style.space(560), panel.width - Style.gapsOut * 2)
      height: column.implicitHeight + contentTopInset + contentBottomInset
      x: Math.round((panel.width - width) / 2)
      y: Math.round(panel.height * 0.28)
      radius: Style.cornerRadius
      color: root.background
      borderSpec: root.borderSpec
      padding: Style.spacing.panelPadding

      MouseArea { anchors.fill: parent; onClicked: input.forceActiveFocus() }

      Column {
        id: column
        x: card.contentLeftInset
        y: card.contentTopInset
        width: card.width - card.contentLeftInset - card.contentRightInset
        spacing: Style.space(8)

        Item {
          width: parent.width
          height: Math.max(Style.space(34), Style.font.heading + Style.spacing.controlPaddingY * 2)

          Text {
            id: placeholder
            textFormat: Text.PlainText
            anchors.verticalCenter: parent.verticalCenter
            width: parent.width
            visible: input.text === "" && input.preeditText === ""
            text: strings.t("bar.placeholder")
            color: root.foreground
            opacity: 0.55
            font.family: Style.font.menuFamily
            font.pixelSize: Style.font.heading
            elide: Text.ElideRight
          }

          // A TextInput, so input-method text (fcitx5) reaches it.
          TextInput {
            id: input
            anchors.verticalCenter: parent.verticalCenter
            width: parent.width
            color: root.foreground
            selectionColor: Commons.Color.accent
            selectedTextColor: root.background
            font.family: Style.font.menuFamily
            font.pixelSize: Style.font.heading
            clip: true
            focus: true
            enabled: root.opened
            Keys.priority: Keys.BeforeItem
            Keys.onPressed: function(event) {
              if (event.key === Qt.Key_Escape) {
                root.dismiss()
                event.accepted = true
              }
            }
            onAccepted: root.submit()
          }
        }

        Row {
          width: parent.width
          spacing: Style.space(8)
          visible: !root.omadive.connected

          Text {
            textFormat: Text.PlainText
            anchors.verticalCenter: parent.verticalCenter
            text: strings.t("bar.offline")
            color: Commons.Color.urgent
            font.family: Style.font.menuFamily
            font.pixelSize: Style.font.body
          }
          Button {
            text: strings.t("bar.start")
            bordered: true
            foreground: root.foreground
            onClicked: root.omadive.startDaemon()
          }
        }

        Text {
          textFormat: Text.PlainText
          width: parent.width
          text: !root.omadive.connected ? strings.t("popup.offline.description")
            : root.omadive.state !== "idle" && root.omadive.transcript !== "" ? root.omadive.transcript : strings.t("bar.hint")
          color: root.foreground
          opacity: root.omadive.connected ? 0.5 : 0.8
          wrapMode: root.omadive.connected ? Text.NoWrap : Text.WordWrap
          elide: Text.ElideRight
          font.family: Style.font.menuFamily
          font.pixelSize: Style.font.caption
        }
      }
    }
  }
}

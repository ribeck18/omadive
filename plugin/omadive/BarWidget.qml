import QtQuick
import qs.Commons
import qs.Commons as Commons
import qs.Ui

// Omadive in the bar: one glyph for what Omadive is doing, and a card with the last
// transcript and reply, stream health, listening control, Stop, Start,
// and the estimated cost.
BarWidget {
  id: root
  moduleName: "omadive.panel"
  implicitWidth: button.implicitWidth
  implicitHeight: button.implicitHeight

  Translations { id: strings; directory: Qt.resolvedUrl("i18n") }

  ClientLink {
    id: link
    shell: root.bar ? root.bar.shell : null
  }
  readonly property var omadive: link.client

  // Preview hooks for `omarchy agent look plugin --set forceState=listening`.
  property string forceState: ""
  property real forceLevel: -1

  readonly property bool online: forceState !== "" ? forceState !== "offline" : omadive.connected
  // An idle daemon can be listening for speech, reconnecting or muted ("paused").
  // Daemon state "paused" means physical pointer takeover during a task, while
  // continuous listening may still be live.
  // Leave the actual daemon state alone so the glow still follows speech.
  readonly property string liveState: {
    if (forceState !== "") return forceState
    if (!omadive.connected) return "offline"
    if (direct && omadive.listeningEnabled && !omadive.streamConnected
        && (omadive.state === "idle" || omadive.state === "listening")) return "connecting"
    if (omadive.state === "paused")
      return omadive.listeningEnabled && (!direct || omadive.streamConnected)
        ? "pointer_paused_live" : "pointer_paused"
    if (omadive.state !== "idle" || !omadive.ready) return omadive.state
    if (!omadive.listeningEnabled) return "paused"
    return "listening"
  }
  readonly property real micLevel: forceLevel >= 0 ? forceLevel : omadive.level

  readonly property color baseColor: root.bar ? root.bar.barForeground : Commons.Color.foreground
  readonly property color dimColor: Qt.darker(baseColor, 1.7)
  readonly property color accentColor: Commons.Color.accent

  readonly property string glyph: {
    switch (liveState) {
    case "listening": return "\u{F036C}"           // md-microphone
    case "paused": return "\u{F036D}"              // md-microphone_off
    case "pointer_paused":
    case "pointer_paused_live": return "\u{F037D}" // md-mouse
    case "transcribing": return "\u{F006A}"        // md-autorenew
    case "thinking": return "\u{F09D1}"            // md-brain
    case "acting": return "\u{F0CFD}"              // md-cursor_default_click
    case "error": return "\u{F05D6}"               // md-alert_circle_outline
    default: return "\u{F167A}"                    // md-robot_outline
    }
  }

  property real pulse: 0
  readonly property real breath: 0.5 + 0.5 * Math.sin(pulse * 2 * Math.PI)
  readonly property bool animating: !Style.reduceMotion && visible
    && (liveState === "thinking" || liveState === "transcribing")

  NumberAnimation on pulse {
    from: 0
    to: 1
    loops: Animation.Infinite
    duration: 1800
    running: root.animating && root.liveState === "thinking"
  }

  readonly property color glyphColor: {
    switch (liveState) {
    case "listening": return Qt.alpha(accentColor, 0.65 + 0.35 * Math.min(1, micLevel * 1.6))
    case "pointer_paused_live": return accentColor
    case "pointer_paused": return baseColor
    case "transcribing": return accentColor
    case "thinking": return Qt.alpha(accentColor, 0.55 + 0.45 * breath)
    case "acting": return accentColor
    case "error": return Commons.Color.urgent
    default: return dimColor
    }
  }

  readonly property string stateLabel: strings.t("state." + liveState, strings.t("state.error"))
  readonly property string popupError: omadive.commandError || (liveState === "error" ? omadive.errorText.slice(0, 512) : "")
  // Never put arbitrary IPC strings in the shared tooltip.
  readonly property string providerName: {
    switch (omadive.provider) {
    case "openai": return "OpenAI"
    case "openrouter": return "OpenRouter"
    default: return ""
    }
  }
  readonly property string sttName: {
    if (omadive.provider !== "openrouter") return ""
    switch (omadive.stt) {
    case "inworld": return strings.t("stt.inworld")
    case "local": return strings.t("stt.local")
    case "deepgram": return strings.t("stt.deepgram")
    default: return ""
    }
  }
  // Legacy OpenRouter daemons set only always_on without mirroring always_live
  // or reporting stream_connected.
  readonly property bool legacyOpenRouter: omadive.provider === "openrouter"
    && omadive.alwaysOn && !omadive.alwaysLive && !omadive.streamConnected
  readonly property bool direct: omadive.provider === "openai"
    || (omadive.provider === "openrouter" && !legacyOpenRouter)
  readonly property string providerLabel: providerName !== "" && sttName !== ""
    ? strings.t("stream.providerStt").arg(providerName).arg(sttName) : providerName
  readonly property string streamLabel: {
    if (!direct) return providerLabel
    if (omadive.streamConnected)
      return strings.t("stream.connected").arg(providerLabel).arg(Commons.I18n.formatNumber(omadive.streamFPS, 1))
    return strings.t("stream.disconnected").arg(providerLabel)
  }
  readonly property string listenDescription: {
    if (omadive.provider === "openai") return strings.t("popup.listen.direct").arg(providerName)
    if (omadive.provider === "openrouter") {
      switch (omadive.stt) {
      case "inworld": return strings.t("popup.listen.direct").arg(providerName)
      case "local": return strings.t("popup.listen.local").arg(providerName)
      case "deepgram": return strings.t("popup.listen.deepgram").arg(providerName)
      default: return strings.t("popup.listen.openrouter")
      }
    }
    return strings.t("popup.listen.openrouter")
  }
  readonly property string notReadyLabel: omadive.provider === "openrouter"
    && (omadive.stt === "local" || legacyOpenRouter)
    ? strings.t("popup.notReady") : strings.t("popup.directNotReady")

  property bool popupOpen: false
  function close() { popupOpen = false }

  // The ring behind the glyph breathes with the microphone. It sits outside the
  // layout, so the widget's width never changes with the level.
  Rectangle {
    anchors.centerIn: parent
    width: button.height * (0.55 + 0.25 * root.micLevel)
    height: width
    radius: width / 2
    color: "transparent"
    border.width: 1
    border.color: Qt.alpha(root.accentColor, 0.5 * root.micLevel)
    visible: root.liveState === "listening" && root.micLevel > 0.02
    z: -1
  }

  WidgetButton {
    id: button
    anchors.fill: parent
    bar: root.bar
    text: root.glyph
    foreground: root.glyphColor
    active: root.liveState === "error" || root.popupError !== ""
    tooltipText: !root.online ? strings.t("tooltip.offline")
      : root.direct ? strings.t("tooltip.stream").arg(root.stateLabel).arg(root.streamLabel)
      : strings.t("tooltip.base").arg(root.stateLabel)
    onPressed: function(mouseButton) {
      if (mouseButton === Qt.RightButton) {
        if (root.online) root.omadive.stop()
        else root.omadive.startDaemon()
      } else {
        root.popupOpen = !root.popupOpen
      }
    }
    textRotation: spin.rotation

    // Constant motion, so linear.
    NumberAnimation {
      id: spin
      property real rotation: 0
      target: spin
      property: "rotation"
      from: 0
      to: 360
      loops: Animation.Infinite
      duration: 1100
      running: root.animating && root.liveState === "transcribing"
      onRunningChanged: if (!running) spin.rotation = 0
    }
  }

  // Keep a visible sharing indicator even when a still desktop sends 0 FPS.
  Rectangle {
    visible: root.online && root.direct && root.omadive.streamConnected
    anchors.top: button.top
    anchors.right: button.right
    anchors.margins: Style.space(3)
    width: Style.space(5)
    height: width
    radius: width / 2
    color: root.accentColor
  }

  Loader {
    active: root.bar !== null && root.bar !== undefined
    sourceComponent: PopupCard {
      anchorItem: root
      bar: root.bar
      owner: root
      open: root.popupOpen
      contentWidth: fittedContentWidth(Style.space(300))
      contentHeight: fittedContentHeight(column.implicitHeight)

      Column {
        id: column
        width: parent.width
        spacing: Style.space(8)

        Row {
          id: headerRow
          width: parent.width
          spacing: Style.space(8)
          Text {
            id: headerGlyph
            textFormat: Text.PlainText
            text: root.glyph
            color: root.liveState === "offline" ? root.dimColor
              : root.liveState === "pointer_paused" ? Commons.Color.popups.text
              : root.glyphColor
            font.family: root.bar ? root.bar.fontFamily : Style.font.family
            font.pixelSize: Style.font.iconLarge
          }
          Text {
            id: headerTitle
            textFormat: Text.PlainText
            text: "Omadive"
            color: Commons.Color.popups.text
            font.family: Style.font.family
            font.pixelSize: Style.font.subtitle
            font.bold: true
          }
          Text {
            textFormat: Text.PlainText
            width: Math.max(0, headerRow.width - headerGlyph.implicitWidth - headerTitle.implicitWidth - headerRow.spacing * 2)
            wrapMode: Text.Wrap
            text: root.online && !root.omadive.ready && root.forceState === "" && root.liveState !== "error"
              ? root.notReadyLabel : root.stateLabel
            color: Commons.Color.popups.text
            opacity: 0.7
            font.family: Style.font.family
            font.pixelSize: Style.font.body
          }
        }

        // Disconnected: say so and offer to start the daemon.
        Column {
          width: parent.width
          spacing: Style.space(8)
          visible: !root.online

          Text {
            textFormat: Text.PlainText
            width: parent.width
            wrapMode: Text.Wrap
            text: strings.t("popup.offline.description")
            color: Commons.Color.popups.text
            opacity: 0.8
            font.family: Style.font.family
            font.pixelSize: Style.font.body
          }
          Button {
            text: strings.t("popup.start")
            bordered: true
            foreground: Commons.Color.popups.text
            onClicked: { root.omadive.startDaemon(); root.close() }
          }
        }

        Column {
          width: parent.width
          spacing: Style.space(8)
          visible: root.online

          Text {
            textFormat: Text.PlainText
            visible: root.streamLabel !== ""
            width: parent.width
            wrapMode: Text.Wrap
            text: root.streamLabel
            color: root.omadive.streamConnected ? root.accentColor : Commons.Color.popups.text
            font.family: Style.font.family
            font.pixelSize: Style.font.body
          }

          Text {
            textFormat: Text.PlainText
            visible: text !== ""
            width: parent.width
            wrapMode: Text.Wrap
            maximumLineCount: 3
            elide: Text.ElideRight
            text: root.popupError
            color: Commons.Color.urgent
            font.family: Style.font.family
            font.pixelSize: Style.font.body
          }

          Column {
            width: parent.width
            spacing: Style.space(2)
            Text {
              textFormat: Text.PlainText
              text: strings.t("popup.transcript")
              color: Commons.Color.popups.text
              opacity: 0.6
              font.family: Style.font.family
              font.pixelSize: Style.font.caption
            }
            Text {
              textFormat: Text.PlainText
              width: parent.width
              wrapMode: Text.Wrap
              maximumLineCount: 3
              elide: Text.ElideRight
              text: root.omadive.transcript !== "" ? root.omadive.transcript : strings.t("popup.nothingYet")
              color: Commons.Color.popups.text
              font.family: Style.font.family
              font.pixelSize: Style.font.body
            }
          }

          Column {
            width: parent.width
            spacing: Style.space(2)
            Text {
              textFormat: Text.PlainText
              text: strings.t("popup.reply")
              color: Commons.Color.popups.text
              opacity: 0.6
              font.family: Style.font.family
              font.pixelSize: Style.font.caption
            }
            Text {
              textFormat: Text.PlainText
              width: parent.width
              wrapMode: Text.Wrap
              maximumLineCount: 5
              elide: Text.ElideRight
              text: root.omadive.reply !== "" ? root.omadive.reply : strings.t("popup.nothingYet")
              color: Commons.Color.popups.text
              font.family: Style.font.family
              font.pixelSize: Style.font.body
            }
          }

          Toggle {
            width: parent.width
            label: strings.t("popup.listen")
            description: root.listenDescription
            checked: root.omadive.listeningEnabled
            foreground: Commons.Color.popups.text
            onClicked: root.omadive.setLive(!root.omadive.listeningEnabled)
          }

          Row {
            spacing: Style.space(8)
            Button {
              text: strings.t("popup.stop")
              iconText: "\u{F04DB}"
              bordered: true
              foreground: Commons.Color.popups.text
              onClicked: root.omadive.stop()
            }
            Button {
              text: strings.t("popup.commandBar")
              iconText: "\u{F030C}"
              bordered: true
              foreground: Commons.Color.popups.text
              onClicked: {
                root.close()
                if (root.bar && root.bar.shell) root.bar.shell.summon("omadive.panel", "{}")
              }
            }
          }

          // Last, so a short screen never pushes the controls out of reach.
          UsageView {
            width: parent.width
            visible: root.omadive.provider === "openai" && !!root.omadive.usage
            usage: root.omadive.usage
            catalog: strings
          }
        }
      }
    }
  }
}

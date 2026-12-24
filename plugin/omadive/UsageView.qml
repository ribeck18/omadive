import QtQuick
import qs.Commons
import qs.Commons as Commons
import qs.Ui

// Estimated OpenAI cost under the popup's controls. The daemon does the
// accounting. Its strings only select labels here and are never displayed.
Column {
  id: root
  required property var usage
  required property var catalog
  readonly property var u: usage || ({})
  // Charges are missing, so every total is a lower bound.
  readonly property bool partial: u.incomplete === true || u.missing > 0
  readonly property string dash: "—"
  spacing: Style.space(4)

  function valid(n) { return typeof n === "number" && isFinite(n) && n >= 0 }

  function dollars(n) {
    if (!valid(n) || (n === 0 && partial)) return dash
    const text = n > 0 && n < 0.01 ? catalog.t("usage.under").arg(Commons.I18n.formatNumber(0.01, 2))
      : catalog.t("usage.usd").arg(Commons.I18n.formatNumber(n, 2))
    return partial && n >= 0.01 ? catalog.t("usage.atLeast").arg(text) : text
  }

  readonly property string rate: u.active_seconds > 0 ? dollars(u.active_per_min) : dash
  readonly property string cached: valid(u.cached_tokens) && u.input_tokens > 0 && u.cached_tokens <= u.input_tokens
    ? catalog.t("usage.percent").arg(Commons.I18n.formatNumber(Math.floor(u.cached_tokens / u.input_tokens * 100), 0)) : dash
  readonly property string mode: {
    const parts = []
    if (["none", "minimal", "low", "medium", "high", "xhigh"].includes(u.effort)) parts.push(catalog.t("usage.effort." + u.effort))
    if (["default", "standard", "fast", "priority", "flex", "auto", "scale"].includes(u.tier)) parts.push(catalog.t("usage.tier." + u.tier))
    return parts.join(" · ")
  }

  component Label: Text {
    textFormat: Text.PlainText
    color: Commons.Color.popups.text
    font.family: Style.font.family
    font.pixelSize: Style.font.caption
    elide: Text.ElideRight
  }

  PanelSeparator { foreground: Commons.Color.popups.text }

  Row {
    width: parent.width
    Column {
      width: parent.width * 0.65
      Label {
        width: parent.width
        text: root.rate
        color: Commons.Color.accent
        font.pixelSize: Style.font.subtitle
        font.bold: true
      }
      Label {
        width: parent.width
        text: root.catalog.t(root.partial ? "usage.ratePartial" : "usage.rate")
        opacity: 0.7
      }
    }
    Column {
      width: parent.width * 0.35
      Label {
        width: parent.width
        horizontalAlignment: Text.AlignRight
        text: root.dollars(root.u.session_usd)
        font.pixelSize: Style.font.subtitle
        font.bold: true
      }
      Label {
        width: parent.width
        horizontalAlignment: Text.AlignRight
        text: root.catalog.t("usage.session")
        opacity: 0.7
      }
    }
  }

  // The effort and tier move to a second line when they don't fit.
  Flow {
    width: parent.width
    spacing: Style.space(10)
    opacity: 0.7
    Label {
      text: root.catalog.t("usage.canceled").arg(root.dollars(root.u.canceled_usd))
        + " · " + root.catalog.t("usage.cached").arg(root.cached)
    }
    Label {
      visible: text !== ""
      text: root.mode
    }
  }
}

import QtQuick

// The plugin's single instance: owns the connection to the JAC daemon and the
// windows that belong to the desktop rather than to a bar (the drive-mode glow,
// the reply card and the floating pill). The bar widget and the command bar read `client`.
Item {
  id: root

  // Injected by omarchy-shell.
  property var shell: null
  property var manifest: null

  readonly property alias client: jac

  JacClient {
    id: jac
    onReplyReceived: function(text) { card.show(text) }
  }

  Glow {
    shown: jac.driving
    mode: jac.state
    level: jac.level
  }

  ReplyCard { id: card }

  Pill { client: jac }
}

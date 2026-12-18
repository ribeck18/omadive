import QtQuick

// Gives a component the plugin's one Omadive connection. The service owns it; a
// bar widget or panel finds the service through its scoped shell. Until that
// resolves, or where there is no shell at all (the look tool, offscreen tests),
// a client of its own keeps the component working.
Item {
  id: link

  property var shell: null
  property var service: null
  property string serviceId: "omadive.panel"

  property var _resolved: null
  readonly property var _svc: service || _resolved
  readonly property var client: _svc && _svc.client ? _svc.client : local

  function resolve() {
    if (service || !shell || typeof shell.serviceFor !== "function") return
    var found = shell.serviceFor(serviceId)
    if (found && found !== _resolved) _resolved = found
  }

  onShellChanged: resolve()
  Component.onCompleted: resolve()

  Timer {
    interval: 1000
    repeat: true
    running: !link._svc && !!link.shell
    onTriggered: link.resolve()
  }

  OmadiveClient {
    id: local
    autoConnect: !link._svc
  }
}

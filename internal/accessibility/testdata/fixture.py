"""Small AT-SPI application on the test's private bus."""
import sys
import dbus.service
from dbus.mainloop.glib import DBusGMainLoop
from gi.repository import GLib

DBusGMainLoop(set_as_default=True)
bus = dbus.bus.BusConnection(sys.argv[1])
owner = bus.get_unique_name()
root = "/org/a11y/atspi/accessible/root"
accessible = "org.a11y.atspi.Accessible"
action = "org.a11y.atspi.Action"
visible = (1 << 30) | (1 << 25)


class Node(dbus.service.Object):
    def __init__(self, path, name):
        super().__init__(bus, path)
        self.name = name
        self.path = path

    @dbus.service.method(accessible, out_signature="a(so)")
    def GetChildren(self):
        return [(owner, "/active"), (owner, "/background")]

    @dbus.service.method(accessible, out_signature="au")
    def GetState(self):
        enabled = 0 if self.name == "Disabled" else (1 << 8) | (1 << 24)
        return [visible | enabled | (2 if self.path == "/active" else 0), 0]

    @dbus.service.method("org.a11y.atspi.Collection", in_signature="(aiia{ss}iaiiasib)uib", out_signature="a(so)")
    def GetMatches(self, rule, order, count, traverse):
        if rule[0][0] & (1 << 12):
            return []
        assert self.path == "/active" and rule[0][0] == visible
        return [(owner, node.path) for node in controls]

    @dbus.service.method("org.freedesktop.DBus.Properties", in_signature="ss", out_signature="v")
    def Get(self, interface, prop):
        return self.name

    @dbus.service.method(action, in_signature="i", out_signature="s")
    def GetName(self, index):
        if self.name == "Changed":
            self.name = "Renamed"
        return "press"

    @dbus.service.method(action, in_signature="i", out_signature="b")
    def DoAction(self, index):
        with open(sys.argv[2], "a") as log:
            print(self.name, file=log)
        return self.name != "Rejected"


windows = [Node(path, "") for path in (root, "/active", "/background")]
names = ("Compose", "Compose options", "Disabled", "Duplicate", "Duplicate", "Changed", "Rejected")
controls = [Node("/node" + str(i), name) for i, name in enumerate(names)]
print("ready", flush=True)
GLib.MainLoop().run()

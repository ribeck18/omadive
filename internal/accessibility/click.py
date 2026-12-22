"""One bounded AT-SPI lookup. The label arrives on stdin and never leaves this process."""
import sys
from urllib.parse import quote

UNAVAILABLE, NOT_FOUND, AMBIGUOUS, BLOCKED, ACTIVATION = range(10, 15)
try:
    import dbus
except ImportError:
    sys.exit(UNAVAILABLE)
try:
    bus = dbus.bus.BusConnection("unix:path=" + quote(sys.argv[1]))
except (dbus.DBusException, OSError):
    sys.exit(UNAVAILABLE)

# AT-SPI wire constants from atspi-constants.h and Collection.GetMatches.
ACTIVE, ENABLED, FOCUSED, SENSITIVE = 1 << 1, 1 << 8, 1 << 12, 1 << 24
VISIBLE = (1 << 30) | (1 << 25)  # VISIBLE and SHOWING
INVALID = (1 << 6) | (1 << 15) | (1 << 27)  # defunct, iconified, stale
ROLES = (7, 8, 35, 37, 43, 44, 45, 62, 88)  # checks, menus, tabs, buttons, links
ACCESSIBLE = "org.a11y.atspi.Accessible"
ROOT = "/org/a11y/atspi/accessible/root"
LIMIT = 256


def call(node, method, signature="", args=(), interface=ACCESSIBLE):
    return bus.call_blocking(*node, interface, method, signature, args, timeout=0.08)


def state(node):
    return call(node, "GetState")[0]


def matches(window, required, roles=(), limit=LIMIT):
    # Query inside one window in its owning process. Never walk the desktop.
    masks = [0] * 4
    for role in roles:
        masks[role // 32] |= 1 << (role % 32)
    rule = ([required, 0], 1, {}, 1, masks, 2 if roles else 1, [], 1, False)
    found = call(window, "GetMatches", "(aiia{ss}iaiiasib)uib",
                 (rule, 1, limit, True), "org.a11y.atspi.Collection")
    if any(owner != window[0] for owner, _ in found):
        sys.exit(BLOCKED)
    return found


def focused(window):
    flags = state(window)
    if flags & INVALID or flags & VISIBLE != VISIBLE:
        return False
    # Chromium exposes a focused descendant without ACTIVE on the frame.
    return bool(flags & ACTIVE or matches(window, FOCUSED | VISIBLE, limit=1))


def active_window(pid):
    windows = []
    for owner in bus.list_names():
        if not owner.startswith(":"):
            continue
        try:
            actual = call(("org.freedesktop.DBus", "/org/freedesktop/DBus"),
                          "GetConnectionUnixProcessID", "s", (owner,), "org.freedesktop.DBus")
        except dbus.DBusException:
            continue  # disconnected between ListNames and PID lookup
        if actual != pid:
            continue
        for window in call((owner, ROOT), "GetChildren"):
            if window[0] == owner and focused(window):
                windows.append(window)
    if not windows:
        sys.exit(UNAVAILABLE)
    if len(windows) != 1:
        sys.exit(AMBIGUOUS)
    return windows[0]


def normalized(text):
    return " ".join(text.split()).casefold()


def name(node):
    return normalized(call(node, "Get", "ss", (ACCESSIBLE, "Name"),
                           "org.freedesktop.DBus.Properties"))


def lookup(pid, label):
    window = active_window(pid)
    controls = matches(window, VISIBLE, ROLES)
    if len(controls) >= LIMIT:
        sys.exit(BLOCKED)  # unknown uniqueness after truncation
    found = [node for node in controls if name(node) == label]
    if not found:
        sys.exit(NOT_FOUND)
    if len(found) != 1:
        sys.exit(AMBIGUOUS)
    node = found[0]
    verb = call(node, "GetName", "i", (0,), "org.a11y.atspi.Action")
    if verb.casefold() not in ("click", "press", "activate", "dodefault"):
        sys.exit(BLOCKED)
    flags = state(node)
    required = VISIBLE | ENABLED | SENSITIVE
    if flags & INVALID or flags & required != required or name(node) != label or not focused(window):
        sys.exit(BLOCKED)
    return node


try:
    target = lookup(int(sys.argv[2]), normalized(sys.stdin.read()))
except dbus.DBusException as err:
    if err.get_dbus_name() in ("org.freedesktop.DBus.Error.UnknownMethod",
                               "org.freedesktop.DBus.Error.UnknownInterface"):
        sys.exit(UNAVAILABLE)
    sys.exit(BLOCKED)

# From here on, no error can allow a second click.
try:
    if not call(target, "DoAction", "i", (0,), "org.a11y.atspi.Action"):
        sys.exit(ACTIVATION)
except dbus.DBusException:
    sys.exit(ACTIVATION)

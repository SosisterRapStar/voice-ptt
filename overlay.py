#!/usr/bin/env python3
"""Recording indicator for voice-ptt.

A small undecorated panel that tracks the mouse pointer while the push-to-talk
key is held, showing elapsed time and a live level meter, then a spinner while
the audio is transcribed. Driven by voice-ptt over stdin, one command per line:

    REC <lang>      show the panel at the pointer and start the timer
    LEVEL <0..1>    push one sample onto the level meter
    BUSY            recording finished, transcription in progress
    HIDE            hide the panel

Debug it by hand:  printf 'REC ru\\nLEVEL 0.4\\n' | ./overlay.py

The window is a Gtk POPUP, which is override-redirect on X11 and therefore
never takes keyboard focus. That is essential: voice-ptt pastes by synthesizing
Ctrl+Shift+V, and any focus stolen here would send the paste to this panel
instead of the window the user is typing into. The input region is also emptied
so clicks pass straight through.
"""

import sys
import threading
import time
from collections import deque

import gi

# Both versions must be pinned before the first import: pulling in Gtk 3 alone
# lets Gdk resolve to 4.0 and the import then fails outright.
gi.require_version("Gtk", "3.0")
gi.require_version("Gdk", "3.0")
from gi.repository import Gdk, GLib, Gtk  # noqa: E402

try:
    import cairo
except ImportError:
    cairo = None

SPINNER = "⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏"
BLOCKS = " ▁▂▃▄▅▆▇█"
METER_WIDTH = 14
FRAME_MS = 80  # text/animation refresh
POSITION_MS = 16  # pointer tracking; must be much faster to look attached
POINTER_OFFSET = (12, 12)

FG = "#ffffff"
FG_DIM = "#9aa0a6"

CSS = b"""
#panel {
    background-color: rgba(24, 24, 28, 0.92);
    border-radius: 10px;
    border: 1px solid rgba(255, 255, 255, 0.75);
}
#body {
    color: #ffffff;
    font-family: monospace;
    font-size: 13px;
    padding: 9px 13px;
}
"""


class Overlay:
    def __init__(self):
        self.state = "hidden"
        self.lang = ""
        self.frame = 0
        self.started = time.monotonic()
        self.levels = deque([0.0] * METER_WIDTH, maxlen=METER_WIDTH)

        self.window = Gtk.Window(type=Gtk.WindowType.POPUP)
        self.window.set_name("panel")
        self.window.set_app_paintable(True)
        self.window.set_accept_focus(False)
        self.window.set_focus_on_map(False)
        self.window.set_keep_above(True)

        screen = self.window.get_screen()
        visual = screen.get_rgba_visual()
        if visual is not None:
            self.window.set_visual(visual)

        self.label = Gtk.Label()
        self.label.set_name("body")
        self.label.set_use_markup(True)
        self.window.add(self.label)

        provider = Gtk.CssProvider()
        provider.load_from_data(CSS)
        Gtk.StyleContext.add_provider_for_screen(
            screen, provider, Gtk.STYLE_PROVIDER_PRIORITY_APPLICATION
        )

        self.window.connect("realize", self._on_realize)
        # Position is tracked on its own, much faster timer. Tying it to the
        # animation frame made the panel lag visibly behind the pointer.
        GLib.timeout_add(FRAME_MS, self._tick)
        GLib.timeout_add(POSITION_MS, self._follow)

    def _follow(self):
        if self.state != "hidden":
            self._position_at_pointer()
        return True

    def _on_realize(self, widget):
        # Empty input region: the panel is decorative and must never swallow a
        # click meant for the window underneath it.
        if cairo is not None:
            widget.get_window().input_shape_combine_region(cairo.Region(), 0, 0)

    def _position_at_pointer(self):
        display = Gdk.Display.get_default()
        seat = display.get_default_seat()
        _screen, px, py = seat.get_pointer().get_position()

        width, height = self.window.get_size()
        x = px + POINTER_OFFSET[0]
        y = py + POINTER_OFFSET[1]

        monitor = display.get_monitor_at_point(px, py)
        if monitor is not None:
            geo = monitor.get_geometry()
            x = min(x, geo.x + geo.width - width - 8)
            y = min(y, geo.y + geo.height - height - 8)
            x = max(x, geo.x + 8)
            y = max(y, geo.y + 8)
        self.window.move(x, y)

    def _meter(self):
        out = []
        for lvl in self.levels:
            # Square root compresses the range: speech peaks sit well below 1.0
            # and a linear meter would barely move.
            idx = int(min(1.0, max(0.0, lvl)) ** 0.5 * (len(BLOCKS) - 1) + 0.5)
            out.append(BLOCKS[idx])
        return "".join(out)

    def _tick(self):
        if self.state == "hidden":
            return True

        self.frame = (self.frame + 1) % len(SPINNER)
        spin = SPINNER[self.frame]

        if self.state == "rec":
            mins, secs = divmod(int(time.monotonic() - self.started), 60)
            markup = (
                f'<span foreground="{FG}">●</span> '
                f'<span foreground="{FG_DIM}">{mins}:{secs:02d}</span>  '
                f'<span foreground="{FG}">{GLib.markup_escape_text(self._meter())}</span>'
            )
        else:
            markup = (
                f'<span foreground="{FG}">{spin}</span> '
                f'<span foreground="{FG_DIM}">распознаю…</span>'
            )

        self.label.set_markup(markup)
        return True

    def handle(self, line):
        parts = line.strip().split()
        if not parts:
            return False
        cmd = parts[0].upper()

        if cmd == "REC":
            self.lang = parts[1] if len(parts) > 1 else ""
            self.state = "rec"
            self.started = time.monotonic()
            self.levels = deque([0.0] * METER_WIDTH, maxlen=METER_WIDTH)
            self._tick()
            self.window.show_all()
            self._position_at_pointer()
        elif cmd == "LEVEL":
            try:
                self.levels.append(float(parts[1]))
            except (IndexError, ValueError):
                pass
        elif cmd == "BUSY":
            self.state = "busy"
            self._tick()
        elif cmd == "HIDE":
            self.state = "hidden"
            self.window.hide()
        elif cmd == "QUIT":
            Gtk.main_quit()
        return False


def read_stdin(overlay):
    for line in sys.stdin:
        GLib.idle_add(overlay.handle, line)
    # voice-ptt closed the pipe or died -- take the panel down with it.
    GLib.idle_add(Gtk.main_quit)


def main():
    overlay = Overlay()
    threading.Thread(target=read_stdin, args=(overlay,), daemon=True).start()
    Gtk.main()


if __name__ == "__main__":
    main()

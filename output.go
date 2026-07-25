package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// evdev codes for the keys we may need to synthesize with ydotool.
var pasteKeyCodes = map[string]int{
	"ctrl": keyLeftCtrl, "control": keyLeftCtrl,
	"shift": keyLeftShift,
	"alt":   keyLeftAlt,
	"super": keyLeftMeta, "meta": keyLeftMeta,
	"a": 30, "b": 48, "c": 46, "d": 32, "e": 18, "f": 33, "g": 34, "h": 35,
	"i": 23, "j": 36, "k": 37, "l": 38, "m": 50, "n": 49, "o": 24, "p": 25,
	"q": 16, "r": 19, "s": 31, "t": 20, "u": 22, "v": 47, "w": 17, "x": 45,
	"y": 21, "z": 44,
	"insert": 110,
}

// ydotool changed its `key` syntax incompatibly between 0.1.x and 1.x:
//
//	0.1.x:  ydotool key ctrl+shift+v          (key names joined by +)
//	1.x:    ydotool key 29:1 42:1 47:1 ...    (evdev code : press/release)
//
// Passing 1.x syntax to 0.1.x does not fail -- it types the first character of
// each argument, so "29:1 42:1 47:1 47:0 42:0 29:0" lands as "244442" in the
// focused window. Detect the dialect instead of assuming one.
func ydotoolUsesNameSyntax() bool {
	out, _ := exec.Command("ydotool", "key", "--help").CombinedOutput()
	return strings.Contains(string(out), "separated by plus")
}

// buildPasteCommand returns the arguments following "ydotool key" for this
// installation, validating the combo either way so a typo is caught at startup.
func buildPasteCommand(combo string) ([]string, string, error) {
	codes, err := buildPasteArgs(combo)
	if err != nil {
		return nil, "", err
	}
	if ydotoolUsesNameSyntax() {
		return []string{strings.ToLower(strings.TrimSpace(combo))}, "0.1.x name syntax", nil
	}
	return codes, "1.x keycode syntax", nil
}

// buildPasteArgs turns a combo like "ctrl+shift+v" into ydotool 1.x arguments:
// every key pressed in order, then released in reverse order.
func buildPasteArgs(combo string) ([]string, error) {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(combo)), "+")
	codes := make([]int, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		code, ok := pasteKeyCodes[p]
		if !ok {
			return nil, fmt.Errorf("unknown key %q in combo %q", p, combo)
		}
		codes = append(codes, code)
	}
	if len(codes) == 0 {
		return nil, fmt.Errorf("empty key combo")
	}

	args := make([]string, 0, len(codes)*2)
	for _, c := range codes {
		args = append(args, fmt.Sprintf("%d:1", c))
	}
	for i := len(codes) - 1; i >= 0; i-- {
		args = append(args, fmt.Sprintf("%d:0", codes[i]))
	}
	return args, nil
}

// clipboardBackend is one way of talking to the session's clipboard.
type clipboardBackend struct {
	name      string
	copyCmd   []string // receives the text on stdin
	pasteCmd  []string
	available func() bool
}

// Backends in priority order. GNOME runs on either display server depending on
// what was picked at the login screen, and wl-copy on X11 (or xclip on Wayland)
// fails at the moment of first use rather than at startup, so the choice is
// made once from the live environment instead of assumed.
var clipboardBackends = []clipboardBackend{
	{
		name:     "wl-copy",
		copyCmd:  []string{"wl-copy"},
		pasteCmd: []string{"wl-paste", "--no-newline"},
		available: func() bool {
			return os.Getenv("WAYLAND_DISPLAY") != "" && haveCmd("wl-copy")
		},
	},
	{
		name:     "xclip",
		copyCmd:  []string{"xclip", "-selection", "clipboard"},
		pasteCmd: []string{"xclip", "-selection", "clipboard", "-o"},
		available: func() bool {
			return os.Getenv("DISPLAY") != "" && haveCmd("xclip")
		},
	},
	{
		name:     "xsel",
		copyCmd:  []string{"xsel", "--clipboard", "--input"},
		pasteCmd: []string{"xsel", "--clipboard", "--output"},
		available: func() bool {
			return os.Getenv("DISPLAY") != "" && haveCmd("xsel")
		},
	},
}

func haveCmd(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// pickClipboard selects a backend for the current session, or reports what is
// missing. Called at startup so a misconfigured session fails immediately
// rather than after the first dictation.
func pickClipboard() (*clipboardBackend, error) {
	for i := range clipboardBackends {
		if clipboardBackends[i].available() {
			return &clipboardBackends[i], nil
		}
	}
	session := "unknown"
	switch {
	case os.Getenv("WAYLAND_DISPLAY") != "":
		session = "Wayland (install wl-clipboard)"
	case os.Getenv("DISPLAY") != "":
		session = "X11 (install xclip: sudo apt install xclip)"
	default:
		session = "no WAYLAND_DISPLAY or DISPLAY set — not running inside a graphical session"
	}
	return nil, fmt.Errorf("no usable clipboard tool: %s", session)
}

// copyToClipboard puts text on the clipboard. The text goes over stdin rather
// than argv so that leading dashes and newlines survive intact.
func (c *clipboardBackend) copyToClipboard(text string) error {
	cmd := exec.Command(c.copyCmd[0], c.copyCmd[1:]...)
	cmd.Stdin = strings.NewReader(text)
	// Stdout/Stderr are deliberately left nil (/dev/null). Both wl-copy and
	// xclip daemonize to keep owning the selection, and a captured pipe would
	// be inherited by that background child -- CombinedOutput would then block
	// until the clipboard is next replaced. Exit code is all we can use.
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", c.name, err)
	}
	return nil
}

// readClipboard returns the current clipboard text, or "" if it is empty or
// not text.
func (c *clipboardBackend) readClipboard() string {
	out, err := exec.Command(c.pasteCmd[0], c.pasteCmd[1:]...).Output()
	if err != nil {
		return ""
	}
	return string(out)
}

// sendPaste synthesizes the paste shortcut through /dev/uinput via ydotool.
func sendPaste(args []string) error {
	cmd := exec.Command("ydotool", append([]string{"key"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ydotool: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// notify shows a desktop notification. Failures are non-fatal: the daemon is
// still useful without a notification daemon reachable.
func notify(urgency, title, body string) {
	_ = exec.Command("notify-send",
		"-a", "voice-ptt",
		"-u", urgency,
		"-h", "string:x-canonical-private-synchronous:voice-ptt",
		title, body,
	).Run()
}

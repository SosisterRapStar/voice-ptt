package main

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Linux input event codes we care about (from <linux/input-event-codes.h>).
const (
	evKey = 0x01

	keyLeftCtrl   = 29
	keyRightCtrl  = 97
	keyLeftShift  = 42
	keyRightShift = 54
	keyLeftAlt    = 56
	keyRightAlt   = 100
	keyLeftMeta   = 125
	keyRightMeta  = 126
	keyCapsLock   = 58
	keyScrollLock = 70
	keyF13        = 183
	keyF14        = 184
	keyF15        = 185
)

var keyNames = map[string]uint16{
	"rightctrl":  keyRightCtrl,
	"leftctrl":   keyLeftCtrl,
	"rightshift": keyRightShift,
	"leftshift":  keyLeftShift,
	"rightalt":   keyRightAlt,
	"leftalt":    keyLeftAlt,
	"rightmeta":  keyRightMeta,
	"leftmeta":   keyLeftMeta,
	"capslock":   keyCapsLock,
	"scrolllock": keyScrollLock,
	"f13":        keyF13,
	"f14":        keyF14,
	"f15":        keyF15,
}

func lookupKey(name string) (uint16, error) {
	norm := strings.ToLower(strings.NewReplacer("_", "", "-", "", " ", "").Replace(name))
	norm = strings.TrimPrefix(norm, "key")
	if code, ok := keyNames[norm]; ok {
		return code, nil
	}
	names := make([]string, 0, len(keyNames))
	for n := range keyNames {
		names = append(names, n)
	}
	return 0, fmt.Errorf("unknown key %q (known: %s)", name, strings.Join(names, ", "))
}

// inputEvent mirrors struct input_event on 64-bit Linux (24 bytes).
type inputEvent struct {
	Sec   int64
	Usec  int64
	Type  uint16
	Code  uint16
	Value int32
}

const inputEventSize = 24

// keyAction reports a press or release of one of the watched keys.
type keyAction struct {
	code    uint16
	pressed bool
}

// findKeyboards returns every evdev node that the kernel exposes with a "kbd"
// handler. Device numbering is not stable across reboots and an external
// keyboard may appear at any time, so we watch all of them rather than pinning
// a single /dev/input/eventN. Nodes that cannot emit our key simply stay quiet.
func findKeyboards() ([]string, error) {
	f, err := os.Open("/proc/bus/input/devices")
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var paths []string
	seen := map[string]bool{}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "H: Handlers=") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "H: Handlers="))
		isKbd := false
		node := ""
		for _, fld := range fields {
			if fld == "kbd" {
				isKbd = true
			}
			if strings.HasPrefix(fld, "event") {
				node = "/dev/input/" + fld
			}
		}
		if isKbd && node != "" && !seen[node] {
			seen[node] = true
			paths = append(paths, node)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		// Fall back to the by-path symlink for the built-in AT keyboard.
		matches, _ := filepath.Glob("/dev/input/by-path/*-event-kbd")
		for _, m := range matches {
			if resolved, err := filepath.EvalSymlinks(m); err == nil && !seen[resolved] {
				seen[resolved] = true
				paths = append(paths, resolved)
			}
		}
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("no keyboard event devices found")
	}
	return paths, nil
}

// watchKeys opens the given evdev nodes and emits a keyAction for every press
// and release of any key in codes. Autorepeat events (value 2) are ignored so
// that holding a key produces exactly one press and one release.
func watchKeys(paths []string, codes map[uint16]bool, out chan<- keyAction, logf func(string, ...any)) error {
	opened := 0
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			logf("skipping %s: %v", path, err)
			continue
		}
		opened++
		go func(f *os.File, path string) {
			defer f.Close()
			buf := make([]byte, inputEventSize*32)
			for {
				n, err := f.Read(buf)
				if err != nil {
					if err != io.EOF {
						logf("read %s: %v", path, err)
					}
					return
				}
				for off := 0; off+inputEventSize <= n; off += inputEventSize {
					var ev inputEvent
					chunk := buf[off : off+inputEventSize]
					ev.Type = binary.LittleEndian.Uint16(chunk[16:18])
					ev.Code = binary.LittleEndian.Uint16(chunk[18:20])
					ev.Value = int32(binary.LittleEndian.Uint32(chunk[20:24]))

					if ev.Type != evKey || !codes[ev.Code] {
						continue
					}
					switch ev.Value {
					case 1:
						out <- keyAction{code: ev.Code, pressed: true}
					case 0:
						out <- keyAction{code: ev.Code, pressed: false}
					}
				}
			}
		}(f, path)
	}
	if opened == 0 {
		return fmt.Errorf("could not open any keyboard device (is the user in the 'input' group?)")
	}
	return nil
}

package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
)

// overlay drives the on-screen recording indicator (overlay.py) as a child
// process fed line-by-line over its stdin.
//
// Every send is best-effort. Messages go through a buffered channel drained by
// a dedicated goroutine, and are dropped when that buffer is full: a wedged or
// slow indicator must never stall recording or transcription. A disabled
// overlay (python missing, -overlay=false, process died) is a valid state, not
// an error -- dictation works fine without it.
type overlay struct {
	lines chan string
	stdin io.WriteCloser
	cmd   *exec.Cmd

	mu       sync.Mutex
	disabled bool
	warned   bool
}

// defaultOverlayPath looks for overlay.py next to the binary, so the systemd
// unit does not need to care about the working directory.
func defaultOverlayPath() string {
	exe, err := os.Executable()
	if err != nil {
		return "overlay.py"
	}
	return filepath.Join(filepath.Dir(exe), "overlay.py")
}

// startOverlay launches the indicator. It always returns a usable value; on
// failure the result is simply inert.
func startOverlay(path string) *overlay {
	o := &overlay{lines: make(chan string, 32)}

	if _, err := os.Stat(path); err != nil {
		log.Printf("overlay disabled: %v", err)
		o.disabled = true
		return o
	}

	cmd := exec.Command("python3", path)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		log.Printf("overlay disabled: %v", err)
		o.disabled = true
		return o
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		log.Printf("overlay disabled: %v", err)
		o.disabled = true
		return o
	}

	o.cmd, o.stdin = cmd, stdin
	go o.pump()
	log.Printf("overlay: %s", path)
	return o
}

// pump is the only writer to the child's stdin.
func (o *overlay) pump() {
	for line := range o.lines {
		if _, err := io.WriteString(o.stdin, line+"\n"); err != nil {
			o.markDisabled(err)
			return
		}
	}
}

func (o *overlay) markDisabled(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.disabled = true
	if !o.warned {
		o.warned = true
		log.Printf("overlay stopped, continuing without it: %v", err)
	}
}

func (o *overlay) off() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.disabled
}

// send queues a command, dropping it if the indicator is not keeping up.
func (o *overlay) send(format string, args ...any) {
	if o == nil || o.off() {
		return
	}
	select {
	case o.lines <- fmt.Sprintf(format, args...):
	default: // indicator is behind; a stale frame is not worth blocking for
	}
}

func (o *overlay) stop() {
	if o == nil || o.cmd == nil {
		return
	}
	o.send("QUIT")
	_ = o.stdin.Close()
	_ = o.cmd.Process.Kill()
	_, _ = o.cmd.Process.Wait()
}

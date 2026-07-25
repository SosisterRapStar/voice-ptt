// Command voice-ptt is a push-to-talk voice dictation daemon for Linux
// desktops, on either X11 or Wayland.
//
// It watches the raw keyboard event devices for a chosen key, records from the
// microphone while that key is held, transcribes the audio in-process with
// faster-whisper-go (CTranslate2), copies the text to the clipboard and
// synthesizes a paste shortcut so the text lands in the focused window.
//
// The Whisper model is loaded once at startup and stays resident, so the only
// per-utterance cost is recording plus inference.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	whisper "github.com/timohahaa/faster-whisper-go"
)

func ptr[T any](v T) *T { return &v }

// Whisper reserves 224 tokens for the prompt. The library keeps the *last*
// tokens when that is exceeded, so an over-long prompt loses its beginning.
const promptTokenBudget = 224

// loadPromptFile replaces *dst with the file contents when path is non-empty.
func loadPromptFile(path string, dst *string) error {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	*dst = strings.TrimSpace(string(data))
	return nil
}

// warnPromptLength flags a prompt likely to overflow the budget. Tokens are
// counted properly only inside the tokenizer, so this estimates from words --
// Russian averages well over one token per word, hence the conservative ratio.
func warnPromptLength(prompt string) {
	if words := len(strings.Fields(prompt)); words > promptTokenBudget/2 {
		log.Printf("warning: prompt is %d words and may exceed the %d-token budget; "+
			"the beginning would be dropped, so put the most important terms last",
			words, promptTokenBudget)
	}
}

// Default initial prompts. Whisper conditions on this text, which nudges it
// toward the vocabulary you actually dictate. Without one, "CPU" comes back as
// "спил"; with one, it is transcribed correctly at no measurable cost.
const (
	defaultPromptRU = "Разработка софта: Linux, Ubuntu, GPU, CPU, API, Go, Python, Docker, git, сервер, база данных, коммит, репозиторий."
	defaultPromptEN = "Software development: Linux, Ubuntu, GPU, CPU, API, Go, Python, Docker, git, server, database, commit, repository."
)

// profile is the decoding setup tied to one push-to-talk key.
type profile struct {
	lang   string
	prompt string
}

type app struct {
	model *whisper.Model
	clip  *clipboardBackend
	ui    *overlay

	beamSize    int
	vad         bool
	batched     bool
	pasteArgs   []string
	doPaste     bool
	restoreClip bool
	pasteDelay  time.Duration
	minHold     time.Duration
	maxRecord   time.Duration
	verbose     bool
}

// tameBLASThreads pins the BLAS/OpenMP pools to one thread each, then re-execs.
//
// CTranslate2 runs its own intra-op thread pool, and the OpenBLAS it is linked
// against spawns another. Left alone the two oversubscribe the six physical
// cores badly: on a 5.5s clip that costs 5.8s versus 2.7s once the BLAS pool is
// pinned. Both libraries read these variables in their load-time constructors,
// which have already run by the time Go's main starts, so setting them here is
// only effective after re-exec.
func tameBLASThreads() {
	const guard = "VOICE_PTT_THREADS_TAMED"
	if os.Getenv(guard) != "" {
		return
	}
	for _, k := range []string{"OPENBLAS_NUM_THREADS", "OMP_NUM_THREADS", "MKL_NUM_THREADS"} {
		if os.Getenv(k) == "" {
			_ = os.Setenv(k, "1")
		}
	}
	_ = os.Setenv(guard, "1")

	exe, err := os.Executable()
	if err == nil {
		err = syscall.Exec(exe, os.Args, os.Environ())
	}
	log.Printf("could not re-exec to apply thread limits, inference will be ~2x slower: %v", err)
}

func main() {
	tameBLASThreads()

	var (
		modelName   = flag.String("model", "small", "Whisper model size or path to a CTranslate2 model directory")
		device      = flag.String("audio-device", "", "ALSA capture device for arecord (empty = default)")
		threads     = flag.Int("threads", 6, "CTranslate2 intra-op threads (physical cores; SMT siblings tend to hurt)")
		computeType = flag.String("compute", "int8", "CTranslate2 compute type: float32, int8, int8_float32, default")
		keyName     = flag.String("key", "rightctrl", "push-to-talk key")
		lang        = flag.String("lang", "ru", "language for -key")
		keyName2    = flag.String("key2", "", "optional second push-to-talk key for a different language")
		lang2       = flag.String("lang2", "en", "language for -key2")
		prompt2     = flag.String("prompt2", defaultPromptEN, "initial prompt for -key2")
		promptFile  = flag.String("prompt-file", "", "read -prompt from this file instead (edit and restart, no rebuild)")
		promptFile2 = flag.String("prompt2-file", "", "read -prompt2 from this file instead")
		beamSize    = flag.Int("beam", 1, "beam size (1 = greedy, fastest; 5 = library default, slower)")
		prompt      = flag.String("prompt", defaultPromptRU, "initial prompt for -key, biasing the decoder toward your vocabulary")
		vad         = flag.Bool("vad", false, "run Silero VAD to strip silence before transcription")
		batched     = flag.Bool("batched", false, "use TranscribeBatched instead of the sequential pipeline")
		pasteCombo  = flag.String("paste-keys", "ctrl+shift+v", "key combo synthesized to paste")
		doPaste     = flag.Bool("paste", true, "auto-paste after transcription (false = clipboard only)")
		restoreClip = flag.Bool("restore-clipboard", false, "restore the previous clipboard contents after pasting")
		pasteDelay  = flag.Duration("paste-delay", 120*time.Millisecond, "wait between clipboard write and paste")
		minHold     = flag.Duration("min-hold", 300*time.Millisecond, "ignore key holds shorter than this")
		maxRecord   = flag.Duration("max-record", 2*time.Minute, "hard cap on a single recording")
		benchFile   = flag.String("bench", "", "benchmark mode: transcribe this WAV with several settings and exit")
		showOverlay = flag.Bool("overlay", true, "show the on-screen recording indicator")
		overlayPath = flag.String("overlay-path", "", "path to overlay.py (default: next to the binary)")
		verbose     = flag.Bool("v", false, "verbose logging")
	)
	flag.Parse()

	log.SetFlags(log.Ltime)

	pasteArgs, pasteDialect, err := buildPasteCommand(*pasteCombo)
	if err != nil {
		log.Fatalf("bad -paste-keys: %v", err)
	}
	log.Printf("paste: %s via ydotool %s", *pasteCombo, pasteDialect)

	// A prompt file makes tuning a restart instead of a rebuild.
	if err := loadPromptFile(*promptFile, prompt); err != nil {
		log.Fatalf("-prompt-file: %v", err)
	}
	if err := loadPromptFile(*promptFile2, prompt2); err != nil {
		log.Fatalf("-prompt2-file: %v", err)
	}
	warnPromptLength(*prompt)

	// Map every watched key code to the profile it dictates with.
	profiles := map[uint16]profile{}
	code, err := lookupKey(*keyName)
	if err != nil {
		log.Fatalf("bad -key: %v", err)
	}
	profiles[code] = profile{lang: *lang, prompt: *prompt}
	if *keyName2 != "" {
		code2, err := lookupKey(*keyName2)
		if err != nil {
			log.Fatalf("bad -key2: %v", err)
		}
		if code2 == code {
			log.Fatalf("-key2 must differ from -key")
		}
		profiles[code2] = profile{lang: *lang2, prompt: *prompt2}
	}

	// Resolve the clipboard tool before the slow model load, so a session
	// problem surfaces in milliseconds instead of after the first dictation.
	clip, err := pickClipboard()
	if err != nil && *doPaste {
		log.Fatalf("%v", err)
	} else if err != nil {
		log.Printf("warning: %v", err)
	} else {
		log.Printf("clipboard backend: %s", clip.name)
	}

	log.Printf("loading model %q (cpu, %s, %d threads)...", *modelName, *computeType, *threads)
	loadStart := time.Now()
	model, err := whisper.Load(*modelName, whisper.ModelConfig{
		Device:      "cpu",
		ComputeType: *computeType,
		CPUThreads:  *threads,
	})
	if err != nil {
		log.Fatalf("load model: %v", err)
	}
	defer model.Close()
	log.Printf("model loaded in %v", time.Since(loadStart).Round(time.Millisecond))

	ui := &overlay{disabled: true}
	if *showOverlay {
		path := *overlayPath
		if path == "" {
			path = defaultOverlayPath()
		}
		ui = startOverlay(path)
	}
	defer ui.stop()

	a := &app{
		model:       model,
		clip:        clip,
		ui:          ui,
		beamSize:    *beamSize,
		vad:         *vad,
		batched:     *batched,
		pasteArgs:   pasteArgs,
		doPaste:     *doPaste,
		restoreClip: *restoreClip,
		pasteDelay:  *pasteDelay,
		minHold:     *minHold,
		maxRecord:   *maxRecord,
		verbose:     *verbose,
	}

	if *benchFile != "" {
		a.runBench(*benchFile, profile{lang: *lang, prompt: *prompt})
		return
	}

	a.warmup(profile{lang: *lang, prompt: *prompt})
	a.run(profiles, *device)
}

// warmup forces one full encode/decode pass so that CTranslate2 has allocated
// its workspaces before the user's first real utterance. VAD is disabled here
// on purpose: on synthetic audio it would strip everything and skip the work
// we are trying to prime.
func (a *app) warmup(p profile) {
	start := time.Now()
	samples := make([]float32, sampleRate)
	for i := range samples {
		samples[i] = float32(math.Sin(float64(i)*0.05)) * 0.02
	}
	cfg := a.transcribeCfg(p)
	cfg.VadFilter = false
	if _, err := a.model.Transcribe(context.Background(), samples, cfg); err != nil {
		log.Printf("warmup failed (continuing anyway): %v", err)
		return
	}
	log.Printf("warmup done in %v", time.Since(start).Round(time.Millisecond))
}

func (a *app) transcribeCfg(p profile) whisper.TranscribeConfig {
	return whisper.TranscribeConfig{
		Language:      p.lang,
		BeamSize:      a.beamSize,
		BestOf:        a.beamSize,
		InitialPrompt: p.prompt,
		// A single temperature disables the fallback chain: on a short
		// dictation utterance a retry costs more latency than it buys back.
		Temperature: []float32{0},
		// Each utterance is independent, so carrying context between windows
		// only invites hallucinated continuations.
		ConditionOnPreviousText:    ptr(false),
		FilterHallucinationPhrases: true,
		VadFilter:                  a.vad,
	}
}

func (a *app) transcribe(ctx context.Context, samples []float32, p profile) (*whisper.Result, error) {
	cfg := a.transcribeCfg(p)
	if a.batched {
		return a.model.TranscribeBatched(ctx, samples, cfg)
	}
	return a.model.Transcribe(ctx, samples, cfg)
}

// feedLevels streams the live input peak to the indicator until the recording
// ends. Sends are dropped rather than queued if the indicator lags.
func (a *app) feedLevels(r *recorder, done <-chan struct{}) {
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			a.ui.send("LEVEL %.3f", r.level())
		}
	}
}

func (a *app) logf(format string, args ...any) {
	if a.verbose {
		log.Printf(format, args...)
	}
}

// run wires the keyboard watcher to the record/transcribe/paste pipeline.
func (a *app) run(profiles map[uint16]profile, audioDevice string) {
	paths, err := findKeyboards()
	if err != nil {
		log.Fatalf("find keyboards: %v", err)
	}
	log.Printf("watching keyboards: %s", strings.Join(paths, " "))

	codes := map[uint16]bool{}
	for c := range profiles {
		codes[c] = true
	}

	events := make(chan keyAction, 64)
	if err := watchKeys(paths, codes, events, a.logf); err != nil {
		log.Fatalf("watch keys: %v", err)
	}

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)

	var (
		rec        *recorder
		activeCode uint16
		startedAt  time.Time
		levelStop  chan struct{}
	)
	// timeout fires only while a recording is in progress.
	var timeout <-chan time.Time

	stop := func() []float32 {
		close(levelStop)
		samples := rec.stop()
		rec = nil
		timeout = nil
		a.ui.send("BUSY")
		return samples
	}

	log.Printf("ready — hold your push-to-talk key to dictate")
	notify("low", "voice-ptt", "Ready")

	for {
		select {
		case sig := <-sigs:
			log.Printf("got %v, shutting down", sig)
			if rec != nil {
				stop()
			}
			return

		case <-timeout:
			log.Printf("recording hit the %v cap, transcribing what we have", a.maxRecord)
			samples := stop()
			a.handleUtterance(samples, profiles[activeCode])

		case ev := <-events:
			prof := profiles[ev.code]
			switch {
			case ev.pressed && rec == nil:
				r, err := startRecording(audioDevice)
				if err != nil {
					log.Printf("start recording: %v", err)
					notify("critical", "voice-ptt", "Recording failed: "+err.Error())
					continue
				}
				rec, activeCode, startedAt = r, ev.code, time.Now()
				timeout = time.After(a.maxRecord)
				levelStop = make(chan struct{})
				a.ui.send("REC %s", prof.lang)
				go a.feedLevels(r, levelStop)
				a.logf("recording (%s)...", prof.lang)

			case !ev.pressed && rec != nil && ev.code == activeCode:
				held := time.Since(startedAt)
				samples := stop()
				if held < a.minHold {
					a.logf("held only %v, ignoring", held.Round(time.Millisecond))
					a.ui.send("HIDE")
					continue
				}
				a.handleUtterance(samples, prof)
			}
		}
	}
}

// handleUtterance transcribes captured audio and delivers the text. It runs
// inline: any key events that arrive meanwhile wait in the channel, so a new
// recording cannot start on top of an in-flight transcription.
func (a *app) handleUtterance(samples []float32, p profile) {
	defer a.ui.send("HIDE")

	audioDur := time.Duration(float64(len(samples)) / sampleRate * float64(time.Second))
	if len(samples) == 0 || peakLevel(samples) < 0.005 {
		log.Printf("no audio captured (%v, peak %.4f) — is the right mic selected?", audioDur.Round(time.Millisecond), peakLevel(samples))
		notify("normal", "voice-ptt", "No audio captured")
		return
	}

	start := time.Now()
	result, err := a.transcribe(context.Background(), samples, p)
	if err != nil {
		log.Printf("transcribe: %v", err)
		notify("critical", "voice-ptt", "Transcription failed: "+err.Error())
		return
	}
	elapsed := time.Since(start)

	text := strings.TrimSpace(result.Text)
	log.Printf("%.1fs audio → %v (%.2fx realtime): %q",
		audioDur.Seconds(), elapsed.Round(10*time.Millisecond),
		audioDur.Seconds()/elapsed.Seconds(), text)

	if text == "" {
		notify("normal", "voice-ptt", "No speech detected")
		return
	}
	a.deliver(text)
}

// deliver puts text on the clipboard and, unless disabled, pastes it into the
// focused window by synthesizing the paste shortcut through /dev/uinput.
func (a *app) deliver(text string) {
	var prev string
	if a.restoreClip {
		prev = a.clip.readClipboard()
	}

	if err := a.clip.copyToClipboard(text); err != nil {
		log.Printf("clipboard: %v", err)
		notify("critical", "voice-ptt", "Clipboard failed: "+err.Error())
		return
	}
	if !a.doPaste {
		notify("low", "voice-ptt", "Copied: "+preview(text))
		return
	}

	// Give the compositor a moment to register the new clipboard offer before
	// the paste shortcut asks for it back.
	time.Sleep(a.pasteDelay)
	if err := sendPaste(a.pasteArgs); err != nil {
		log.Printf("paste: %v", err)
		notify("critical", "voice-ptt", "Paste failed (text is on the clipboard): "+err.Error())
		return
	}
	notify("low", "voice-ptt", preview(text))

	if a.restoreClip && prev != "" {
		time.Sleep(a.pasteDelay)
		if err := a.clip.copyToClipboard(prev); err != nil {
			log.Printf("restore clipboard: %v", err)
		}
	}
}

func preview(text string) string {
	const limit = 80
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "…"
}

// runBench transcribes one WAV under several settings so the latency/accuracy
// trade-off can be measured on this machine instead of guessed at.
func (a *app) runBench(path string, p profile) {
	samples, err := readWavS16Mono16k(path)
	if err != nil {
		log.Fatalf("read wav: %v", err)
	}
	audioDur := time.Duration(float64(len(samples)) / sampleRate * float64(time.Second))
	fmt.Printf("audio: %s (%.2fs, %d samples)\n\n", path, audioDur.Seconds(), len(samples))

	a.warmup(p)
	fmt.Println()

	type variant struct {
		name    string
		beam    int
		vad     bool
		batched bool
	}
	variants := []variant{
		{"beam=1 seq", 1, a.vad, false},
		{"beam=3 seq", 3, a.vad, false},
		{"beam=5 seq", 5, a.vad, false},
	}

	for _, v := range variants {
		a.beamSize, a.vad, a.batched = v.beam, v.vad, v.batched
		start := time.Now()
		result, err := a.transcribe(context.Background(), samples, p)
		elapsed := time.Since(start)
		if err != nil {
			fmt.Printf("%-40s ERROR %v\n", v.name, err)
			continue
		}
		fmt.Printf("%-40s %7v  (%.2fx realtime)\n    %q\n",
			v.name, elapsed.Round(10*time.Millisecond),
			audioDur.Seconds()/elapsed.Seconds(), strings.TrimSpace(result.Text))
	}
}

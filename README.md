# voice-ptt

Push-to-talk voice dictation for Ubuntu 22.04 / GNOME, on X11 or Wayland.

Hold a key → it records. Release → it transcribes and pastes the text into the
focused window. The Whisper model is loaded once at startup and stays resident,
so the only per-utterance cost is inference.

```
hold Right Ctrl ──▶ arecord (16 kHz mono S16LE)
                       │
      release ─────────▶ faster-whisper-go / CTranslate2  (in-process)
                       │
                       ▶ clipboard ──▶ ydotool Ctrl+Shift+V ──▶ focused window
```

## Build

```sh
make build        # sets PKG_CONFIG_PATH / LD_LIBRARY_PATH for you
make check        # verify every dependency is present
```

`make` on its own lists the targets. On a machine that has none of this yet:

```sh
make deps          # apt: alsa-utils, ydotool, xclip, python3-gi, ...
make ctranslate2   # build CTranslate2 4.8.0 from source, CPU-only (~25 min)
make permissions   # input group + /dev/uinput udev rule, then log out
make install       # binary + overlay.py into ~/.local/bin
make service       # optional: autostart via systemd --user
```

Go 1.25+ is required and Ubuntu 22.04's apt version is too old, so install it
manually into `/usr/local/go` — the Makefile picks it up from there
automatically, otherwise it falls back to `go` on `PATH`.

## Run

```sh
./voice-ptt                        # Right Ctrl, Russian
./voice-ptt -key2 rightalt         # + Right Alt for English
./voice-ptt -v                     # verbose
```

Then hold Right Ctrl, speak, release.

Autostart at login. The unit uses `%h/.local/bin`, so install both files there
first -- the indicator is looked up next to the binary:

```sh
install -Dm755 voice-ptt  ~/.local/bin/voice-ptt
install -Dm755 overlay.py ~/.local/bin/overlay.py

cp voice-ptt.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now voice-ptt.service
journalctl --user -u voice-ptt -f
```

The unit sets no `DISPLAY`: the desktop session imports it into the systemd
user manager at login and units inherit it. Hardcoding one would override the
real value. If the daemon exits complaining about the clipboard, check
`systemctl --user show-environment | grep -E 'DISPLAY|XAUTH'`.

## Measured performance

AMD Ryzen 5 5500U (Zen 2, 6 cores / 12 threads, AVX2, **no AVX-512/VNNI**),
`small` model, 5.5s Russian clip:

| Configuration | Time | vs realtime | Output |
|---|---|---|---|
| Original: int8, 12 threads, beam=5, BLAS unpinned | 8.21s | 0.67x | ✗ "Проверка на спил." |
| + BLAS pinned to 1 thread | 5.83s | 0.94x | ✗ |
| + 6 threads instead of 12 | 3.26s | 1.69x | ✗ |
| + beam=1 | 2.71s | 2.03x | ✗ |
| + initial prompt (**current defaults**) | **2.70s** | **2.04x** | ✓ "Проверка на CPU." |
| whisper.cpp `small`, 6 threads (the setup this replaced) | 3.65s | 1.51x | ✓ |

Net: **~3x faster than where this started, and 26% faster than the whisper.cpp
setup it replaces**, at equal accuracy.

### What actually mattered

1. **BLAS thread oversubscription — the big one.** CTranslate2 runs its own
   intra-op pool *and* the OpenBLAS it links against spawns another. Together
   they fight over the same cores. Pinning `OPENBLAS_NUM_THREADS=1` cut ~30% on
   its own. `tameBLASThreads()` in `main.go` sets this and re-execs, because
   both libraries read the variable in load-time constructors that run before
   Go's `main`.
2. **6 threads, not 12.** SMT siblings hurt these GEMMs; physical cores only.
3. **`int8` beats `float32` ~2x here** despite Zen 2 having no VNNI.
4. **`beam=1`.** Beam 3 and 5 cost more and changed nothing on this sample.
5. **The initial prompt is what fixed accuracy, not beam size.** Without one,
   "CPU" came back as "спил" at *every* beam size and compute type. A generic
   tech-vocabulary prompt fixed it for free. Tune `-prompt` to your own jargon —
   it is the highest-leverage accuracy knob here.

## Notable flags

| Flag | Default | Notes |
|---|---|---|
| `-key` / `-lang` / `-prompt` | `rightctrl` / `ru` | primary push-to-talk key |
| `-key2` / `-lang2` / `-prompt2` | *(off)* / `en` | optional second key, second language |
| `-model` | `small` | size name or CTranslate2 model dir |
| `-compute` | `int8` | `int8`, `float32`, `int8_float32` |
| `-threads` | `6` | physical cores |
| `-beam` | `1` | greedy |
| `-paste` | `true` | `false` = clipboard only |
| `-paste-keys` | `ctrl+shift+v` | use `ctrl+v` outside terminals |
| `-restore-clipboard` | `false` | put the previous clipboard back after pasting |
| `-min-hold` | `300ms` | shorter holds are ignored as accidental taps |
| `-vad` | `false` | see limitation below |
| `-prompt-file` / `-prompt2-file` | *(off)* | read the prompt from a file — tune without rebuilding |
| `-overlay` | `true` | on-screen recording indicator near the pointer |
| `-overlay-path` | *(next to binary)* | path to `overlay.py` |
| `-bench FILE.wav` | | transcribe a WAV at beam 1/3/5 and exit |

`testdata/rec.wav` is the reference clip every number in the table above was
measured on: `./voice-ptt -bench testdata/rec.wav -paste=false`.

## On-screen indicator

While the key is held, a small panel follows the mouse pointer:

```
●  0:04  ▃▅▇▆▄▂▁▃▅▇▆▄▂▁      recording, live input level
⠋  распознаю…                 transcribing
```

`overlay.py` runs as a separate python3-gi process that voice-ptt starts once
and feeds line-by-line over stdin (`REC`, `LEVEL`, `BUSY`, `HIDE`). Drive it by
hand to experiment:

```sh
printf 'REC ru\nLEVEL 0.4\nLEVEL 0.8\n' | ./overlay.py
```

Turn it off with `-overlay=false`.

### Why it is built this way

- **It must never take focus.** The paste is a synthesized Ctrl+Shift+V, so a
  panel that grabbed focus would paste into itself. It is a `Gtk.WindowType.POPUP`,
  which is override-redirect on X11 — the window manager never gives it focus and
  never lists it. Verified: `_NET_ACTIVE_WINDOW` is unchanged while it is up, and
  `_NET_CLIENT_LIST` does not grow.
- **Clicks pass through it**, via an empty input region, so it cannot swallow a
  click meant for the window underneath.
- **It can never stall dictation.** Messages go through a buffered channel and
  are *dropped* when full; if the process dies, the daemon logs once and keeps
  working. Verified by killing the indicator mid-run.
- **The meter is the useful part.** A spinner only confirms what you already
  know. The level meter answers the questions you actually hit: is the mic
  picking me up, am I too quiet, did the start get clipped.
- **It follows the mouse, not the text caret.** Drawing at the caret would mean
  typing characters into your document and erasing them — polluting undo
  history, triggering autocomplete, and risking a stray Enter in a chat box.

## Tuning `-prompt`

The single highest-leverage accuracy knob. Worth understanding before turning it.

### What it actually does

The prompt is **not an instruction.** Whisper is a continuation model: the
prompt is fed as text that supposedly came *just before* your recording, and
the model continues in the same vocabulary and style. So:

- ✅ `"Ubuntu, systemd, автозапуск, Makefile, пересборка."` — biases toward
  those exact spellings
- ❌ `"Распознавай точно, не ошибайся."` — pure noise, the model has no notion
  of being commanded

### Rules that follow from that

1. **Write words in the form you want them back.** Want `автозапуск` and not
   `авто запуск`? Put `автозапуск` in the prompt.
2. **Style is inherited too.** A prompt with proper punctuation and
   capitalization produces punctuated output; a prompt in all lowercase with no
   periods degrades it. Always end the prompt with a period.
3. **Match the language.** A Russian prompt on `-lang en` hurts. That is why
   `-prompt` and `-prompt2` are separate.
4. **Budget is 224 tokens, and the *beginning* is dropped on overflow** —
   the library keeps the last tokens. Put the terms you care about most at the
   **end**. The daemon warns at startup if the prompt looks too long.
5. **Do not overstuff.** A word in the prompt can be hallucinated into output
   you never spoke. Add terms you actually say often, not a dictionary.

### What a prompt will not fix

Acoustic confusions between similar-sounding everyday words (`проверяю` heard
as `привираю`) are only weakly helped by a prompt. If one specific word keeps
failing, add that exact word — but a mumbled or clipped recording is a
recording problem, not a prompt problem. Speaking a beat after pressing the key
fixes more than any prompt.

### Workflow for tuning

Record a clip of yourself talking the way you normally dictate:

```sh
arecord -f S16_LE -r 16000 -c 1 -d 20 testdata/my-speech.wav
```

Compare prompts on that same clip — `-bench` makes it objective instead of a
feeling:

```sh
./voice-ptt -paste=false -bench testdata/my-speech.wav -prompt ""
./voice-ptt -paste=false -bench testdata/my-speech.wav -prompt "Ubuntu, systemd, автозапуск, Makefile."
```

### Making it permanent

Keep the prompt in a file so tuning is a restart, not a rebuild:

```sh
echo "Разработка: Ubuntu, systemd, автозапуск, Makefile, пересборка, демон, репозиторий." > ~/.config/voice-ptt-prompt.txt
./voice-ptt -prompt-file ~/.config/voice-ptt-prompt.txt
```

Then add the same flag to `ExecStart=` in `voice-ptt.service`. After editing the
file, `systemctl --user restart voice-ptt` — no rebuild needed.

The compiled-in defaults live in `defaultPromptRU` / `defaultPromptEN` at the
top of `main.go`, if you would rather bake them in.

## Known limitations

- **VAD is unavailable.** `-vad` and `-batched` both need Silero VAD, and the
  `onnxruntime_go v1.30.1` binding requires ORT API 25 — newer than the 1.20.1
  installed in `/usr/local/lib`, and newer than 1.23.0 (max API 23, also
  tested). Enabling it needs onnxruntime ≥1.24 pointed at by
  `ONNXRUNTIME_SHARED_LIBRARY_PATH`, or pinning `onnxruntime_go` to a release
  matching ORT 1.23. Low priority: Whisper pads every window to 30s regardless,
  so trimming silence buys little on short utterances.
- **The first ~100–200ms can clip** while `arecord` opens the device. Start
  speaking a beat after pressing. Fixing this properly means keeping the mic
  open continuously with a pre-roll ring buffer, at the cost of a permanently
  lit mic indicator.
- **The PTT key is not grabbed**, so it still reaches the focused app. Right
  Ctrl alone is inert almost everywhere, which is why it is a good choice.
- **`-restore-clipboard` handles text only**, and restores after a fixed delay.
- **ydotool changed its `key` syntax incompatibly between 0.1.x and 1.x**, and
  the old version fails silently rather than loudly: given 1.x arguments
  (`29:1 42:1 47:1 47:0 42:0 29:0`) it types the first character of each one, so
  a paste turns into the literal text `244442` in the focused window. The
  dialect is detected at startup from `ydotool key --help` and logged; Ubuntu
  22.04 ships 0.1.8, which wants `ctrl+shift+v`.

## Requirements

Go 1.25+, CTranslate2 (pkg-config), `arecord`, `ydotool`, `notify-send`,
membership in the `input` group, and a udev rule granting access to
`/dev/uinput`.

For the clipboard, one of these depending on your session, picked automatically
at startup: `wl-clipboard` on Wayland, `xclip` or `xsel` on X11. This machine
runs **GNOME on Xorg** (`XDG_SESSION_TYPE=x11`), so it needs `xclip` —
`wl-copy` is present but can never work here.

# voice-ptt -- build, dependencies, installation.
# Run `make` with no target for the list.

BINARY      := voice-ptt
PREFIX      ?= $(HOME)/.local
UNIT_DIR    ?= $(HOME)/.config/systemd/user
CT2_VERSION ?= 4.8.0
CT2_SRC     ?= $(CURDIR)/.build/CTranslate2
JOBS        ?= $(shell nproc)
USERNAME    := $(shell id -un)

# Go 1.25+ is required; Ubuntu 22.04's apt version is far too old, so prefer a
# manual /usr/local/go install and fall back to whatever is on PATH.
GO ?= $(firstword $(wildcard /usr/local/go/bin/go) go)

# CTranslate2 installs into /usr/local, which is on neither the default
# pkg-config search path nor the default loader path.
export PKG_CONFIG_PATH := /usr/local/lib/pkgconfig:$(PKG_CONFIG_PATH)
export LD_LIBRARY_PATH := /usr/local/lib:$(LD_LIBRARY_PATH)

# Runtime tools. wl-clipboard and xclip are both listed because the daemon
# picks a clipboard backend at startup based on the live session.
APT_RUNTIME := alsa-utils ydotool libnotify-bin \
               xclip wl-clipboard \
               python3-gi python3-gi-cairo gir1.2-gtk-3.0

# Everything needed to compile CTranslate2 from source.
APT_BUILD   := build-essential cmake git pkg-config libopenblas-dev

.DEFAULT_GOAL := help
.PHONY: help build run bench install uninstall service deps deps-build \
        ctranslate2 permissions check fmt vet clean

help: ## Show this help
	@echo "voice-ptt"
	@echo
	@grep -hE '^[a-z0-9-]+:.*?## ' $(MAKEFILE_LIST) \
		| awk -F':.*?## ' '{printf "  \033[1m%-14s\033[0m %s\n", $$1, $$2}'
	@echo
	@echo "First time on a clean machine:"
	@echo "  make deps && make ctranslate2 && make permissions && make install"

# --- build ------------------------------------------------------------------

build: ## Compile the binary
	$(GO) build -o $(BINARY) .

fmt: ## Format Go sources
	$(GO) fmt ./...

vet: ## Run go vet
	$(GO) vet ./...

run: build ## Build and run in the foreground, verbose
	./$(BINARY) -v

bench: build ## Benchmark transcription on testdata/rec.wav
	@test -f testdata/rec.wav || { echo "testdata/rec.wav missing -- record one with:"; \
		echo "  arecord -f S16_LE -r 16000 -c 1 -d 15 testdata/rec.wav"; exit 1; }
	./$(BINARY) -paste=false -overlay=false -bench testdata/rec.wav

clean: ## Remove build artefacts
	rm -f $(BINARY)
	rm -rf __pycache__

# --- installation -----------------------------------------------------------

install: build ## Install binary and indicator into ~/.local/bin
	install -Dm755 $(BINARY) $(PREFIX)/bin/$(BINARY)
	install -Dm755 overlay.py $(PREFIX)/bin/overlay.py
	@echo "Installed to $(PREFIX)/bin. Add it to PATH if it is not there already."

service: install ## Install and enable the systemd --user unit (autostart)
	install -Dm644 voice-ptt.service $(UNIT_DIR)/voice-ptt.service
	systemctl --user daemon-reload
	systemctl --user enable --now voice-ptt.service
	@echo "Running. Follow it with: journalctl --user -u voice-ptt -f"

uninstall: ## Remove the unit and the installed files
	-systemctl --user disable --now voice-ptt.service
	rm -f $(UNIT_DIR)/voice-ptt.service
	rm -f $(PREFIX)/bin/$(BINARY) $(PREFIX)/bin/overlay.py
	-systemctl --user daemon-reload

# --- dependencies -----------------------------------------------------------

deps: ## Install runtime dependencies via apt (needs sudo)
	sudo apt-get update
	sudo apt-get install -y $(APT_RUNTIME)

deps-build: ## Install what is needed to compile CTranslate2 (needs sudo)
	sudo apt-get update
	sudo apt-get install -y $(APT_BUILD)

# CPU-only on purpose. The GPU path needs a separate CUDA toolkit plus cuDNN,
# and on a card without tensor cores it buys nothing here.
ctranslate2: deps-build ## Build and install CTranslate2 from source (~25 min, needs sudo)
	@echo "Building CTranslate2 $(CT2_VERSION), CPU-only. This takes roughly 25 minutes."
	rm -rf $(CT2_SRC)
	git clone --depth 1 --branch v$(CT2_VERSION) --recursive \
		https://github.com/OpenNMT/CTranslate2.git $(CT2_SRC)
	cmake -S $(CT2_SRC) -B $(CT2_SRC)/build \
		-DCMAKE_BUILD_TYPE=Release \
		-DWITH_CUDA=OFF \
		-DWITH_MKL=OFF \
		-DWITH_OPENBLAS=ON \
		-DWITH_RUY=ON \
		-DOPENMP_RUNTIME=COMP \
		-DBUILD_CLI=OFF
	cmake --build $(CT2_SRC)/build -j$(JOBS)
	sudo cmake --install $(CT2_SRC)/build
	sudo ldconfig
	@pkg-config --modversion ctranslate2

# Reading /dev/input/event* and writing to /dev/uinput both require membership
# in the input group; uinput additionally needs a udev rule to be group-owned.
permissions: ## Grant input-device access (needs sudo, then log out and back in)
	sudo usermod -aG input $(USERNAME)
	echo 'KERNEL=="uinput", GROUP="input", MODE="0660"' \
		| sudo tee /etc/udev/rules.d/60-uinput.rules
	sudo udevadm control --reload-rules
	sudo udevadm trigger
	@echo
	@echo "Log out and back in -- group changes only apply to new sessions."

# --- diagnostics ------------------------------------------------------------

check: ## Verify every dependency is present and usable
	@echo "== toolchain =="
	@$(GO) version 2>/dev/null || echo "  MISSING: Go 1.25+ (see https://go.dev/dl/)"
	@printf "  CTranslate2: "; pkg-config --modversion ctranslate2 2>/dev/null \
		|| echo "MISSING -- run: make ctranslate2"
	@echo "== runtime tools =="
	@for t in arecord ydotool notify-send; do \
		printf "  %-12s " "$$t"; command -v $$t >/dev/null && echo ok || echo "MISSING -- run: make deps"; \
	done
	@printf "  %-12s " "clipboard"; \
		if [ -n "$$WAYLAND_DISPLAY" ]; then command -v wl-copy >/dev/null && echo "ok (wl-copy)" || echo "MISSING wl-clipboard"; \
		else command -v xclip >/dev/null && echo "ok (xclip)" || echo "MISSING xclip"; fi
	@printf "  %-12s " "overlay"; \
		python3 -c "import gi,cairo; gi.require_version('Gtk','3.0'); gi.require_version('Gdk','3.0'); from gi.repository import Gtk" \
		2>/dev/null && echo ok || echo "MISSING python3-gi -- run: make deps"
	@echo "== permissions =="
	@printf "  %-12s " "input group"; id -nG | tr ' ' '\n' | grep -qx input && echo ok || echo "MISSING -- run: make permissions"
	@printf "  %-12s " "/dev/uinput"; test -w /dev/uinput && echo ok || echo "not writable -- run: make permissions"
	@printf "  %-12s " "keyboards"; grep -c 'Handlers=.*kbd' /proc/bus/input/devices | xargs -I{} echo "{} found"
	@echo "== model =="
	@printf "  %-12s " "cache"; \
		d="$${XDG_CACHE_HOME:-$$HOME/.cache}/faster-whisper-go"; \
		test -d "$$d" && du -sh "$$d" | cut -f1 || echo "empty (downloads on first run)"

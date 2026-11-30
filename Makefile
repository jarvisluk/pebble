.PHONY: web build desktop app app-fast app-wails serve chat status test check-i18n e2e-remote ios-tunnel android-tunnel android-native android-native-debug version version-check version-sync release-prepare release-cli release-macos release-android release-ios release-checksums

VERSION ?= $(shell python3 scripts/version.py show --field version)
GIT_COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILD_DATE ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
VERSION_LDFLAGS = -X bot-hub/internal/protocol.AppVersion=$(VERSION) -X bot-hub/internal/protocol.BuildCommit=$(GIT_COMMIT) -X bot-hub/internal/protocol.BuildDate=$(BUILD_DATE)
GO_LDFLAGS ?= -s -w $(VERSION_LDFLAGS)
GO_TAGS ?= $(shell grep -v '^\#' scripts/go-build-tags.txt | grep -v '^$$' | paste -sd, -)
GO_TAG_FLAGS = $(if $(strip $(GO_TAGS)),-tags="$(GO_TAGS)")
APP_CONFIG ?= Release
UNIVERSAL ?= 0
DSYM ?= 0
WHOLE_MODULE ?= 0
XCODE_CAS_PATH ?=
PEBBLE_ABIS ?=
CODESIGN_RUNTIME ?= 0

web:
	cd web && npm run build

BIN ?= bin/pebble

build:
	mkdir -p "$(dir $(BIN))"
	go build -trimpath $(GO_TAG_FLAGS) -ldflags="$(GO_LDFLAGS)" -o "$(BIN)" ./cmd/pebble
	@if [ "$(BIN)" = "bin/pebble" ]; then ln -sf pebble bin/bot-hub; fi

# Desktop app (Wails, cgo): used for Windows/Linux or legacy macOS packaging.
desktop:
	go build -trimpath $(GO_TAG_FLAGS) -ldflags="$(GO_LDFLAGS)" -o bin/bot-hub-desktop ./cmd/bot-hub-desktop

APP ?= bin/Pebble.app
RES_BIN = $(APP)/Contents/Resources/bin
CODESIGN_IDENTITY ?=

# Native SwiftUI macOS app (PebbleMac target + Go sidecar pebble).
app:
	@set -e; \
	arch=$$(uname -m); \
	dest_args=""; arch_args=""; dsym_args=""; swift_args=""; cas_path="$(XCODE_CAS_PATH)"; \
	if [ "$(UNIVERSAL)" != "1" ]; then \
		dest_args="-destination platform=macOS,arch=$$arch"; \
		arch_args="ONLY_ACTIVE_ARCH=YES"; \
	fi; \
	if [ "$(DSYM)" != "1" ]; then \
		dsym_args="DEBUG_INFORMATION_FORMAT=dwarf"; \
	fi; \
	if [ "$(APP_CONFIG)" = "Release" ] && [ "$(WHOLE_MODULE)" != "1" ]; then \
		swift_args="SWIFT_COMPILATION_MODE=incremental SWIFT_OPTIMIZATION_LEVEL=-O"; \
	fi; \
	if [ -z "$$cas_path" ]; then \
		dd=$$(defaults read com.apple.dt.Xcode IDECustomDerivedDataLocation 2>/dev/null || true); \
		case "$$dd" in \
			/*) cas_path="$$dd/CompilationCache.noindex" ;; \
			*) cas_path="$$HOME/Library/Caches/Pebble/CompilationCache.noindex" ;; \
		esac; \
	fi; \
	sidecar_out="bin/pebble"; \
	if [ "$(APP)" != "bin/Pebble.app" ]; then \
		sidecar_out="build/apple-mac/pebble"; \
		mkdir -p build/apple-mac; \
	else \
		mkdir -p bin; \
	fi; \
	(go build -trimpath $(GO_TAG_FLAGS) -ldflags="$(GO_LDFLAGS)" -o "$$sidecar_out" ./cmd/pebble && if [ "$$sidecar_out" = "bin/pebble" ]; then ln -sf pebble bin/bot-hub; fi) & \
	go_pid=$$!; \
	xcodebuild -project apps/apple/Pebble.xcodeproj -scheme PebbleMac -configuration "$(APP_CONFIG)" -derivedDataPath build/apple-mac \
		$$dest_args $$arch_args $$dsym_args $$swift_args \
		ENABLE_PREVIEWS=NO \
		COMPILATION_CACHE_ENABLE_CACHING=YES \
		COMPILATION_CACHE_CAS_PATH="$$cas_path" \
		CODE_SIGN_IDENTITY=- CODE_SIGNING_REQUIRED=NO CODE_SIGNING_ALLOWED=NO build & \
	xcode_pid=$$!; \
	wait "$$go_pid"; \
	wait "$$xcode_pid"
	rm -rf "$(APP)" && mkdir -p "$(dir $(APP))"
	cp -R "build/apple-mac/Build/Products/$(APP_CONFIG)/Pebble.app" "$(APP)"
	mkdir -p "$(RES_BIN)"
	@if [ ! -f "$(APP)/Contents/Resources/AppIcon.icns" ] && [ -f build/darwin/AppIcon.icns ]; then \
		cp build/darwin/AppIcon.icns "$(APP)/Contents/Resources/AppIcon.icns"; \
	fi
	@if [ "$(APP)" != "bin/Pebble.app" ]; then \
		cp build/apple-mac/pebble "$(RES_BIN)/pebble"; \
	else \
		cp bin/pebble "$(RES_BIN)/pebble"; \
	fi
	chmod +x "$(RES_BIN)/pebble"
	ln -sf pebble "$(RES_BIN)/bot-hub"
	@set -e; \
	for tool in agent-desktop agent-browser; do \
		src=$$(command -v "$$tool" 2>/dev/null || true); \
		if [ -z "$$src" ]; then \
			for cand in "/opt/homebrew/bin/$$tool" "/usr/local/bin/$$tool" "$$HOME/.nvm/versions/node"/*/bin/"$$tool"; do \
				if [ -x "$$cand" ]; then src="$$cand"; break; fi; \
			done; \
		fi; \
		if [ -z "$$src" ]; then \
			echo "ERROR: $$tool not found in PATH; install it before building $(APP)" >&2; \
			exit 1; \
		fi; \
		real=$$(python3 -c 'import os,sys; print(os.path.realpath(sys.argv[1]))' "$$src"); \
		cp "$$real" "$(RES_BIN)/$$tool"; \
		chmod +x "$(RES_BIN)/$$tool"; \
	done
	@arch=$$(uname -m); if [ "$$arch" = "x86_64" ]; then arch="x64"; fi; \
	bh=""; \
	for cand in "$$BOT_HOST_BIN" "$$(command -v bot-host 2>/dev/null || true)" \
		"$$HOME/.cache/opencode-bot/bin/bot-host-darwin-$$arch" \
		"$$HOME/codespace/opencode-bot/dist/bin/bot-host-darwin-$$arch"; do \
		if [ -n "$$cand" ] && [ -f "$$cand" ]; then \
			bh=$$(python3 -c 'import os,sys; print(os.path.realpath(sys.argv[1]))' "$$cand"); \
			break; \
		fi; \
	done; \
	if [ -n "$$bh" ]; then \
		cp "$$bh" "$(RES_BIN)/bot-host" && chmod +x "$(RES_BIN)/bot-host"; \
	else \
		echo "note: bot-host not found; $(APP) will use OS fallback for remote desktop"; \
	fi
	@IDENTITY="$(CODESIGN_IDENTITY)"; \
	if [ -z "$$IDENTITY" ]; then \
		IDENTITY=$$(security find-identity -v -p codesigning 2>/dev/null | awk '/Apple Development:/ {print $$2; exit}'); \
	fi; \
	if [ -z "$$IDENTITY" ]; then \
		IDENTITY=$$(security find-identity -v -p codesigning 2>/dev/null | awk '/Developer ID Application:/ {print $$2; exit}'); \
	fi; \
	if [ -z "$$IDENTITY" ]; then \
		IDENTITY=$$(security find-identity -v -p codesigning 2>/dev/null | awk '/Pebble Local Signing/ {print $$2; exit}'); \
	fi; \
	if [ -z "$$IDENTITY" ]; then \
		IDENTITY="-"; \
		echo "WARNING: No code signing identity found; falling back to ad-hoc signing (-). Every rebuild will reset macOS TCC permissions (Screen Recording / Documents / etc.). Install an Apple Development certificate or create a trusted 'Pebble Local Signing' certificate in Keychain." >&2; \
	fi; \
	echo "Signing $(APP) with identity: $$IDENTITY"; \
	RUNTIME_FLAGS=""; \
	if [ "$$IDENTITY" != "-" ] && { [ "$(CODESIGN_RUNTIME)" = "1" ] || printf '%s' "$$IDENTITY" | grep -q "^Developer ID Application:" || \
		security find-identity -v -p codesigning 2>/dev/null | grep -F -- "$$IDENTITY" | grep -q "Developer ID Application:"; }; then \
		RUNTIME_FLAGS="--options runtime --timestamp"; \
	fi; \
	for f in "$(RES_BIN)"/*; do \
		[ -f "$$f" ] && [ ! -L "$$f" ] && codesign --force $$RUNTIME_FLAGS --sign "$$IDENTITY" "$$f"; \
	done; \
	codesign --force $$RUNTIME_FLAGS --sign "$$IDENTITY" --entitlements apps/apple/Pebble/PebbleMac.entitlements "$(APP)"
	codesign --verify --deep --strict "$(APP)"

app-fast:
	$(MAKE) app APP_CONFIG=Debug

app-wails: desktop
	rm -rf "$(APP)" && mkdir -p "$(APP)/Contents/MacOS" "$(RES_BIN)"
	cp build/darwin/Info.plist "$(APP)/Contents/"
	cp build/darwin/AppIcon.icns "$(APP)/Contents/Resources/"
	cp -R build/darwin/*.lproj "$(APP)/Contents/Resources/"
	cp bin/bot-hub-desktop "$(APP)/Contents/MacOS/"
	ln -sf ../MacOS/bot-hub-desktop "$(RES_BIN)/pebble"
	ln -sf pebble "$(RES_BIN)/bot-hub"
	@set -e; \
	for tool in agent-desktop agent-browser; do \
		src=$$(command -v "$$tool" 2>/dev/null || true); \
		if [ -z "$$src" ]; then \
			for cand in "/opt/homebrew/bin/$$tool" "/usr/local/bin/$$tool" "$$HOME/.nvm/versions/node"/*/bin/"$$tool"; do \
				if [ -x "$$cand" ]; then src="$$cand"; break; fi; \
			done; \
		fi; \
		if [ -z "$$src" ]; then \
			echo "ERROR: $$tool not found in PATH; install it before building $(APP)" >&2; \
			exit 1; \
		fi; \
		real=$$(python3 -c 'import os,sys; print(os.path.realpath(sys.argv[1]))' "$$src"); \
		cp "$$real" "$(RES_BIN)/$$tool"; \
		chmod +x "$(RES_BIN)/$$tool"; \
	done
	@arch=$$(uname -m); if [ "$$arch" = "x86_64" ]; then arch="x64"; fi; \
	bh=""; \
	for cand in "$$BOT_HOST_BIN" "$$(command -v bot-host 2>/dev/null || true)" \
		"$$HOME/.cache/opencode-bot/bin/bot-host-darwin-$$arch" \
		"$$HOME/codespace/opencode-bot/dist/bin/bot-host-darwin-$$arch"; do \
		if [ -n "$$cand" ] && [ -f "$$cand" ]; then \
			bh=$$(python3 -c 'import os,sys; print(os.path.realpath(sys.argv[1]))' "$$cand"); \
			break; \
		fi; \
	done; \
	if [ -n "$$bh" ]; then \
		cp "$$bh" "$(RES_BIN)/bot-host" && chmod +x "$(RES_BIN)/bot-host"; \
	else \
		echo "note: bot-host not found; $(APP) will use OS fallback for remote desktop"; \
	fi
	@IDENTITY="$(CODESIGN_IDENTITY)"; \
	if [ -z "$$IDENTITY" ]; then \
		IDENTITY=$$(security find-identity -v -p codesigning 2>/dev/null | awk '/Apple Development:/ {print $$2; exit}'); \
	fi; \
	if [ -z "$$IDENTITY" ]; then \
		IDENTITY=$$(security find-identity -v -p codesigning 2>/dev/null | awk '/Developer ID Application:/ {print $$2; exit}'); \
	fi; \
	if [ -z "$$IDENTITY" ]; then \
		IDENTITY=$$(security find-identity -v -p codesigning 2>/dev/null | awk '/Pebble Local Signing/ {print $$2; exit}'); \
	fi; \
	if [ -z "$$IDENTITY" ]; then \
		IDENTITY="-"; \
		echo "WARNING: No code signing identity found; falling back to ad-hoc signing (-). Every rebuild will reset macOS TCC permissions (Screen Recording / Documents / etc.). Install an Apple Development certificate or create a trusted 'Pebble Local Signing' certificate in Keychain." >&2; \
	fi; \
	echo "Signing $(APP) with identity: $$IDENTITY"; \
	for f in "$(RES_BIN)"/*; do \
		[ -f "$$f" ] && [ ! -L "$$f" ] && codesign --force --sign "$$IDENTITY" "$$f"; \
	done; \
	codesign --force --sign "$$IDENTITY" "$(APP)"

serve:
	go run ./cmd/pebble serve

chat:
	go run ./cmd/pebble chat $(or $(BOT),assistant)

status:
	go run ./cmd/pebble status

test:
	go test $(GO_TAG_FLAGS) ./...

check-i18n:
	go test -v ./internal/i18ncheck

# On-demand real remote model regression (opt-in; never run by make test).
e2e-remote:
	python3 scripts/e2e/remote_regression.py $(E2E_ARGS)

ios-tunnel:
	./scripts/build-tunnel-ios.sh

android-tunnel:
	ANDROID_ABIS="$(PEBBLE_ABIS)" ./scripts/build-tunnel-android.sh

android-native: android-tunnel
	cd apps/android && ./gradlew :app:assembleRelease $(if $(strip $(PEBBLE_ABIS)),-Ppebble.abis=$(PEBBLE_ABIS))

android-native-debug: android-tunnel
	cd apps/android && ./gradlew :app:assembleDebug $(if $(strip $(PEBBLE_ABIS)),-Ppebble.abis=$(PEBBLE_ABIS))

version:
	python3 scripts/version.py show

version-check:
	python3 scripts/version.py check

version-sync:
	python3 scripts/version.py sync

release-prepare:
	@if [ -z "$(BUMP)" ]; then \
		echo "Usage: make release-prepare BUMP=<patch|minor|major|alpha|beta|rc|build|X.Y.Z[-pre]>" >&2; \
		exit 1; \
	fi
	./scripts/release/prepare.sh "$(BUMP)" $(RELEASE_ARGS)

release-cli:
	./scripts/release/build-cli.sh

release-macos:
	./scripts/release/package-macos.sh

release-android:
	./scripts/release/package-android.sh

release-ios:
	./scripts/release/archive-ios.sh

release-checksums:
	./scripts/release/checksums.sh

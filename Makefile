# Makefile for the minimal Tridactyl emacsclient native messenger.
#
# `make install` reads the install location straight out of tridactyl.json, so
# that manifest is the single source of truth: its "path" is where the binary
# goes, its "name" is the manifest filename Firefox looks up.
#
# Requires: go, python3 (to parse the manifest), coreutils `install`.

MANIFEST := tridactyl.json
BINARY   := messenger

# Where Firefox looks for native-messaging host manifests on Linux. Override for
# another browser/profile, e.g.:
#   make install MANIFEST_DIR="$$HOME/.mozilla/native-messaging-hosts"
MANIFEST_DIR ?= $(HOME)/.mozilla/native-messaging-hosts

# Pull fields out of the manifest so the Makefile and manifest never disagree.
json_get = $(shell python3 -c "import json; print(json.load(open('$(MANIFEST)'))['$(1)'])")
NAME     := $(call json_get,name)
BIN_PATH := $(call json_get,path)

.PHONY: all build test roottest install uninstall clean help

help:
	@echo "Targets:"
	@echo "  build      Compile the messenger to ./$(BINARY)"
	@echo "  test       Run the test suite"
	@echo "  roottest   Run the privilege-dependent tests (uses sudo)"
	@echo "  install    Build, then install the binary and manifest per $(MANIFEST)"
	@echo "  uninstall  Remove the installed binary and manifest"
	@echo "  clean      Remove ./$(BINARY)"
	@echo ""
	@echo "Resolved from $(MANIFEST):"
	@echo "  name         = $(NAME)"
	@echo "  binary path  = $(BIN_PATH)"
	@echo "  manifest dir = $(MANIFEST_DIR)"

all: build

build: $(BINARY)

$(BINARY): messenger.go go.mod
	go build -o $(BINARY) .

test:
	go test ./...

roottest:
	sudo go test -tags roottest -run TestRootOnly -v

install: build
	@test -n "$(NAME)" || { echo "error: could not read 'name' from $(MANIFEST)"; exit 1; }
	@test -n "$(BIN_PATH)" || { echo "error: could not read 'path' from $(MANIFEST)"; exit 1; }
	@case "$(BIN_PATH)" in \
		/*) ;; \
		*) echo "error: 'path' in $(MANIFEST) must be absolute, got '$(BIN_PATH)'"; exit 1 ;; \
	esac
	install -D -m 0755 $(BINARY) "$(BIN_PATH)"
	install -D -m 0644 $(MANIFEST) "$(MANIFEST_DIR)/$(NAME).json"
	@echo "Installed:"
	@echo "  binary   -> $(BIN_PATH)"
	@echo "  manifest -> $(MANIFEST_DIR)/$(NAME).json"
	@echo "Run ':native' in Firefox to verify."

uninstall:
	rm -f "$(BIN_PATH)" "$(MANIFEST_DIR)/$(NAME).json"
	@echo "Removed:"
	@echo "  $(BIN_PATH)"
	@echo "  $(MANIFEST_DIR)/$(NAME).json"

clean:
	rm -f $(BINARY)

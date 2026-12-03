.PHONY: help fmt test vet check install

STATE_DIR ?= ../.study_state
# Keep a caller-supplied path literal when exporting it to the shell.
override STATE_DIR := $(value STATE_DIR)
export STATE_DIR

help:
	@echo "make install Build collector; install stable Keychain helper only if absent"
	@echo "             STATE_DIR defaults to ../.study_state"
	@echo "make fmt   Format Go source"
	@echo "make test  Run unit and integration tests"
	@echo "make vet   Run static checks"
	@echo "make check Run fmt check, tests and vet"

fmt:
	gofmt -w ./cmd ./internal

test:
	go test ./...

vet:
	go vet ./...

check:
	test -z "$$(gofmt -l ./cmd ./internal)"
	go test ./...
	go vet ./...

install:
	@set -e; umask 077; \
	: "$${STATE_DIR:?STATE_DIR must name a directory}"; \
	case "$$STATE_DIR" in /*) ;; *) STATE_DIR="./$$STATE_DIR" ;; esac; \
	mkdir -p "$$STATE_DIR/bin"; \
	chmod 700 "$$STATE_DIR/bin"; \
	if [ ! -e "$$STATE_DIR/bin/study-keychain" ]; then \
		echo "Building the Keychain helper"; \
		go build -trimpath -buildvcs=false -o "$$STATE_DIR/bin/study-keychain" ./cmd/study-keychain; \
	fi; \
	echo "Building the collector"; \
	go build -trimpath -buildvcs=false -o "$$STATE_DIR/bin/study-monitor" ./cmd/study-monitor

VERSION ?= dev
LDFLAGS := -s -w -X github.com/gridcell/huck/internal/cli.Version=$(VERSION)

# `make` builds huck and the Linux server binaries; `sudo make install` copies them.
all: build build-linux

# Static builds (CGO_ENABLED=0) run on any Linux server, including Alpine.
build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o huck ./cmd/huck

build-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o huck-linux-amd64 ./cmd/huck
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "$(LDFLAGS)" -o huck-linux-arm64 ./cmd/huck

test:
	go vet ./...
	go test ./...

# Installs huck plus the Linux server binaries it uploads to servers with a
# different OS or architecture. Run `make` first: install only copies files,
# so it works under sudo, which drops Go from PATH.
PREFIX ?= /usr/local
install:
	@test -f huck -a -f huck-linux-amd64 -a -f huck-linux-arm64 || { echo "run make first"; exit 1; }
	install -d $(PREFIX)/bin
	install -m 755 huck huck-linux-amd64 huck-linux-arm64 $(PREFIX)/bin/

.PHONY: all build build-linux test install

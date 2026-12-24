.PHONY: build install check dist

export GOPRIVATE = github.com/wangzw/*

BINDIR ?= $(HOME)/.local/bin
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS = -X github.com/wangzw/baton/internal/cli.Version=$(VERSION:v%=%)
PLATFORMS = darwin-arm64 darwin-amd64 linux-amd64 linux-arm64

build:
	go build -ldflags '$(LDFLAGS)' -o baton ./cmd/baton

# The rename replaces the program in one step, so a running service keeps its file.
install: build
	mkdir -p '$(BINDIR)'
	cp baton '$(BINDIR)/.baton.new'
	mv '$(BINDIR)/.baton.new' '$(BINDIR)/baton'

check:
	test -z "$$(gofmt -l cmd internal)"
	go mod tidy -diff
	go vet ./...
	GOOS=linux GOARCH=amd64 go vet ./...
	GOOS=darwin GOARCH=arm64 go vet ./...
	go test -race ./...

dist: $(PLATFORMS:%=dist/baton-%) dist/install.sh

.PHONY: $(PLATFORMS:%=dist/baton-%) dist/install.sh
dist/install.sh:
	mkdir -p dist
	sed 's/^release=$$/release=$(VERSION)/' install.sh > $@
	grep -qx 'release=$(VERSION)' $@

$(PLATFORMS:%=dist/baton-%): dist/baton-%:
	CGO_ENABLED=0 GOOS=$(word 1,$(subst -, ,$*)) GOARCH=$(word 2,$(subst -, ,$*)) \
		go build -trimpath -ldflags '-s -w $(LDFLAGS)' -o $@ ./cmd/baton

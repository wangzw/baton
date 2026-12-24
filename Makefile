.PHONY: build check dist

export GOPRIVATE = github.com/wangzw/*

build:
	go build -o baton ./cmd/baton

check:
	go vet ./...
	GOOS=linux GOARCH=amd64 go vet ./...
	go test -race ./...

dist:
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -o dist/baton-darwin-arm64 ./cmd/baton
	CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -trimpath -o dist/baton-darwin-amd64 ./cmd/baton
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o dist/baton-linux-amd64 ./cmd/baton
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o dist/baton-linux-arm64 ./cmd/baton

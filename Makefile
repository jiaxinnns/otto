VERSION ?= dev
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build test dist

build:
	go build -ldflags "$(LDFLAGS)" -o otto ./cmd/otto

test:
	go vet ./...
	go test ./...

dist:
	for t in darwin/arm64 darwin/amd64 linux/arm64 linux/amd64 windows/amd64; do \
		os=$${t%/*}; arch=$${t#*/}; ext=; [ $$os = windows ] && ext=.exe; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "$(LDFLAGS)" -o dist/otto-$$os-$$arch$$ext ./cmd/otto || exit 1; \
	done

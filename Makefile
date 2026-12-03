VERSION ?= dev
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build test lint cross check

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o cnb-sync ./cmd/cnb-sync

test:
	go test ./...

lint:
	test -z "$$(gofmt -l cmd internal integration install_test.go ci_config_test.go)"
	go vet ./...

cross:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/cnb-sync-linux-amd64 ./cmd/cnb-sync
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/cnb-sync-linux-arm64 ./cmd/cnb-sync
	cd dist && sha256sum cnb-sync-linux-amd64 cnb-sync-linux-arm64 > checksums.txt

check: lint test

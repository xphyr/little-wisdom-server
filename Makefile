VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
IMAGE   ?= localhost/little-wisdom
LDFLAGS := -s -w -X main.version=$(VERSION)
export CGO_ENABLED := 0

.PHONY: all build test race fuzz vet fmt lint image image-multiarch helm-lint run clean

all: lint test build

build:
	go build -trimpath -tags timetzdata -ldflags "$(LDFLAGS)" -o dist/little-wisdom ./cmd/little-wisdom
	go build -trimpath -ldflags "-s -w" -o dist/devsim ./cmd/devsim

test:
	go test ./...

race:
	CGO_ENABLED=1 go test -race ./...

# Short fuzzing pass over the message decoders.
fuzz:
	go test ./internal/protocol -run '^$$' -fuzz FuzzDecodeBinary -fuzztime 20s
	go test ./internal/protocol -run '^$$' -fuzz FuzzParseMessages -fuzztime 20s

vet:
	go vet ./...

fmt:
	gofmt -w .

lint: vet
	@test -z "$$(gofmt -l .)" || (echo "gofmt needed:"; gofmt -l .; exit 1)

# Container images are built with podman.
image:
	podman build --build-arg VERSION=$(VERSION) -t $(IMAGE):$(VERSION) -t $(IMAGE):latest .

image-multiarch:
	podman build --build-arg VERSION=$(VERSION) --platform linux/amd64,linux/arm64 --manifest $(IMAGE):$(VERSION) .

helm-lint:
	helm lint deploy/helm/little-wisdom --set config.server.public_url=http://192.0.2.1:8000

run: build
	./dist/little-wisdom serve -config config.jsonc

clean:
	go clean
	rm -f dist/little-wisdom dist/devsim

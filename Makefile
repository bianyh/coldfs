GO ?= go
PYTHON ?= python3
VERSION ?= $(shell git describe --always --dirty --tags 2>/dev/null || echo dev)
TAGS := sqlite_omit_load_extension
export CGO_ENABLED := 1

.PHONY: all build test race lint integration stress bench bench-mount package clean
all: build

build:
	mkdir -p bin
	$(GO) build -trimpath -buildvcs=false -tags $(TAGS) -ldflags "-X main.version=$(VERSION)" -o bin/coldfs ./cmd/coldfs

test: build
	$(GO) test -tags $(TAGS) -count=1 ./...
	$(PYTHON) -m unittest -v test_cold

race:
	$(GO) test -tags $(TAGS) -race -count=1 ./...

lint:
	$(GO) mod verify
	$(GO) vet -tags $(TAGS) ./...
	test -z "$$(gofmt -l cmd internal)"

integration: build
	$(PYTHON) scripts/mount_test.py bin/coldfs

stress: build
	$(PYTHON) -B scripts/stress_test.py bin/coldfs

bench: build
	$(PYTHON) scripts/benchmark.py

bench-mount: build
	$(PYTHON) -B scripts/mount_benchmark.py bin/coldfs

package:
	$(MAKE) build VERSION=$$(git rev-parse HEAD)
	$(PYTHON) -B scripts/package.py bin/coldfs

clean:
	rm -f bin/coldfs

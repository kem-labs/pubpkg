MODULE  := github.com/kem-labs/pubpkg
# Without a tag to describe the checkout, the version in the source is used.
VERSION ?= $(patsubst v%,%,$(shell git describe --tags --dirty 2>/dev/null))
COMMIT  ?= $(shell git rev-parse --verify -q HEAD 2>/dev/null)
LDFLAGS := -s -w -X $(MODULE)/internal/version.Commit=$(COMMIT) $(if $(VERSION),-X $(MODULE)/internal/version.Version=$(VERSION))
TARGETS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64

.PHONY: build run test race fuzz e2e lint fmt cross clean

# Build ./pubpkg
build:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o pubpkg ./cmd/pubpkg

# Run the server with human-readable logs
run:
	PUBPKG_LOG_FORMAT=text go run ./cmd/pubpkg serve

test:
	go test ./...

# Tests with the race detector
race:
	go test -race ./...

# Fuzz each parser of untrusted input for 30 seconds
fuzz:
	go test ./internal/pubsemver -run '^$$' -fuzz FuzzParse -fuzztime 30s
	go test ./internal/pubspec -run '^$$' -fuzz FuzzParse -fuzztime 30s
	go test ./internal/archive -run '^$$' -fuzz FuzzRead -fuzztime 30s

# End-to-end tests with the real dart client, and with flutter, nginx and
# Melos (downloaded from pub.dev) where available.
# The client runs with its own home directory and package cache.
# Set PUBPKG_E2E_OFFLINE=1 to skip the tests that download from pub.dev.
e2e:
	go test -tags e2e -count=1 -timeout 20m ./e2e

# Formatting, vet, staticcheck and vulnerability check
lint:
	@test -z "$$(gofmt -l .)" || (echo "gofmt needed on:"; gofmt -l .; exit 1)
	go vet ./...
	go vet -tags e2e ./e2e
	go run honnef.co/go/tools/cmd/staticcheck@latest ./...
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...

fmt:
	gofmt -w .

# Check that every release target compiles
cross:
	@for t in $(TARGETS); do \
		echo "build $$t"; \
		GOOS=$${t%/*} GOARCH=$${t#*/} CGO_ENABLED=0 go build -o /dev/null ./cmd/pubpkg || exit 1; \
	done

clean:
	go clean
	$(RM) -r dist

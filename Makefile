# `make build` makes both commands: tbsim, the mount, and tbfill, which fills
# a cluster with objects tbsim can keep for nothing.

.PHONY: check ci-test build vet fmt-check test test-race tidy clean

.DEFAULT_GOAL := check

check: vet test

# Everything CI runs.
ci-test: vet fmt-check test-race

build:
	go build -o bin/ ./cmd/...

vet:
	go vet ./...

test:
	go test ./...

fmt-check:
	@out="$$(gofmt -l .)"; [ -z "$$out" ] || { echo "not gofmt-ed:"; echo "$$out"; exit 1; }

# Every test, under the race detector, in a new order each run, never cached.
test-race:
	go test -race -shuffle=on -count=1 ./...

tidy:
	go mod tidy

clean:
	rm -rf bin

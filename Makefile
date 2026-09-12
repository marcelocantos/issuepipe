# Standing invariants for bullseye_convergence / make bullseye.
#
# The owner's go.work lists only a handful of modules. Without this, every
# `go` invocation in this repo fails at setup (`directory prefix . does not
# contain modules listed in go.work`) and `make test` never runs a test.
export GOWORK := off

.PHONY: bullseye test fmt vet build

bullseye: fmt vet test
	@test -z "$$(git status --porcelain)" || { echo "❌ dirty tree:"; git status --porcelain; exit 1; }
	@echo "✅ clean tree"

fmt:
	@gofmt -l . | grep . && exit 1 || echo "✅ fmt"

vet:
	@go vet ./...
	@echo "✅ vet"

test:
	@go test ./...
	@echo "✅ tests"

build:
	@mkdir -p bin
	CGO_ENABLED=1 go build -o bin/issuepipe ./cmd/issuepipe

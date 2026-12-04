# Standing invariants for bullseye_convergence / make bullseye.
.PHONY: bullseye test fmt vet build

bullseye: fmt vet test
	@test -z "$$(git status --porcelain)" || { echo "❌ dirty tree:"; git status --porcelain; exit 1; }
	@echo "✅ clean tree"

fmt:
	@set -eu; list=$$(mktemp); trap 'rm -f "$$list"' EXIT; gofmt -l . > "$$list"; if test -s "$$list"; then cat "$$list"; exit 1; fi; echo "✅ fmt"

vet:
	@go vet ./...
	@echo "✅ vet"

test:
	@go test ./...
	@echo "✅ tests"

build:
	@mkdir -p bin
	CGO_ENABLED=1 go build -o bin/issuepipe ./cmd/issuepipe

# Standing invariants for bullseye_convergence / make bullseye.
.PHONY: bullseye gate hooks test fmt vet build

# The delivery gate: the repo's existing oracles on the shipped path.
# `scripts/hooks/pre-push` runs this before every push and refuses the push
# when it is red; CI runs the same target after the fact.
gate: fmt vet test

bullseye: gate
	@test -z "$$(git status --porcelain)" || { echo "❌ dirty tree:"; git status --porcelain; exit 1; }
	@echo "✅ clean tree"

# Wire git to the committed hooks. Once per clone; a relative core.hooksPath
# resolves against whichever worktree the push runs from.
hooks:
	git config core.hooksPath scripts/hooks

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

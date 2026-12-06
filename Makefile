# Standing invariants for bullseye_convergence / make bullseye.
#
# A parent go.work that does not use this module makes `./...` fail, and
# a replace in that workspace would build a different sqlpipe than go.mod.
export GOWORK=off

.PHONY: bullseye test test-emulator fmt vet build deploy-ingest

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
	CGO_ENABLED=0 go build -o bin/ingest ./cmd/ingest

# deploy-ingest builds the cloud ingest on Cloud Run with Google's Go
# buildpack. It deploys from a staging copy holding only the ingest's
# sources: `gcloud run deploy --source` uses any Dockerfile it finds, and the
# repository's Dockerfile builds the Fly image.
GCP_PROJECT ?= marcelocantos-com
GCP_REGION ?= australia-southeast1
INGEST_STAGE := bin/ingest-src
deploy-ingest:
	@set -eu; \
	test ! -e $(INGEST_STAGE) || mv $(INGEST_STAGE) $(INGEST_STAGE).old.$$$$; \
	mkdir -p $(INGEST_STAGE)/internal; \
	cp go.mod go.sum $(INGEST_STAGE)/; \
	cp -R cmd $(INGEST_STAGE)/cmd; \
	cp -R internal/ghsig internal/relay $(INGEST_STAGE)/internal/; \
	gcloud run deploy issuepipe-ingest --project $(GCP_PROJECT) --region $(GCP_REGION) \
	  --source $(INGEST_STAGE) --set-build-env-vars GOOGLE_BUILDABLE=./cmd/ingest \
	  --service-account issuepipe-ingest@$(GCP_PROJECT).iam.gserviceaccount.com \
	  --set-secrets GITHUB_WEBHOOK_SECRET=issuepipe-webhook-secret:latest \
	  --set-env-vars ISSUEPIPE_GCP_PROJECT=$(GCP_PROJECT),ISSUEPIPE_FIRESTORE_DB=issuepipe \
	  --allow-unauthenticated --min-instances 0 --max-instances 3 \
	  --memory 256Mi --cpu 1 --timeout 30 --quiet

# The relay listener test runs against the Firestore emulator
# (gcloud components install cloud-firestore-emulator). Only the process
# listening on the emulator port is stopped afterwards.
EMULATOR_PORT ?= 18762
test-emulator:
	@set -eu; mkdir -p bin; \
	gcloud emulators firestore start --host-port=127.0.0.1:$(EMULATOR_PORT) --quiet > bin/emulator.log 2>&1 & \
	trap 'lsof -iTCP:$(EMULATOR_PORT) -sTCP:LISTEN -t | xargs kill 2>/dev/null || true' EXIT; \
	i=0; until curl -sf http://127.0.0.1:$(EMULATOR_PORT) > /dev/null; do \
	  i=$$((i+1)); test $$i -lt 120 || { cat bin/emulator.log; exit 1; }; sleep 0.5; done; \
	FIRESTORE_EMULATOR_HOST=127.0.0.1:$(EMULATOR_PORT) go test -count=1 -tags emulator ./internal/relay/
	@echo "✅ emulator tests"

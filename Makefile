IMAGE     := discord-webhook-queue
GO_IMAGE  := golang:1.27-alpine

.PHONY: help mod-tidy mod-update test build-dev build-prod run clean

help:
	@echo "Usage: make <target>"
	@echo ""
	@echo "Targets:"
	@echo "  mod-tidy    Generate go.sum (run once after cloning if go.sum is missing)"
	@echo "  mod-update  Upgrade all dependencies to latest and tidy go.mod/go.sum"
	@echo "  test        Run go vet and unit tests in a container"
	@echo "  build-dev   Build image for local dev/test (native ARM64)"
	@echo "  build-prod  Build image for production (cross-compile to linux/amd64)"
	@echo "  run         Build and run the container locally on port 8080"
	@echo "  clean       Remove built images and data volume"

# Generate go.sum — run this once after cloning if go.sum is missing.
mod-tidy:
	docker run --rm -v "$(PWD):/build" -w /build $(GO_IMAGE) go mod tidy

# Upgrade all dependencies to their latest versions and tidy.
mod-update:
	docker run --rm -v "$(PWD):/build" -w /build $(GO_IMAGE) sh -c "go get -u ./... && go mod tidy"

# Run go vet and the unit tests. Module and build caches persist in named volumes.
test:
	docker run --rm -v "$(PWD):/build" -w /build \
		-v $(IMAGE)-gomod:/go/pkg/mod \
		-v $(IMAGE)-gocache:/root/.cache/go-build \
		$(GO_IMAGE) sh -c "go vet ./... && go test ./..."

# Build for local dev/test — native build on ARM Mac, produces linux/arm64.
build-dev:
	docker build --pull -t $(IMAGE):dev .

# Build for production deployment (cross-compile to linux/amd64).
build-prod:
	docker buildx build --pull --platform linux/amd64 -t $(IMAGE):latest --load .

# Primary dev workflow: native build (arm64 on ARM Mac) and run.
run:
	docker build --pull -t $(IMAGE):dev .
	docker volume create $(IMAGE)-data
	docker run --rm -v $(IMAGE)-data:/data --user root --entrypoint chown $(IMAGE):dev 523:523 /data
	docker run --rm \
		-p 8080:8080 \
		-v $(IMAGE)-data:/data \
		--user 523:523 \
		--env-file .env \
		$(IMAGE):dev

clean:
	docker rmi $(IMAGE):dev $(IMAGE):latest 2>/dev/null || true
	docker volume rm $(IMAGE)-data 2>/dev/null || true
	docker volume rm $(IMAGE)-gomod $(IMAGE)-gocache 2>/dev/null || true
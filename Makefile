.PHONY: build test test-web install cross

build:
	go build -o bin/odx ./cmd/odx

test:
	go vet ./...
	go test -race ./...

test-web:
	cd web && npm ci --silent && npm test

# Builds and vets everything, tests included, for the systems odx runs on, so that neither stops compiling unnoticed
# on the other. Nothing is run: see README.md, "Development".
cross:
	@for target in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64; do \
		echo "$$target"; \
		GOOS=$${target%/*} GOARCH=$${target#*/} go build ./... || exit 1; \
		GOOS=$${target%/*} GOARCH=$${target#*/} go vet ./... || exit 1; \
	done

install:
	./deploy/install.sh

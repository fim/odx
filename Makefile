.PHONY: build test test-web install

build:
	go build -o bin/odx ./cmd/odx

test:
	go vet ./...
	go test -race ./...

test-web:
	cd web && npm ci --silent && npm test

install:
	./deploy/install.sh

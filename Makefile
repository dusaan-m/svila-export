.PHONY: generate build dev test vet icons docker-build

GO ?= go
TEMPL ?= templ

generate:
	$(TEMPL) generate

build: generate
	CGO_ENABLED=0 $(GO) build -o bin/svila-export ./cmd/server

dev: generate
	$(GO) run ./cmd/server serve

test:
	$(GO) test -race -v ./...

vet:
	$(GO) vet ./...

icons:
	rsvg-convert -w 192 -h 192 internal/web/static/icons/icon.svg -o internal/web/static/icons/icon-192.png
	rsvg-convert -w 512 -h 512 internal/web/static/icons/icon.svg -o internal/web/static/icons/icon-512.png
	rsvg-convert -w 512 -h 512 internal/web/static/icons/icon-maskable.svg -o internal/web/static/icons/icon-maskable-512.png
	rsvg-convert -w 180 -h 180 internal/web/static/icons/icon.svg -o internal/web/static/icons/apple-touch-icon.png

docker-build:
	docker build -t svila-export:latest .

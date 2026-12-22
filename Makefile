GO ?= go
GOFMT ?= gofmt

.PHONY: check-local build vet test

check-local: vet test

build:
	$(GO) build ./...

vet:
	$(GO) vet ./...

test:
	@test -z "$$($(GOFMT) -l .)" || { $(GOFMT) -l .; exit 1; }
	$(GO) test -race ./...

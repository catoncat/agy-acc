VERSION ?= 1.0.0
COMMIT  := $(shell git rev-parse --short HEAD 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.appVersion=$(VERSION) -X main.gitCommit=$(COMMIT)
BINDIR  ?= $(HOME)/.local/bin

.PHONY: build test vet install service doctor clean

build:
	go build -ldflags "$(LDFLAGS)" -o agy-acc .

test:
	go test -v ./...

vet:
	go vet ./...

install: build
	mkdir -p "$(BINDIR)"
	install -m 0755 agy-acc "$(BINDIR)/agy-acc"
	@echo "Installed agy-acc $(VERSION) to $(BINDIR)/agy-acc"

service: install
	"$(BINDIR)/agy-acc" service install

doctor:
	"$(BINDIR)/agy-acc" doctor

clean:
	rm -f agy-acc
	rm -rf dist

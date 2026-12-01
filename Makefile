include config.mk

.PHONY: all build run test fmt lint clean install uninstall generate

all: build

$(TAILWIND):
	mkdir -p tools
	curl -fsSL -o $(TAILWIND) https://github.com/tailwindlabs/tailwindcss/releases/download/$(TAILWIND_VERSION)/tailwindcss-linux-x64
	chmod +x $(TAILWIND)

generate: $(TAILWIND)
	$(TEMPL) generate
	$(TAILWIND) -i assets/input.css -o assets/app.css --minify

build: generate
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/$(APP) ./cmd/$(APP)

run: generate
	$(GO) run ./cmd/$(APP) -env $(ENV_FILE)

test: generate
	$(GO) test -v ./...

fmt:
	$(GO) fmt ./...
	$(TEMPL) fmt internal/views

lint: generate
	$(GO) vet ./...
	$(GO) tool staticcheck ./...

clean:
	rm -rf bin
	rm -f assets/app.css internal/views/*_templ.go

install: build
	install -Dm755 bin/$(APP) $(DESTDIR)$(PREFIX)/bin/$(APP)

uninstall:
	rm -f $(DESTDIR)$(PREFIX)/bin/$(APP)

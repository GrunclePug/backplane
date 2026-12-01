include config.mk

.PHONY: all build run test fmt lint clean install uninstall generate smoke-browser

all: build

$(TAILWIND):
	@mkdir -p tools
	@arch=$$(uname -m); \
	case "$$arch" in \
		x86_64|amd64) bin="tailwindcss-linux-x64"; expected="$(TAILWIND_SHA256_X64)" ;; \
		aarch64|arm64) bin="tailwindcss-linux-arm64"; expected="$(TAILWIND_SHA256_ARM64)" ;; \
		*) echo "Unsupported architecture: $$arch" >&2; exit 1 ;; \
	esac; \
	curl -fsSL -o "$(TAILWIND).tmp" "https://github.com/tailwindlabs/tailwindcss/releases/download/$(TAILWIND_VERSION)/$$bin"; \
	echo "$$expected  $(TAILWIND).tmp" | sha256sum -c -; \
	mv "$(TAILWIND).tmp" "$(TAILWIND)"; \
	chmod +x "$(TAILWIND)"

generate: $(TAILWIND)
	$(TEMPL) generate
	$(TAILWIND) -i assets/input.css -o assets/app.css --minify

build: generate
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/$(APP) ./cmd/$(APP)

run: generate
	$(GO) run ./cmd/$(APP) -env $(ENV_FILE)

test: generate
	$(GO) test -race -count=1 ./...

fmt:
	$(GO) fmt ./...
	$(TEMPL) fmt internal/views

lint: generate
	$(GO) vet ./...
	$(GO) tool staticcheck ./...

smoke-browser: build
	node scripts/smoke-browser.mjs

clean:
	rm -rf bin
	rm -f assets/app.css internal/views/*_templ.go

install: build
	install -Dm755 bin/$(APP) $(DESTDIR)$(PREFIX)/bin/$(APP)

uninstall:
	rm -f $(DESTDIR)$(PREFIX)/bin/$(APP)

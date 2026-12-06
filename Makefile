include config.mk

.PHONY: all build run test test-browser fmt fmt-check lint vuln release ci clean install uninstall generate

all: build

$(TAILWIND):
	@mkdir -p tools
	@arch=$$(uname -m); \
	case "$$arch" in \
		x86_64|amd64) bin="tailwindcss-linux-x64"; expected="$(TAILWIND_SHA256_X64)" ;; \
		aarch64|arm64) bin="tailwindcss-linux-arm64"; expected="$(TAILWIND_SHA256_ARM64)" ;; \
		*) echo "Unsupported architecture: $$arch" >&2; exit 1 ;; \
	esac; \
	rm -f "$(TAILWIND).tmp"; \
	if curl -fsSL -o "$(TAILWIND).tmp" "https://github.com/tailwindlabs/tailwindcss/releases/download/$(TAILWIND_VERSION)/$$bin" && \
	   echo "$$expected  $(TAILWIND).tmp" | sha256sum -c - && \
	   mv "$(TAILWIND).tmp" "$(TAILWIND)" && \
	   chmod +x "$(TAILWIND)"; then \
		true; \
	else \
		rm -f "$(TAILWIND).tmp"; \
		exit 1; \
	fi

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

fmt-check:
	@unformatted=$$(gofmt -l .); if [ -n "$$unformatted" ]; then echo "Unformatted Go files:"; echo "$$unformatted"; exit 1; fi
	$(TEMPL) fmt -fail internal/views

lint: generate
	$(GO) vet ./...
	$(GO) vet -tags browser ./internal/server
	$(GO) tool staticcheck ./...
	$(GO) tool staticcheck -tags browser ./internal/server

vuln: generate
	$(GO) tool govulncheck ./...

release: build
	cd bin && sha256sum $(APP) > sha256sums.txt

ci: fmt-check lint test build vuln

# Headless Chromium tests (chromedp) against an in-process server; set CHROME_BIN to pick the browser.
test-browser: generate
	$(GO) test -tags browser -count=1 -v -run TestBrowser ./internal/server

clean:
	rm -rf bin
	rm -f assets/app.css internal/views/*_templ.go

install: build
	install -Dm755 bin/$(APP) $(DESTDIR)$(PREFIX)/bin/$(APP)

uninstall:
	rm -f $(DESTDIR)$(PREFIX)/bin/$(APP)

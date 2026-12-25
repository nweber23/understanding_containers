BINARY := container-from-scratch
LAYERS ?= ./layers

.PHONY: help build rootfs test e2e lint clean distclean

help: ## Show this list
	@awk -F ':.*## ' '/^[a-z0-9]+:.*## / { printf "  %-10s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

build: ## Build the binary
	CGO_ENABLED=0 GOOS=linux go build -o $(BINARY) .

rootfs: ## Create the layers from a static busybox (BUSYBOX=path to override)
	BUSYBOX="$(BUSYBOX)" bash scripts/setup-rootfs.sh "$(LAYERS)"

test: ## Run the unit tests
	go test ./...

# Build and set up as the normal user, so that only the tests run as root.
e2e: build rootfs ## Run the end-to-end tests (uses sudo)
	sudo bash scripts/e2e.sh ./$(BINARY) "$(LAYERS)"

lint: ## Check formatting, go vet, golangci-lint and shellcheck
	@unformatted=$$(gofmt -l .); if [ -n "$$unformatted" ]; then echo "needs gofmt: $$unformatted"; exit 1; fi
	GOOS=linux go vet ./...
	GOOS=linux golangci-lint run
	shellcheck scripts/*.sh

clean: ## Remove the binary, keep the layers
	rm -f $(BINARY)

# Containers write to upper/ as root, hence sudo. Only the known subdirectories
# are removed, in case LAYERS points somewhere unexpected.
distclean: clean ## Also delete the layers and everything containers wrote (uses sudo)
	@test -n "$(LAYERS)" || { echo "LAYERS is empty"; exit 1; }
	sudo rm -rf "$(LAYERS)/lower" "$(LAYERS)/upper" "$(LAYERS)/work" "$(LAYERS)/merged"
	if [ -d "$(LAYERS)" ]; then rmdir "$(LAYERS)"; fi

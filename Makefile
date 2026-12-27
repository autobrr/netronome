# Build variables
BINARY_NAME=netronome
BUILD_DIR=bin
DOCKER_IMAGE=netronome
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
GIT_COMMIT ?= $(shell git rev-parse HEAD 2>/dev/null || echo unknown)
BUILD_DATE ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS=-X 'main.version=$(VERSION)' -X 'main.commit=$(GIT_COMMIT)' -X 'main.buildTime=$(BUILD_DATE)'

.PHONY: all build clean run docker-build docker-run watch dev dev-expose lint lint-imports themes-fetch themes-clean

# Private repo holding the premium theme CSS. Absent in forks and source builds,
# which ship the default theme only.
THEMES_REPO=github.com/autobrr/qui-premium-themes
THEMES_DIR=web/src/themes/premium

all: build

# Fetch premium themes from the private repository. Requires THEMES_REPO_TOKEN;
# without it the build succeeds and simply ships no premium themes.
themes-fetch:
	@if [ -n "$$THEMES_REPO_TOKEN" ]; then \
		echo "Fetching premium themes..."; \
		rm -rf $(THEMES_DIR) .themes-temp && \
		git clone --depth=1 --filter=blob:none --sparse \
			https://$$THEMES_REPO_TOKEN@$(THEMES_REPO).git .themes-temp && \
		cd .themes-temp && git sparse-checkout set --cone netronome && cd .. && \
		mkdir -p $(THEMES_DIR) && \
		cp .themes-temp/netronome/*.css $(THEMES_DIR)/ && \
		rm -rf .themes-temp && \
		echo "Premium themes fetched successfully"; \
	else \
		echo "THEMES_REPO_TOKEN not set, skipping premium themes"; \
	fi

themes-clean:
	@echo "Cleaning premium themes..."
	@rm -rf $(THEMES_DIR)

build: themes-fetch
	@echo "Building frontend and backend..."
	@mkdir -p $(BUILD_DIR)
	@mkdir -p web/dist
	@cd web && pnpm install && pnpm build
	@touch web/dist/.gitkeep
	@go build -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(BINARY_NAME) ./cmd/netronome

clean:
	@echo "Cleaning up..."
	@rm -rf $(BUILD_DIR)
	@rm -rf web/dist
	@mkdir -p web/dist
	@touch web/dist/.gitkeep
	@rm -rf web/node_modules

run: build
	@echo "Running application..."
	@./$(BUILD_DIR)/$(BINARY_NAME) serve --config config/config.toml

docker-build:
	@echo "Building Docker image..."
	docker build -f distrib/docker/Dockerfile \
		--build-arg VERSION=$(VERSION) \
		--build-arg REVISION=$(GIT_COMMIT) \
		--build-arg BUILDTIME=$(BUILD_DATE) \
		-t $(DOCKER_IMAGE) .

docker-run: docker-build
	@echo "Running Docker container..."
	docker run -p 7575:7575 $(DOCKER_IMAGE)

# Development with live reload
dev:
	@echo "Starting development servers..."
	@GIN_MODE=debug tmux new-session -d -s dev 'cd web && pnpm dev'
	@touch web/dist/.gitkeep > /dev/null 2>&1
	@GIN_MODE=debug tmux split-window -h 'make watch'
	@tmux -2 attach-session -d

# Development with live reload exposed on network
dev-expose:
	@echo "Starting development servers (exposed on network)..."
	@echo "Frontend will be available at http://0.0.0.0:5173"
	@echo "Backend will be available at http://0.0.0.0:7575"
	@echo "You can access from other devices using your machine's IP address"
	@GIN_MODE=debug tmux new-session -d -s dev 'cd web && pnpm dev --host 0.0.0.0'
	@touch web/dist/.gitkeep > /dev/null 2>&1
	@GIN_MODE=debug tmux split-window -h 'make watch'
	@tmux -2 attach-session -d

watch:
	@if command -v air > /dev/null; then \
		GIN_MODE=debug air -c .config/air.toml -- serve --config config/config.toml; \
		echo "Watching...";\
	else \
		read -p "Go's 'air' is not installed on your machine. Do you want to install it? [Y/n] " choice; \
		if [ "$$choice" != "n" ] && [ "$$choice" != "N" ]; then \
			go install github.com/cosmtrek/air@latest; \
			GIN_MODE=debug air -c .config/air.toml -- serve --config config/config.toml; \
			echo "Watching...";\
		else \
			echo "You chose not to install air. Exiting..."; \
			exit 1; \
		fi; \
	fi

lint-imports:
	@echo "Checking restricted Go imports..."
	golangci-lint run --enable-only=depguard --timeout=5m

lint: lint-imports
	@echo "Linting changed Go code..."
	golangci-lint run --new-from-merge-base=develop --timeout=5m

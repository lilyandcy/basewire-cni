VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
BIN_DIR ?= bin
DIST_DIR ?= dist
LDFLAGS := -s -w

.PHONY: all vet test test-race build build-linux-amd64 build-linux-arm64 package clean

all: vet test build-linux-amd64 build-linux-arm64

vet:
	go vet ./...

test:
	go test -count=1 ./...

test-race:
	go test -race -count=1 ./...

build: build-linux-amd64

build-linux-amd64:
	@mkdir -p $(BIN_DIR)/linux-amd64
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/linux-amd64/basewire ./cmd/basewire
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/linux-amd64/basewire-agent ./cmd/basewire-agent
	cp $(BIN_DIR)/linux-amd64/basewire $(BIN_DIR)/basewire
	cp $(BIN_DIR)/linux-amd64/basewire-agent $(BIN_DIR)/basewire-agent

build-linux-arm64:
	@mkdir -p $(BIN_DIR)/linux-arm64
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/linux-arm64/basewire ./cmd/basewire
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/linux-arm64/basewire-agent ./cmd/basewire-agent

package: build-linux-amd64 build-linux-arm64
	@mkdir -p $(DIST_DIR)
	@for arch in amd64 arm64; do \
		stage="$(DIST_DIR)/stage-$${arch}"; \
		rm -rf "$${stage}"; \
		mkdir -p "$${stage}/opt/cni/bin" "$${stage}/usr/local/bin" \
			"$${stage}/usr/local/lib/basewire" "$${stage}/etc/systemd/system" "$${stage}/etc/systemd/network" "$${stage}/etc/sysctl.d"; \
		install -m 0755 "$(BIN_DIR)/linux-$${arch}/basewire" "$${stage}/opt/cni/bin/basewire"; \
		install -m 0755 "$(BIN_DIR)/linux-$${arch}/basewire-agent" "$${stage}/usr/local/bin/basewire-agent"; \
		install -m 0755 deploy/systemd/run-basewire-agent.sh "$${stage}/usr/local/lib/basewire/run-agent.sh"; \
		install -m 0644 deploy/systemd/basewire-agent.service "$${stage}/etc/systemd/system/basewire-agent.service"; \
		install -m 0644 deploy/systemd/10-basewire.link "$${stage}/etc/systemd/network/10-basewire.link"; \
		install -m 0644 deploy/systemd/99-basewire.conf "$${stage}/etc/sysctl.d/99-basewire.conf"; \
		tar -C "$${stage}" --numeric-owner --owner=0 --group=0 -czf "$(DIST_DIR)/basewire-$(VERSION)-linux-$${arch}.tar.gz" .; \
		rm -rf "$${stage}"; \
	done
	@(cd $(DIST_DIR) && sha256sum basewire-$(VERSION)-linux-*.tar.gz > SHA256SUMS)
	@echo "Release artifacts written to $(DIST_DIR)/:"
	@cat $(DIST_DIR)/SHA256SUMS

clean:
	rm -rf $(BIN_DIR) $(DIST_DIR)

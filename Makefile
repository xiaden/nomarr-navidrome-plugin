# Nomarr Navidrome plugin: build, test, package.
#
#   make test
#   make package                                               # any Nomarr (the manifest's "*")
#   make package NOMARR_HOSTS="nomarr.example.org" NAME=public # pinned to one public host
#   make package NOMARR_HOSTS="nomarr 172.18.0.0/16" NAME=lan  # pinned: Docker name + its network
#
# NOMARR_HOSTS, when given, replaces the manifest's http.requiredHosts: the
# only hosts the plugin may call. Navidrome refuses private addresses unless
# an IP or CIDR is listed, so a pinned LAN build lists the Docker network's
# subnet too.
# Output: dist/nomarr[-NAME].ndp (plugin.wasm + manifest.json).

.PHONY: build test package clean release

SHELL       := /usr/bin/env bash

GO          ?= go
export GOTOOLCHAIN ?= go1.27.5
DIST_DIR    := dist
WASM_OUT    := $(DIST_DIR)/plugin.wasm
NAME        ?=
NDP_OUT     := $(DIST_DIR)/nomarr$(if $(NAME),-$(NAME)).ndp
STAGE       := $(DIST_DIR)/stage$(if $(NAME),-$(NAME))

build: | $(DIST_DIR)
	GOOS=wasip1 GOARCH=wasm $(GO) build -trimpath -buildmode=c-shared -o $(WASM_OUT) .

test:
	$(GO) vet . && GOOS=wasip1 GOARCH=wasm $(GO) vet . && $(GO) test -count=1 ./...

$(DIST_DIR):
	mkdir -p $(DIST_DIR)

package: test build
	rm -rf $(STAGE) && mkdir -p $(STAGE)
	if [ -n "$(NOMARR_HOSTS)" ]; then \
	  jq --argjson hosts "$$(printf '%s\n' $(NOMARR_HOSTS) | jq -R . | jq -s .)" \
	     '.permissions.http.requiredHosts = $$hosts' manifest.json > $(STAGE)/manifest.json; \
	else cp manifest.json $(STAGE)/manifest.json; fi
	cp $(WASM_OUT) $(STAGE)/plugin.wasm
	rm -f $(NDP_OUT) && cd $(STAGE) && zip -X -q ../$(notdir $(NDP_OUT)) plugin.wasm manifest.json
	rm -rf $(STAGE)
	@echo "$(NDP_OUT): hosts $$(unzip -p $(NDP_OUT) manifest.json | jq -c .permissions.http.requiredHosts)"; sha256sum $(NDP_OUT)

clean:
	rm -rf $(DIST_DIR)

# Trigger the GitHub release workflow: make release V=1.2.3 [BETA=1]
release:
	@if [[ ! "$${V}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$$ ]]; then echo "Usage: make release V=X.Y.Z [BETA=N]"; exit 1; fi
	gh workflow run create-release.yml -f version=$${V} -f beta=$(BETA)
	@echo "Release workflow triggered. Progress: gh run list --workflow=create-release.yml"

SHELL := /bin/bash

BIN         := bin
DIST        := dist
WASM        := $(DIST)/smolbox.wasm
DOCKER_SOCK := /var/run/docker.sock

VM_IMAGE    := dbox/vm:dev
C2W_IMAGE   := dbox/c2w-builder:dev
C2W_VERSION ?= 0.8.4

# Where `make run` points the chat: DIR, or an empty scratch folder (the
# repo itself is far too big to mount). LLM_URL empty: dbox starts
# llama-server itself with LLM_MODEL (or its default model search).
SCRATCH   := scratch
DIR       ?= $(SCRATCH)
LLM_URL   ?=
# The LLM `make run` starts: LFM3-1.7B. LLM_MODEL=models/Ternary-Bonsai-2-27B-Q2_0.gguf
# for Bonsai (then CTX=65536: the most that keeps Bonsai and d1 both on a 16 GB GPU).
LLM_MODEL ?= $(firstword $(wildcard $(HOME)/.cache/dbox/models/LFM3-1.7B*.gguf $(HOME)/Projects/wsp/models/LFM3-1.7B*.gguf))
# context window of the llama-server `make run` starts (ignored with LLM_URL,
# whose server has its own); 0: the model's full trained context (LFM3: 262144,
# which fits on the GPU beside d1)
CTX       ?= 0
RUN_FLAGS ?=

.PHONY: all build guest seed run test test-short vet fmt tidy wasm vm-image builder-image require-docker doctor clean

all: build

build:
	@mkdir -p $(BIN)
	go build -o $(BIN)/dbox ./cmd/dbox

# The chat TUI on DIR, e.g. make run DIR=~/src/thing LLM_URL=http://127.0.0.1:9944
run: build
	@mkdir -p $(DIR)
	$(BIN)/dbox chat --ctx $(CTX) $(if $(LLM_URL),--llm-url $(LLM_URL)) $(if $(LLM_MODEL),--llm-model $(LLM_MODEL)) $(RUN_FLAGS) $(DIR)

# the seed library (~/.cache/dbox/seed.db) from opencode databases in corpus/
seed: build
	$(BIN)/dbox seed $(wildcard corpus/*.db)

doctor: build
	$(BIN)/dbox doctor

# The sandbox tests boot smolbox, so they need $(WASM) (make wasm).
test:
	@test -f "$(WASM)" || { echo "error: $(WASM) missing; run 'make wasm' first" >&2; exit 1; }
	DBOX_WASM=$(CURDIR)/$(WASM) go test ./...

test-short:
	go test -short ./...

vet:
	go vet ./...

fmt:
	gofmt -w cmd internal

tidy:
	go mod tidy

# The sandbox image: vm/Dockerfile (alpine guest + smolagentd) converted to
# WASM by container2wasm (build/Dockerfile.c2w). Same recipe as smolbox.
require-docker:
	@if [ ! -S "$(DOCKER_SOCK)" ]; then \
		echo "error: $(DOCKER_SOCK) not found; this target drives BuildKit through the host Docker daemon" >&2; \
		exit 1; \
	fi

# the guest agent, static, for the image (vm/Dockerfile copies it)
guest:
	@mkdir -p $(BIN)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o $(BIN)/smolagentd ./guest/smolagentd

vm-image: require-docker guest
	docker build -f vm/Dockerfile -t $(VM_IMAGE) .

builder-image: require-docker
	docker build -f build/Dockerfile.c2w --build-arg C2W_VERSION=$(C2W_VERSION) -t $(C2W_IMAGE) build/

# c2w runs as root in its container, so dist/ comes back root-owned; hand it
# back to the user from a root container afterwards.
wasm: vm-image builder-image
	@mkdir -p $(DIST)
	docker run --rm \
		-v $(DOCKER_SOCK):/var/run/docker.sock \
		-v $(CURDIR)/$(DIST):/out \
		$(C2W_IMAGE) --assets /assets --dockerfile /c2w.Dockerfile $(VM_IMAGE) /out/smolbox.wasm
	docker run --rm -v $(CURDIR)/$(DIST):/out --entrypoint chown $(VM_IMAGE) -R $(shell id -u):$(shell id -g) /out

clean:
	rm -rf $(BIN) $(SCRATCH)

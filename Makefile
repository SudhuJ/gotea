VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X gotea/cmd.version=$(VERSION)

.PHONY: build test bench-ui bench eval eval-mcp talentmcp clean

# Static, stripped binary: no libc dependency, copy it anywhere.
build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o gotea .

test:
	go vet ./...
	go test ./...

# TUI frame time with a long conversation streaming in.
bench-ui:
	go test ./internal/tui -run TestFrameBudget -v -bench StreamingFrame -benchmem

# Runtime comparison against OpenCode (set OPENCODE=path to override).
OPENCODE ?= $(HOME)/.opencode/bin/opencode
bench: build
	go run ./bench --a ./gotea --b $(OPENCODE)

eval: build
	./gotea eval

# Demo MCP server (sample candidate data) and the MCP tool-use eval.
talentmcp:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o talentmcp ./examples/talentmcp

eval-mcp: build talentmcp
	./gotea eval --tasks eval/mcp/tasks.yaml --config eval/mcp/config.json

clean:
	rm -f gotea talentmcp

// Package config loads gotea's settings: the model endpoint and the MCP
// servers to start. File values are overridden by environment variables,
// which are overridden by command-line flags (applied by the caller).
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Server describes an MCP server launched over stdio. The shape matches the
// "mcpServers" block other MCP clients use, so configs can be copied over.
type Server struct {
	Command  string            `json:"command"`
	Args     []string          `json:"args,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	Disabled bool              `json:"disabled,omitempty"`
}

type Config struct {
	BaseURL string `json:"base_url,omitempty"`
	Model   string `json:"model,omitempty"`
	APIKey  string `json:"api_key,omitempty"`
	// ContextTokens is the model server's context window, used to keep
	// requests from being silently truncated. 0 = auto (see Load).
	ContextTokens int               `json:"context_tokens,omitempty"`
	MCPServers    map[string]Server `json:"mcpServers,omitempty"`
	// Path is where the config was loaded from ("" if no file existed).
	Path string `json:"-"`
}

const (
	DefaultBaseURL = "http://localhost:11434/v1" // Ollama's OpenAI-compatible API
	DefaultModel   = "qwen3:4b-instruct"
)

// DefaultPath is $XDG_CONFIG_HOME/gotea/config.json (~/.config/... on Linux).
func DefaultPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "gotea", "config.json")
}

// Load reads path (or DefaultPath if empty). A missing file is fine.
func Load(path string) (*Config, error) {
	explicit := path != ""
	if !explicit {
		path = DefaultPath()
	}
	c := &Config{}
	if path != "" {
		data, err := os.ReadFile(path)
		switch {
		case err == nil:
			if err := json.Unmarshal(data, c); err != nil {
				return nil, fmt.Errorf("parse %s: %w", path, err)
			}
			c.Path = path
		case errors.Is(err, fs.ErrNotExist) && !explicit:
		default:
			return nil, err
		}
	}
	envOverride(&c.BaseURL, "LLM_BASE_URL")
	envOverride(&c.Model, "LLM_MODEL")
	envOverride(&c.APIKey, "LLM_API_KEY")
	if c.BaseURL == "" {
		c.BaseURL = DefaultBaseURL
	}
	if c.Model == "" {
		c.Model = DefaultModel
	}
	if c.APIKey == "" {
		c.APIKey = os.Getenv("OPENAI_API_KEY")
	}
	if c.APIKey == "" {
		c.APIKey = "ollama" // the SDK wants a non-empty key; Ollama ignores it
	}
	if c.ContextTokens == 0 {
		c.ContextTokens = autoContext(c.BaseURL)
	}
	return c, nil
}

// autoContext guesses the context window. Ollama serves every model with
// OLLAMA_CONTEXT_LENGTH tokens (4096 unless set), whatever the model
// supports; hosted APIs have large windows, so no budget is applied.
func autoContext(baseURL string) int {
	if !strings.Contains(baseURL, ":11434") {
		return 0
	}
	if n, err := strconv.Atoi(os.Getenv("OLLAMA_CONTEXT_LENGTH")); err == nil && n > 0 {
		return n
	}
	return 4096
}

func envOverride(dst *string, key string) {
	if v := os.Getenv(key); v != "" {
		*dst = v
	}
}

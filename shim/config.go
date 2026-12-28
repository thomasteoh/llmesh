package shim

import (
	"fmt"
	"os"
	"regexp"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the top-level shim configuration.
type Config struct {
	RouterURL     string        `yaml:"router_url"`
	RouterToken   string        `yaml:"router_token"`
	MaxConcurrent int           `yaml:"max_concurrent"`
	Models        []ModelConfig `yaml:"models"`
	MetricsAddr   string        `yaml:"metrics_addr"` // e.g. ":9092"; empty = disabled
	// ShutdownDrain is how long a shutdown waits for jobs in flight to finish
	// before handing the rest back to the router. Unset means 60s; 0 hands
	// them back at once.
	ShutdownDrain *time.Duration `yaml:"shutdown_drain"`
}

// ModelConfig describes a single model and its backend.
type ModelConfig struct {
	Name        string `yaml:"name"`
	ContextSize int    `yaml:"context_size"` // reported to router; 0 = unknown
	// MaxConcurrent limits this model's jobs below the shim's total; 0 = no
	// limit of its own.
	MaxConcurrent int           `yaml:"max_concurrent"`
	Backend       BackendConfig `yaml:"backend"`
}

// BackendConfig describes how to fulfil requests for a model.
type BackendConfig struct {
	Type       string `yaml:"type"`        // "http" | "command"
	URL        string `yaml:"url"`         // base URL; type=http only
	Format     string `yaml:"format"`      // "openai" | "anthropic"; type=http only
	AuthType   string `yaml:"auth_type"`   // "bearer" | "header" | "none"; type=http only
	AuthHeader string `yaml:"auth_header"` // header name when auth_type=header
	AuthValue  string `yaml:"auth_value"`  // value; ${VAR} expanded from environment
	Command    string `yaml:"command"`     // shell command; type=command only; run by sh, which expands ${VAR}
	// Native, for format=anthropic, sends Anthropic callers' requests to the
	// upstream as they were sent instead of the router's conversion, and
	// their responses back the same way. That keeps what the conversion
	// loses (cache_control, thinking signatures, documents, server tools,
	// anthropic-beta features), and also lets callers use server tools such
	// as web search, which the upstream bills to this shim's key.
	Native bool `yaml:"native"`
	// NativeFields are request fields to send upstream with native besides
	// the ones backend.nativeFields lists. Any other is left out.
	NativeFields []string `yaml:"native_fields"`

	// Timeout limits a whole request (default 30m), and IdleTimeout the
	// silence between two pieces of a stream (default 5m).
	Timeout     time.Duration `yaml:"timeout"`
	IdleTimeout time.Duration `yaml:"idle_timeout"`

	// For format=openai. By default both follow the url: OpenAI's own API is
	// sent max_completion_tokens and only the settings it has, any other
	// server max_tokens and everything the router passes on.
	MaxTokensField string `yaml:"max_tokens_field"` // "max_tokens" | "max_completion_tokens"
	ExtraParams    *bool  `yaml:"extra_params"`     // send top_k, grammar, chat_template_kwargs, ...

	// DefaultMaxTokens, for format=anthropic, is the max_tokens to send when
	// the caller set none, since Anthropic requires one (default 4096).
	DefaultMaxTokens int `yaml:"default_max_tokens"`
}

// ShutdownDrainTimeout returns how long shutdown waits for jobs in flight.
func (c *Config) ShutdownDrainTimeout() time.Duration {
	if c.ShutdownDrain == nil {
		return 60 * time.Second
	}
	return max(*c.ShutdownDrain, 0)
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expandEnv replaces each ${NAME} in a model's auth_value and nothing else, so
// a key with a $ in it is left alone. A variable that is not set is warned
// about, because otherwise the only sign of it is the upstream's 401.
func expandEnv(model, s string) string {
	return envRef.ReplaceAllStringFunc(s, func(ref string) string {
		name := ref[2 : len(ref)-1]
		v := os.Getenv(name)
		if v == "" {
			fmt.Fprintf(os.Stderr, "warning: model %q: auth_value uses %s, which is empty or not set\n", model, ref)
		}
		return v
	})
}

// LoadConfig reads and validates the YAML config at path.
// ${VAR} references in auth_value are expanded from the environment. Those in
// command are left for the shell that runs it, so that shell syntax such as $1
// survives and secrets stay out of the process list.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if cfg.MaxConcurrent < 1 {
		cfg.MaxConcurrent = 4
	}
	for i := range cfg.Models {
		b := &cfg.Models[i].Backend
		b.AuthValue = expandEnv(cfg.Models[i].Name, b.AuthValue)
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) validate() error {
	if c.RouterURL == "" {
		return fmt.Errorf("config: router_url is required")
	}
	if c.RouterToken == "" {
		return fmt.Errorf("config: router_token is required")
	}
	if len(c.Models) == 0 {
		return fmt.Errorf("config: at least one model must be configured")
	}
	for i, m := range c.Models {
		if m.MaxConcurrent < 0 {
			return fmt.Errorf("config: models[%d]: max_concurrent must be >= 0", i)
		}
		if m.Name == "" {
			return fmt.Errorf("config: model[%d]: name is required", i)
		}
		if m.Backend.Timeout < 0 || m.Backend.IdleTimeout < 0 || m.Backend.DefaultMaxTokens < 0 {
			return fmt.Errorf("config: model %q: timeout, idle_timeout and default_max_tokens must not be negative", m.Name)
		}
		switch m.Backend.MaxTokensField {
		case "", "max_tokens", "max_completion_tokens":
		default:
			return fmt.Errorf("config: model %q: backend.max_tokens_field must be \"max_tokens\" or \"max_completion_tokens\"", m.Name)
		}
		switch m.Backend.Type {
		case "http":
			if m.Backend.URL == "" {
				return fmt.Errorf("config: model %q: backend.url is required for type=http", m.Name)
			}
			if m.Backend.Format != "openai" && m.Backend.Format != "anthropic" {
				return fmt.Errorf("config: model %q: backend.format must be \"openai\" or \"anthropic\"", m.Name)
			}
			if m.Backend.Native && m.Backend.Format != "anthropic" {
				return fmt.Errorf("config: model %q: backend.native needs format \"anthropic\"", m.Name)
			}
			if len(m.Backend.NativeFields) > 0 && !m.Backend.Native {
				return fmt.Errorf("config: model %q: backend.native_fields needs native: true", m.Name)
			}
			switch m.Backend.AuthType {
			case "", "none", "bearer":
			case "header":
				if m.Backend.AuthHeader == "" {
					return fmt.Errorf("config: model %q: backend.auth_header is required when auth_type=header", m.Name)
				}
			default:
				return fmt.Errorf("config: model %q: backend.auth_type must be \"bearer\", \"header\", or \"none\"", m.Name)
			}
		case "command":
			if m.Backend.Command == "" {
				return fmt.Errorf("config: model %q: backend.command is required for type=command", m.Name)
			}
		default:
			return fmt.Errorf("config: model %q: backend.type must be \"http\" or \"command\"", m.Name)
		}
	}
	return nil
}

// BackendFor returns the BackendConfig for the given model name, or nil if not found.
func (c *Config) BackendFor(model string) *BackendConfig {
	for i := range c.Models {
		if c.Models[i].Name == model {
			return &c.Models[i].Backend
		}
	}
	return nil
}

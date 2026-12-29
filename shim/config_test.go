package shim

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func load(t *testing.T, extra, backend string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := "router_url: ws://r/ws/client\nrouter_token: ct-x\n" + extra + "models:\n  - name: m\n    backend:\n"
	for _, l := range strings.Split(backend, "\n") {
		body += "      " + l + "\n"
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadConfig(path)
}

// Only ${NAME} in auth_value is the shim's to expand. Treating every $ as a
// reference broke keys with a $ in them and most shell and awk commands.
func TestEnvExpansion(t *testing.T) {
	t.Setenv("SHIM_TEST_KEY", "secret")
	const command = `awk '{print $1}' | X=$$ run --key "${SHIM_TEST_KEY}" "$x"`
	cfg, err := load(t, "", "type: command\ncommand: |-\n  "+command+"\nauth_value: 'pa$$x-$SHIM_TEST_KEY-${SHIM_TEST_KEY}-${SHIM_TEST_UNSET}'")
	if err != nil {
		t.Fatal(err)
	}
	b := cfg.Models[0].Backend
	if b.AuthValue != "pa$$x-$SHIM_TEST_KEY-secret-" {
		t.Errorf("auth_value = %q", b.AuthValue)
	}
	if b.Command != command {
		t.Errorf("command = %q, want it left for the shell", b.Command)
	}
}

func TestTimeoutSettings(t *testing.T) {
	const http = "type: http\nurl: http://h\nformat: openai\n"
	cfg, err := load(t, "", http+"timeout: 1h\nidle_timeout: 90s\nextra_params: false\nmax_tokens_field: max_completion_tokens")
	if err != nil {
		t.Fatal(err)
	}
	b := cfg.Models[0].Backend
	if b.Timeout != time.Hour || b.IdleTimeout != 90*time.Second || b.ExtraParams == nil || *b.ExtraParams || b.MaxTokensField != "max_completion_tokens" {
		t.Errorf("got %+v", b)
	}
	if d := cfg.ShutdownDrainTimeout(); d != time.Minute {
		t.Errorf("default shutdown_drain = %v", d)
	}
	if cfg, err = load(t, "shutdown_drain: 0s\n", http); err != nil || cfg.ShutdownDrainTimeout() != 0 {
		t.Errorf("shutdown_drain 0s: %v", err)
	}
	for _, bad := range []string{"timeout: -1s", "max_tokens_field: limit"} {
		if _, err := load(t, "", http+bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

func TestNativeFields(t *testing.T) {
	const http = "type: http\nurl: http://h\nformat: anthropic\nnative_fields: [mcp_servers]\n"
	cfg, err := load(t, "", http+"native: true")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Models[0].Backend.NativeFields; len(got) != 1 || got[0] != "mcp_servers" {
		t.Errorf("native_fields = %v", got)
	}
	if _, err := load(t, "", http); err == nil || !strings.Contains(err.Error(), "native_fields") {
		t.Errorf("without native: err = %v, want it refused", err)
	}
}

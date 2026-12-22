package synthesizer

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestConfigCredentialsCarryUpstreamID(t *testing.T) {
	const url = "https://up.example"
	gemini := func(id string) []config.GeminiKey {
		return []config.GeminiKey{{APIKey: "plain", BaseURL: url}, {APIKey: "k", BaseURL: url, UpstreamID: id}}
	}
	codex := func(id string) []config.CodexKey {
		return []config.CodexKey{{APIKey: "plain", BaseURL: url}, {APIKey: "k", BaseURL: url, UpstreamID: id}}
	}
	cfg := &config.Config{
		GeminiKey: gemini("gemini"), InteractionsKey: gemini("interactions"),
		CodexKey: codex("codex"), XAIKey: codex("xai"), MetaKey: codex("meta"),
		ClaudeKey:          []config.ClaudeKey{{APIKey: "plain", BaseURL: url}, {APIKey: "k", BaseURL: url, UpstreamID: "claude"}},
		VertexCompatAPIKey: []config.VertexCompatKey{{APIKey: "plain", BaseURL: url}, {APIKey: "k", BaseURL: url, UpstreamID: "vertex"}},
		OpenAICompatibility: []config.OpenAICompatibility{
			{Name: "plain", BaseURL: url}, {Name: "keyless", BaseURL: url, UpstreamID: "compat-keyless"},
			{Name: "keyed", BaseURL: url, UpstreamID: "compat-keyed", APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "a"}, {APIKey: "b"}}},
		},
	}
	auths, err := NewConfigSynthesizer().Synthesize(&SynthesisContext{Config: cfg, Now: time.Now(), IDGenerator: NewStableIDGenerator()})
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]int)
	for _, auth := range auths {
		got[auth.Attributes[coreauth.AttributeUpstreamID]]++
		if auth.AuthSourceKind() != coreauth.AuthSourceConfig {
			t.Errorf("%s credential source = %q", auth.Provider, auth.AuthSourceKind())
		}
	}
	for id, want := range map[string]int{
		"": 8, "gemini": 1, "interactions": 1, "codex": 1, "xai": 1, "meta": 1, "claude": 1, "vertex": 1, "compat-keyless": 1, "compat-keyed": 2,
	} {
		if got[id] != want {
			t.Errorf("credentials with upstream ID %q = %d, want %d", id, got[id], want)
		}
	}
}

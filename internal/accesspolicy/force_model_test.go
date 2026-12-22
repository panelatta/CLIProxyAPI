package accesspolicy

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestForcedModel(t *testing.T) {
	cfg := &config.SDKConfig{APIKeyEntries: []config.AccessAPIKeyEntry{
		{APIKey: "forced"},
		{APIKey: " forced ", ForceModel: " cheap "},
		{APIKey: "forced", ForceModel: "later"},
		{APIKey: "plain"},
	}}
	for key, want := range map[string]string{"forced": "cheap", "plain": "", "unknown": "", "": ""} {
		if got := ForcedModel(cfg, key); got != want {
			t.Errorf("ForcedModel(%q) = %q, want %q", key, got, want)
		}
	}
	if got := ForcedModel(nil, "forced"); got != "" {
		t.Errorf("ForcedModel(nil) = %q, want empty", got)
	}
}

func TestForceModel(t *testing.T) {
	for _, tt := range []struct{ name, body, want string }{
		{"replaces", `{"model":"x","n":1}`, `{"model":"cheap","n":1}`},
		{"adds", `{"n":1}`, `{"n":1,"model":"cheap"}`},
		{"nested model kept", `{"model":"x","tools":[{"model":"y"}]}`, `{"model":"cheap","tools":[{"model":"y"}]}`},
		{"drops alternates", `{"model":"x","models":["y"],"fallbacks":[{"model":"y"}]}`, `{"model":"cheap"}`},
		{"duplicate", `{"model":"x","model":"y"}`, ""},
		{"escaped", `{"mod\u0065l":"x"}`, ""},
		{"folded", `{"MODEL":"x"}`, ""},
		{"duplicate alternates", `{"fallbacks":[],"fallbacks":[{"model":"y"}]}`, ""},
		{"trailing data", `{"model":"x"}{}`, ""},
		{"not an object", `"x"`, ""},
		{"empty", ``, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, errForce := ForceModel([]byte(tt.body), "cheap")
			if (errForce != nil) != (tt.want == "") || string(got) != tt.want {
				t.Fatalf("ForceModel(%s) = %s, %v, want %s", tt.body, got, errForce, tt.want)
			}
		})
	}
}

func TestForceSessionModel(t *testing.T) {
	for _, tt := range []struct{ name, body, want string }{
		{"session", `{"sdp":"s","session":{"model":"x","voice":"v"}}`, `{"sdp":"s","session":{"model":"cheap","voice":"v"}}`},
		{"null session", `{"session":null}`, `{"session":{"type":"realtime","model":"cheap"}}`},
		{"top level", `{"model":"x"}`, `{"session":{"type":"realtime","model":"cheap"}}`},
		{"duplicate session", `{"session":{},"session":{"model":"x"}}`, ""},
		{"duplicate session model", `{"session":{"model":"x","model":"y"}}`, ""},
		{"session not an object", `{"session":"x"}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, errForce := ForceSessionModel([]byte(tt.body), "cheap")
			if (errForce != nil) != (tt.want == "") || string(got) != tt.want {
				t.Fatalf("ForceSessionModel(%s) = %s, %v, want %s", tt.body, got, errForce, tt.want)
			}
		})
	}
}

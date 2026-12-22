package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const isolationConfig = `config-version: 8
access:
  api-keys:
    - {api-key: plain}
    - {api-key: bound, allowed-upstreams: [DeepSeek, ablit, deepseek]}
api-keys:
  claude:
    - {name: official, upstream-id: default, keys: [{api-key: up-official}]}
    - {name: one, upstream-id: deepseek, base-url: "https://one.example/anthropic", keys: [{api-key: up-1}, {api-key: up-2}]}
  codex:
    - {name: two, base-url: "https://two.example", upstream-id: codex-two, keys: [{api-key: up-3}]}
  openai-compatibility:
    - {name: three, base-url: "https://three.example/v1", upstream-id: three, keys: [{api-key: up-4}]}
`

func parseIsolation(t *testing.T, text string) *Config {
	t.Helper()
	cfg, err := ParseConfigBytes([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestNormalizeUpstreamID(t *testing.T) {
	for id, want := range map[string]string{" DeepSeek ": "deepseek", "a-b_1": "a-b_1", "0": "0", strings.Repeat("a", 64): strings.Repeat("a", 64)} {
		if got, ok := NormalizeUpstreamID(id); !ok || got != want {
			t.Errorf("NormalizeUpstreamID(%q) = %q, %v", id, got, ok)
		}
	}
	for _, id := range []string{"", " ", "-a", "_a", "a/b", "a.b", "a b", "é", strings.Repeat("a", 65), denyAllUpstreams} {
		if got, ok := NormalizeUpstreamID(id); ok {
			t.Errorf("NormalizeUpstreamID(%q) accepted as %q", id, got)
		}
	}
}

func TestUpstreamIsolationRoundTrip(t *testing.T) {
	cfg := parseIsolation(t, isolationConfig)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(isolationConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.RequestRetry = 4
	if err := SaveConfigPreserveComments(path, cfg, true); err != nil {
		t.Fatal(err)
	}
	saved, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, current := range map[string]*Config{"parsed": cfg, "saved": saved} {
		if got := current.AllowedUpstreamsForKey("bound"); !slices.Equal(got, []string{"deepseek", "ablit"}) {
			t.Errorf("%s: bound key upstreams = %v", name, got)
		}
		if got := current.AllowedUpstreamsForKey("plain"); !slices.Equal(got, []string{DefaultUpstreamID}) {
			t.Errorf("%s: plain key upstreams = %v", name, got)
		}
		want := map[string]map[int]string{
			"claude":               {0: "default", 1: "deepseek", 2: "deepseek"},
			"codex":                {0: "codex-two"},
			"openai-compatibility": {0: "three"},
		}
		if got := current.UpstreamIDs(); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: upstream IDs = %v", name, got)
		}
	}
}

func TestAllowedUpstreamsFailClosed(t *testing.T) {
	for list, want := range map[string]string{
		"[]": denyAllUpstreams, `[""]`: denyAllUpstreams, "[a/b]": denyAllUpstreams, "[good, a/b]": denyAllUpstreams,
		"null": DefaultUpstreamID, "[default]": DefaultUpstreamID, "[good]": "good",
	} {
		text := strings.Replace(isolationConfig, "[DeepSeek, ablit, deepseek]", list, 1)
		cfg := parseIsolation(t, text)
		if got := cfg.AllowedUpstreamsForKey("bound"); len(got) != 1 || got[0] != want {
			t.Errorf("allowed-upstreams %s = %v, want %s", list, got, want)
		}
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := SaveConfigPreserveComments(path, cfg, true); err != nil {
			t.Fatal(err)
		}
		saved, err := LoadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := saved.AllowedUpstreamsForKey("bound"); len(got) != 1 || got[0] != want {
			t.Errorf("allowed-upstreams %s after saving = %v, want %s", list, got, want)
		}
	}
	duplicate := parseIsolation(t, strings.Replace(isolationConfig, "{api-key: plain}", "{api-key: bound, allowed-upstreams: [default]}", 1))
	if got := duplicate.AllowedUpstreamsForKey("bound"); !slices.Equal(got, []string{denyAllUpstreams}) {
		t.Errorf("conflicting duplicate key = %v", got)
	}
}

func TestUpstreamOwner(t *testing.T) {
	inactive := (&Config{ClaudeKey: []ClaudeKey{{APIKey: "a"}}}).UpstreamIsolation()
	if inactive.Enabled() || inactive.Owner(true, "") != DefaultUpstreamID {
		t.Fatal("an unconfigured server must keep its shared pool")
	}
	sameAsUnset := parseIsolation(t, "config-version: 8\naccess: {api-keys: [{api-key: k, allowed-upstreams: [default]}]}\n")
	if sameAsUnset.UpstreamIsolation().Enabled() {
		t.Fatal("[default] must behave like an unset list")
	}
	if (&Config{ClaudeKey: []ClaudeKey{{APIKey: "a", UpstreamID: "default"}, {APIKey: "b"}}}).UpstreamIsolation().Enabled() {
		t.Fatal("a default group alone must not enable isolation")
	}
	conflicting := strings.Replace(isolationConfig, "upstream-id: codex-two", "upstream-id: deepseek", 1)
	isolation := parseIsolation(t, conflicting).UpstreamIsolation()
	for _, tt := range []struct {
		name       string
		fromConfig bool
		id, want   string
	}{
		{"oauth", false, "", DefaultUpstreamID},
		{"oauth with a forged id", false, "three", DefaultUpstreamID},
		{"labelled", true, " Three ", "three"},
		{"shared", true, "default", DefaultUpstreamID},
		{"unlabelled", true, "", ""},
		{"invalid", true, "a/b", ""},
		{"one id on two hosts", true, "deepseek", ""},
	} {
		if got := isolation.Owner(tt.fromConfig, tt.id); got != tt.want {
			t.Errorf("%s: owner = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestUpstreamIsolationWarnings(t *testing.T) {
	if got := parseIsolation(t, isolationConfig).UpstreamIsolationWarnings(); len(got) != 1 || !strings.Contains(got[0], `"ablit"`) {
		t.Fatalf("warnings = %q", got)
	}
	text := strings.Replace(isolationConfig, "upstream-id: codex-two, ", "", 1)
	text = strings.Replace(text, "[DeepSeek, ablit, deepseek]", "[]", 1)
	got := strings.Join(parseIsolation(t, text).UpstreamIsolationWarnings(), "\n")
	for _, want := range []string{"api-keys.codex[0] is not used: it has no upstream-id", "access.api-keys[1] is refused"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing warning %q in %q", want, got)
		}
	}
	for _, secret := range []string{"up-3", "bound"} {
		if strings.Contains(got, secret) {
			t.Errorf("warnings reveal %q", secret)
		}
	}
}

func TestPreserveUpstreamIsolation(t *testing.T) {
	previous := parseIsolation(t, isolationConfig)
	next := parseIsolation(t, isolationConfig)
	for _, group := range next.upstreamGroups() {
		*group.id = ""
	}
	next.ClaudeKey[2].APIKey = "rotated"
	next.ClaudeKey = append(next.ClaudeKey, ClaudeKey{APIKey: "new", BaseURL: "https://new.example"})
	next.CodexKey[0].UpstreamID = "renamed"
	next.APIKeyEntries = []AccessAPIKeyEntry{{APIKey: "bound"}, {APIKey: "plain"}, {APIKey: "added"}}
	next.PreserveUpstreamIsolation(previous)
	want := map[string]map[int]string{
		"claude":               {0: "default", 1: "deepseek", 2: "deepseek"},
		"codex":                {0: "renamed"},
		"openai-compatibility": {0: "three"},
	}
	if got := next.UpstreamIDs(); !reflect.DeepEqual(got, want) {
		t.Errorf("upstream IDs = %v", got)
	}
	if got := next.AllowedUpstreamsForKey("bound"); !slices.Equal(got, []string{"deepseek", "ablit"}) {
		t.Errorf("bound key upstreams = %v", got)
	}
	if next.APIKeyEntries[1].AllowedUpstreams != nil || next.APIKeyEntries[2].AllowedUpstreams != nil {
		t.Error("unset lists must stay unset")
	}
	next.APIKeyEntries[0].AllowedUpstreams[0] = "changed"
	if previous.APIKeyEntries[1].AllowedUpstreams[0] != "deepseek" {
		t.Error("preserved lists must not share memory")
	}
}

func TestPreserveUpstreamIsolationNormalizesIDs(t *testing.T) {
	previous := &Config{ClaudeKey: []ClaudeKey{
		{APIKey: "a", BaseURL: "https://x.example/", UpstreamID: " DeepSeek"}, {APIKey: "b", BaseURL: "https://x.example", UpstreamID: "deepseek"},
	}}
	next := &Config{ClaudeKey: []ClaudeKey{{APIKey: "rotated", BaseURL: "https://x.example"}}}
	next.PreserveUpstreamIsolation(previous)
	if next.ClaudeKey[0].UpstreamID != "deepseek" {
		t.Errorf("rotated credential upstream = %q", next.ClaudeKey[0].UpstreamID)
	}
}

func TestPreserveUpstreamIsolationAmbiguousBaseURL(t *testing.T) {
	previous := &Config{ClaudeKey: []ClaudeKey{
		{APIKey: "a", BaseURL: "https://x.example/", UpstreamID: "one"}, {APIKey: "b", BaseURL: "https://x.example", UpstreamID: "two"},
	}}
	next := &Config{ClaudeKey: []ClaudeKey{{APIKey: "b", BaseURL: "https://x.example"}, {APIKey: "c", BaseURL: "https://x.example"}}}
	next.PreserveUpstreamIsolation(previous)
	if next.ClaudeKey[0].UpstreamID != "two" || next.ClaudeKey[1].UpstreamID != "" {
		t.Errorf("groups = %+v", next.ClaudeKey)
	}
	if owner := next.UpstreamIsolation().Owner(true, next.ClaudeKey[1].UpstreamID); owner != "" {
		t.Errorf("ambiguous credential owner = %q, want nobody", owner)
	}
}

// A legacy file with an invalid value fails to load, but a save would replace that
// value and succeed, losing the settings that an unaware client dropped.
func TestSaveRefusesToDropUnreadableIsolation(t *testing.T) {
	const plain = "api-keys: [{api-key: bound}]\nclaude-api-key: [{api-key: up, base-url: \"https://ds.example\"}]\n"
	const isolated = "api-keys: [{api-key: bound, allowed-upstreams: [ds]}]\nclaude-api-key: [{api-key: up, upstream-id: ds, base-url: \"https://ds.example\"}]\n"
	for file, refused := range map[string]bool{
		plain + "port: abc\n": false, isolated + "port: abc\n": true, isolated + "port: 1\n": false,
	} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := SaveConfigPreserveComments(path, parseIsolation(t, plain)); (err != nil) != refused {
			t.Errorf("save error = %v, want refused %v for %s", err, refused, file)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if refused && string(data) != file {
			t.Error("a refused save changed the file")
		}
		if strings.Contains(file, "upstream") && (!strings.Contains(string(data), "upstream-id: ds") || !strings.Contains(string(data), "allowed-upstreams")) {
			t.Errorf("isolation was dropped: %s", data)
		}
	}
}

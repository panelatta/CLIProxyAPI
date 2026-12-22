package config

import (
	"bytes"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// DefaultUpstreamID names the shared pool: every credential that does not come
// from api-keys, plus the api-keys groups that opt in to it.
const DefaultUpstreamID = "default"

// denyAllUpstreams is not a valid upstream ID, so a list holding it matches nothing.
const denyAllUpstreams = "__deny_all__"

// NormalizeUpstreamID returns the canonical form of an upstream ID and whether it is valid.
func NormalizeUpstreamID(id string) (string, bool) {
	id = strings.ToLower(strings.TrimSpace(id))
	if id == "" || len(id) > 64 {
		return id, false
	}
	for i, r := range id {
		alphanumeric := r >= 'a' && r <= 'z' || r >= '0' && r <= '9'
		if !alphanumeric && (i == 0 || r != '-' && r != '_') {
			return id, false
		}
	}
	return id, true
}

// normalizeAllowedUpstreams keeps the order, because the first entry serves the
// plain /v1 paths. Nil means unset; a list that is empty or has an invalid entry
// denies everything instead of falling back to the shared pool.
func normalizeAllowedUpstreams(ids []string) []string {
	if ids == nil {
		return nil
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		normalized, ok := NormalizeUpstreamID(id)
		if !ok {
			return []string{denyAllUpstreams}
		}
		if !slices.Contains(out, normalized) {
			out = append(out, normalized)
		}
	}
	if len(out) == 0 {
		return []string{denyAllUpstreams}
	}
	return out
}

// AllowedUpstreamsForKey returns the ordered upstreams of a client key. Duplicate
// definitions of a key must agree; otherwise nothing is allowed.
func (cfg *SDKConfig) AllowedUpstreamsForKey(key string) []string {
	key = strings.TrimSpace(key)
	var allowed []string
	if cfg != nil && key != "" {
		for _, entry := range cfg.APIKeyEntries {
			if strings.TrimSpace(entry.APIKey) == key {
				allowed = mergeAllowedUpstreams(allowed, normalizeAllowedUpstreams(entry.AllowedUpstreams))
			}
		}
	}
	if allowed == nil {
		return []string{DefaultUpstreamID}
	}
	return allowed
}

func mergeAllowedUpstreams(a, b []string) []string {
	switch {
	case a == nil:
		return b
	case b == nil || slices.Equal(a, b):
		return a
	default:
		return []string{denyAllUpstreams}
	}
}

// upstreamGroup points at the upstream-id of one configured credential.
type upstreamGroup struct {
	family   string
	index    int
	identity string
	baseURL  string
	id       *string
}

func (g upstreamGroup) label() string { return fmt.Sprintf("api-keys.%s[%d]", g.family, g.index) }

func (g upstreamGroup) host() string {
	if parsed, err := url.Parse(g.baseURL); err == nil && parsed.Host != "" {
		return strings.ToLower(parsed.Host)
	}
	// Without a base URL the family's official endpoint is used.
	return g.family + ":" + g.baseURL
}

func (cfg *Config) upstreamGroups() []upstreamGroup {
	if cfg == nil {
		return nil
	}
	var out []upstreamGroup
	add := func(family string, index int, identity, baseURL string, id *string) {
		out = append(out, upstreamGroup{
			family: family, index: index, id: id,
			identity: strings.TrimSpace(identity),
			baseURL:  strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		})
	}
	for i := range cfg.GeminiKey {
		add("gemini", i, cfg.GeminiKey[i].APIKey, cfg.GeminiKey[i].BaseURL, &cfg.GeminiKey[i].UpstreamID)
	}
	for i := range cfg.InteractionsKey {
		add("interactions", i, cfg.InteractionsKey[i].APIKey, cfg.InteractionsKey[i].BaseURL, &cfg.InteractionsKey[i].UpstreamID)
	}
	for i := range cfg.VertexCompatAPIKey {
		add("vertex", i, cfg.VertexCompatAPIKey[i].APIKey, cfg.VertexCompatAPIKey[i].BaseURL, &cfg.VertexCompatAPIKey[i].UpstreamID)
	}
	for i := range cfg.CodexKey {
		add("codex", i, cfg.CodexKey[i].APIKey, cfg.CodexKey[i].BaseURL, &cfg.CodexKey[i].UpstreamID)
	}
	for i := range cfg.ClaudeKey {
		add("claude", i, cfg.ClaudeKey[i].APIKey, cfg.ClaudeKey[i].BaseURL, &cfg.ClaudeKey[i].UpstreamID)
	}
	for i := range cfg.XAIKey {
		add("xai", i, cfg.XAIKey[i].APIKey, cfg.XAIKey[i].BaseURL, &cfg.XAIKey[i].UpstreamID)
	}
	for i := range cfg.MetaKey {
		add("meta", i, cfg.MetaKey[i].APIKey, cfg.MetaKey[i].BaseURL, &cfg.MetaKey[i].UpstreamID)
	}
	for i := range cfg.OpenAICompatibility {
		add("openai-compatibility", i, cfg.OpenAICompatibility[i].Name, cfg.OpenAICompatibility[i].BaseURL, &cfg.OpenAICompatibility[i].UpstreamID)
	}
	return out
}

// UpstreamIDs returns the configured upstream-id of every api-keys credential,
// keyed by family and position.
func (cfg *Config) UpstreamIDs() map[string]map[int]string {
	out := make(map[string]map[int]string)
	for _, group := range cfg.upstreamGroups() {
		if strings.TrimSpace(*group.id) == "" {
			continue
		}
		if out[group.family] == nil {
			out[group.family] = make(map[int]string)
		}
		out[group.family][group.index] = strings.TrimSpace(*group.id)
	}
	return out
}

// UpstreamIsolation decides which upstream owns a credential. It is derived from
// the live configuration for each request, so a reload that swaps the
// configuration before the credentials refuses requests instead of mixing pools.
type UpstreamIsolation struct {
	enabled   bool
	conflicts map[string]struct{}
}

// UpstreamIsolation is enabled as soon as a group or a client key names an
// upstream other than the default one.
func (cfg *Config) UpstreamIsolation() UpstreamIsolation {
	var isolation UpstreamIsolation
	if cfg == nil {
		return isolation
	}
	for _, entry := range cfg.APIKeyEntries {
		isolation.enabled = isolation.enabled || entry.AllowedUpstreams != nil && !slices.Equal(entry.AllowedUpstreams, []string{DefaultUpstreamID})
	}
	hosts := make(map[string]string)
	for _, group := range cfg.upstreamGroups() {
		if strings.TrimSpace(*group.id) == "" {
			continue
		}
		id, ok := NormalizeUpstreamID(*group.id)
		if id == DefaultUpstreamID {
			continue
		}
		isolation.enabled = true
		if !ok {
			continue
		}
		if host, seen := hosts[id]; !seen {
			hosts[id] = group.host()
		} else if host != group.host() {
			if isolation.conflicts == nil {
				isolation.conflicts = make(map[string]struct{})
			}
			isolation.conflicts[id] = struct{}{}
		}
	}
	return isolation
}

// Enabled reports whether any upstream isolation setting is configured.
func (u UpstreamIsolation) Enabled() bool { return u.enabled }

// Owner returns the upstream that owns a credential, or "" when it may serve
// nobody. fromConfig is false for OAuth, file, plugin and runtime credentials.
func (u UpstreamIsolation) Owner(fromConfig bool, id string) string {
	if !fromConfig {
		return DefaultUpstreamID
	}
	if strings.TrimSpace(id) == "" {
		if u.enabled {
			return ""
		}
		return DefaultUpstreamID
	}
	normalized, ok := NormalizeUpstreamID(id)
	if !ok {
		return ""
	}
	if _, conflict := u.conflicts[normalized]; conflict {
		return ""
	}
	return normalized
}

// UpstreamIsolationWarnings describes the settings that leave a credential or a
// client key without a usable upstream. It never includes key values.
func (cfg *Config) UpstreamIsolationWarnings() []string {
	isolation := cfg.UpstreamIsolation()
	if !isolation.enabled {
		return nil
	}
	var warnings []string
	owners := map[string]struct{}{DefaultUpstreamID: {}}
	for _, group := range cfg.upstreamGroups() {
		id, ok := NormalizeUpstreamID(*group.id)
		switch owner := isolation.Owner(true, *group.id); {
		case owner != "":
			owners[owner] = struct{}{}
		case id == "":
			warnings = append(warnings, group.label()+` is not used: it has no upstream-id (set "default" to share it)`)
		case !ok:
			warnings = append(warnings, fmt.Sprintf("%s is not used: invalid upstream-id %q", group.label(), id))
		default:
			warnings = append(warnings, fmt.Sprintf("%s is not used: upstream-id %q is also set on a group with another base-url host", group.label(), id))
		}
	}
	for i, entry := range cfg.APIKeyEntries {
		if entry.AllowedUpstreams == nil {
			continue
		}
		for _, id := range cfg.AllowedUpstreamsForKey(entry.APIKey) {
			if _, ok := owners[id]; id == denyAllUpstreams {
				warnings = append(warnings, fmt.Sprintf("access.api-keys[%d] is refused: allowed-upstreams is empty, invalid or defined twice", i))
			} else if !ok {
				warnings = append(warnings, fmt.Sprintf("access.api-keys[%d] allows upstream %q, which no usable group has", i, id))
			}
		}
	}
	return warnings
}

func mentionsUpstreamIsolation(data []byte) bool {
	return bytes.Contains(data, []byte("upstream-id")) || bytes.Contains(data, []byte("allowed-upstreams"))
}

// PreserveUpstreamIsolation restores the isolation settings that a management
// client dropped because it does not know them. A setting can be changed that way
// but not removed; removal takes an edit of the configuration document itself.
func (cfg *Config) PreserveUpstreamIsolation(previous *Config) {
	if cfg == nil || previous == nil {
		return
	}
	before := previous.upstreamGroups()
	for _, group := range cfg.upstreamGroups() {
		if strings.TrimSpace(*group.id) != "" {
			continue
		}
		if id := previousUpstreamID(before, group); id != "" {
			*group.id = id
		}
	}
	for i := range cfg.APIKeyEntries {
		if cfg.APIKeyEntries[i].AllowedUpstreams != nil {
			continue
		}
		var allowed []string
		for _, entry := range previous.APIKeyEntries {
			if strings.TrimSpace(entry.APIKey) == strings.TrimSpace(cfg.APIKeyEntries[i].APIKey) {
				allowed = mergeAllowedUpstreams(allowed, normalizeAllowedUpstreams(entry.AllowedUpstreams))
			}
		}
		if allowed != nil {
			cfg.APIKeyEntries[i].AllowedUpstreams = slices.Clone(allowed)
		}
	}
}

// previousUpstreamID finds the ID a credential had before. A credential whose key
// was rotated inherits it from its base URL when that is unambiguous.
func previousUpstreamID(before []upstreamGroup, group upstreamGroup) string {
	var exact, sameURL []string
	for _, old := range before {
		if old.family != group.family || old.baseURL != group.baseURL {
			continue
		}
		id, _ := NormalizeUpstreamID(*old.id)
		if !slices.Contains(sameURL, id) {
			sameURL = append(sameURL, id)
		}
		if old.identity == group.identity && !slices.Contains(exact, id) {
			exact = append(exact, id)
		}
	}
	for _, ids := range [][]string{exact, sameURL} {
		if len(ids) == 1 {
			return ids[0]
		}
		if len(ids) > 1 {
			return ""
		}
	}
	return ""
}

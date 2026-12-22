package accesspolicy

import (
	"errors"
	"fmt"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// ForceModelErrorCode identifies requests refused by a force-model policy.
const ForceModelErrorCode = "force_model_not_applicable"

// ForcedModel returns the force-model policy of a client key. With duplicate
// key definitions the first non-empty policy applies, so an entry without one
// cannot lift it.
func ForcedModel(cfg *config.SDKConfig, key string) string {
	key = strings.TrimSpace(key)
	if cfg == nil || key == "" {
		return ""
	}
	for _, entry := range cfg.APIKeyEntries {
		if strings.TrimSpace(entry.APIKey) != key {
			continue
		}
		if model := strings.TrimSpace(entry.ForceModel); model != "" {
			return model
		}
	}
	return ""
}

// ForceModel makes model the only model a JSON request body selects. Bodies
// that a handler or an upstream could read differently are rejected: invalid
// JSON, which the handlers parse leniently, and selector keys that are
// repeated, escaped, or spelled in another case.
func ForceModel(body []byte, model string) ([]byte, error) {
	root := ojson.ParseBytes(body)
	if !root.IsObject() || !ojson.ValidBytes(body) {
		return nil, errors.New("request body must be a JSON object")
	}
	seen := make(map[string]bool)
	ambiguous := ""
	root.ForEach(func(key, _ ojson.Result) bool {
		for _, selector := range []string{"model", "models", "fallbacks", "session"} {
			if !strings.EqualFold(key.String(), selector) {
				continue
			}
			if seen[selector] || key.Raw != `"`+selector+`"` {
				ambiguous = selector
				return false
			}
			seen[selector] = true
		}
		return true
	})
	if ambiguous != "" {
		return nil, fmt.Errorf("request body has an ambiguous %q field", ambiguous)
	}

	doc := ojson.NewDoc(body)
	// Lists of alternate models, e.g. Claude fallbacks or OpenRouter models.
	for _, field := range []string{"models", "fallbacks"} {
		if !seen[field] {
			continue
		}
		if errDelete := doc.Delete(field); errDelete != nil {
			return nil, errDelete
		}
	}
	if errSet := doc.Set("model", model); errSet != nil {
		return nil, errSet
	}
	return doc.Bytes(), nil
}

// ForceSessionModel is ForceModel for Realtime bodies, whose model lives in a
// session object that may be omitted to get the endpoint's default model.
func ForceSessionModel(body []byte, model string) ([]byte, error) {
	// ForceModel validates the outer object; session replaces its model field.
	body, errForce := ForceModel(body, model)
	if errForce != nil {
		return nil, errForce
	}
	session := []byte(`{"type":"realtime"}`)
	if current := ojson.GetBytes(body, "session"); current.Exists() && current.Type != ojson.Null {
		session = []byte(current.Raw)
	}
	session, errForce = ForceModel(session, model)
	if errForce != nil {
		return nil, fmt.Errorf("session: %w", errForce)
	}
	doc := ojson.NewDoc(body)
	if errDelete := doc.Delete("model"); errDelete != nil {
		return nil, errDelete
	}
	if errSet := doc.SetRawBytes("session", session); errSet != nil {
		return nil, errSet
	}
	return doc.Bytes(), nil
}

package openai

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
)

func TestForceResponsesWebsocketModel(t *testing.T) {
	cfg := &config.SDKConfig{}
	h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(cfg, nil))
	const create = `{"type":"response.create","model":"expensive","input":[]}`

	got, errForce := h.forceResponsesWebsocketModel("key", []byte(create))
	if errForce != nil || string(got) != create {
		t.Fatalf("without a policy = %s, %v, want the frame unchanged", got, errForce)
	}

	// A policy added by a config reload applies to the open connection.
	reloaded := *cfg
	reloaded.APIKeyEntries = append(reloaded.APIKeyEntries, config.AccessAPIKeyEntry{APIKey: "key", ForceModel: "cheap"})
	h.UpdateClients(&reloaded)

	for _, tt := range []struct{ name, frame, want string }{
		{"create", create, `{"type":"response.create","model":"cheap","input":[]}`},
		{"append without model", `{"type":"response.append","input":[]}`, `{"type":"response.append","input":[],"model":"cheap"}`},
		{"steer", `{"type":"response.steer","input":"x"}`, `{"type":"response.steer","input":"x"}`},
		{"interrupt", `{"type":"response.interrupt","response_id":"r"}`, `{"type":"response.interrupt","response_id":"r"}`},
		// Interrupts reach the upstream verbatim, where the last type may win.
		{"create behind an interrupt", `{"type":"response.interrupt","response_id":"r","type":"response.create","model":"expensive"}`, `{"type":"response.interrupt","response_id":"r","type":"response.create","model":"cheap"}`},
		{"duplicate model", `{"type":"response.create","model":"cheap","model":"expensive"}`, ""},
		{"invalid JSON", create + `x`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, errForce := h.forceResponsesWebsocketModel("key", []byte(tt.frame))
			if (errForce != nil) != (tt.want == "") || string(got) != tt.want {
				t.Fatalf("frame = %s, %v, want %s", got, errForce, tt.want)
			}
		})
	}
}

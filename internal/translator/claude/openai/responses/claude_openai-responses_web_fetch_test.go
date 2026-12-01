package responses

import (
	"context"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

// --- Tool declarations: Responses web_search / web_fetch -> Claude server tools ---

func claudeToolTypes(out []byte) []string {
	var types []string
	ojson.GetBytesNoCopy(out, "tools").ForEach(func(_, tool ojson.Result) bool {
		types = append(types, tool.Get("type").String()+":"+tool.Get("name").String())
		return true
	})
	return types
}

func TestResponsesWebSearchToolGainsCompanionWebFetch(t *testing.T) {
	raw := []byte(`{"model":"claude-test","input":"read https://go.dev/dl","tools":[
		{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}}},
		{"type":"web_search","filters":{"allowed_domains":["go.dev"]}},
		{"type":"function","name":"after","parameters":{"type":"object","properties":{}}}
	]}`)
	out, err := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	got := claudeToolTypes(out)
	want := []string{":lookup", "web_search_20250305:web_search", "web_fetch_20250910:web_fetch", ":after"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("tools = %v, want %v", got, want)
	}
	fetch := ojson.GetBytesNoCopy(out, "tools.2")
	if domains := fetch.Get("allowed_domains").Raw; domains != `["go.dev"]` {
		t.Fatalf("web_fetch allowed_domains = %s, want the web_search filter", domains)
	}
	if fetch.Get("citations").Exists() || fetch.Get("max_uses").Exists() {
		t.Fatalf("companion web_fetch carries unexpected options: %s", fetch.Raw)
	}
}

func TestResponsesExplicitWebFetchToolMapsToClaudeWebFetch(t *testing.T) {
	raw := []byte(`{"model":"claude-test","input":"hi","tools":[
		{"type":"web_search"},
		{"type":"web_fetch","max_uses":3,"blocked_domains":["example.org"],"max_content_tokens":5000}
	]}`)
	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	got := claudeToolTypes(out)
	want := []string{"web_search_20250305:web_search", "web_fetch_20250910:web_fetch"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("tools = %v, want %v (no duplicate companion)", got, want)
	}
	fetch := ojson.GetBytesNoCopy(out, "tools.1")
	if fetch.Get("max_uses").Int() != 3 || fetch.Get("max_content_tokens").Int() != 5000 || fetch.Get("blocked_domains").Raw != `["example.org"]` {
		t.Fatalf("web_fetch options lost: %s", fetch.Raw)
	}
}

func TestResponsesExplicitWebFetchPrefersAllowedDomains(t *testing.T) {
	raw := []byte(`{"model":"claude-test","input":"hi","tools":[
		{"type":"web_fetch","allowed_domains":["go.dev"],"blocked_domains":["example.org"]}
	]}`)
	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	fetch := ojson.GetBytesNoCopy(out, "tools.0")
	if fetch.Get("allowed_domains").Raw != `["go.dev"]` || fetch.Get("blocked_domains").Exists() {
		t.Fatalf("web_fetch = %s, want allowed_domains only (Anthropic rejects both)", fetch.Raw)
	}
}

func TestResponsesWebFetchCompanionSkippedWhenNameTaken(t *testing.T) {
	raw := []byte(`{"model":"claude-test","input":"hi","tools":[
		{"type":"web_search"},
		{"type":"function","name":"web_fetch","parameters":{"type":"object","properties":{"url":{"type":"string"}}}}
	]}`)
	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	for _, tool := range claudeToolTypes(out) {
		if strings.HasPrefix(tool, "web_fetch_") {
			t.Fatalf("tools = %v: a client web_fetch function must not get a server tool twin", claudeToolTypes(out))
		}
	}
}

func TestResponsesWebFetchCompanionNeedsWebSearch(t *testing.T) {
	for name, tools := range map[string]string{
		"no web search":       `[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}}}]`,
		"web access disabled": `[{"type":"web_search","external_web_access":false}]`,
		"no tools at all":     `[]`,
	} {
		t.Run(name, func(t *testing.T) {
			raw := []byte(`{"model":"claude-test","input":"hi","tools":` + tools + `}`)
			out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
			for _, tool := range claudeToolTypes(out) {
				if strings.HasPrefix(tool, "web_fetch_") {
					t.Fatalf("tools = %v, want no web_fetch", claudeToolTypes(out))
				}
			}
		})
	}
}

func TestInsertClaudeCompanionWebFetchToolShiftsDeferredAnchor(t *testing.T) {
	tools := [][]byte{
		[]byte(`{"type":"web_search_20250305","name":"web_search"}`),
		[]byte(`{"name":"declared"}`),
		[]byte(`{"name":"discovered","defer_loading":true}`),
	}
	got, anchor := insertClaudeCompanionWebFetchTool(tools, 2)
	if len(got) != 4 || ojson.GetBytesNoCopy(got[1], "name").String() != "web_fetch" {
		t.Fatalf("tools = %q, want web_fetch right after web_search", got)
	}
	if anchor != 3 {
		t.Fatalf("anchor = %d, want 3", anchor)
	}

	deferredOnly := [][]byte{[]byte(`{"type":"web_search_20250305","name":"web_search","defer_loading":true}`)}
	if got, _ := insertClaudeCompanionWebFetchTool(deferredOnly, 0); len(got) != 1 {
		t.Fatalf("a deferred web_search must not pull in a loaded web_fetch: %q", got)
	}
}

// --- Claude web_fetch blocks -> Responses web_search_call (open_page) ---

const claudeWebFetchResultContent = `{"type":"web_fetch_result","url":"https://go.dev/dl/","retrieved_at":"2026-12-01T15:28:34+00:00","content":{"type":"document","source":{"type":"text","media_type":"text/plain","data":"Go downloads"},"title":"All releases"}}`

func claudeWebFetchStreamChunks() [][]byte {
	return [][]byte{
		[]byte(`data: {"type":"message_start","message":{"id":"msg_wf","usage":{"input_tokens":1,"output_tokens":0}}}`),
		[]byte(`data: {"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_fetch1","name":"web_fetch","input":{}}}`),
		[]byte(`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":""}}`),
		[]byte(`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"url\": \"https://go.dev/dl/\"}"}}`),
		[]byte(`data: {"type":"content_block_stop","index":0}`),
		[]byte(`data: {"type":"content_block_start","index":1,"content_block":{"type":"web_fetch_tool_result","tool_use_id":"srvtoolu_fetch1","content":` + claudeWebFetchResultContent + `}}`),
		[]byte(`data: {"type":"content_block_stop","index":1}`),
		[]byte(`data: {"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`),
		[]byte(`data: {"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"Go 1.26 is out."}}`),
		[]byte(`data: {"type":"content_block_stop","index":2}`),
		[]byte(`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5,"server_tool_use":{"web_search_requests":0,"web_fetch_requests":1}}}`),
		[]byte(`data: {"type":"message_stop"}`),
	}
}

func assertWebFetchCallItem(t *testing.T, item ojson.Result) {
	t.Helper()
	if got := item.Get("type").String(); got != "web_search_call" {
		t.Fatalf("item type = %q, want web_search_call: %s", got, item.Raw)
	}
	if got := item.Get("id").String(); got != "ws_srvtoolu_fetch1" {
		t.Fatalf("item id = %q", got)
	}
	if got := item.Get("action.type").String(); got != "open_page" {
		t.Fatalf("action.type = %q, want open_page", got)
	}
	if got := item.Get("action.url").String(); got != "https://go.dev/dl/" {
		t.Fatalf("action.url = %q", got)
	}
	if item.Get("action.query").Exists() {
		t.Fatalf("open_page action must not carry a query: %s", item.Get("action").Raw)
	}
	if got := item.Get("status").String(); got != "completed" {
		t.Fatalf("status = %q, want completed", got)
	}
	if got := item.Get("results.type").String(); got != "web_fetch_result" {
		t.Fatalf("results.type = %q, want the fetched page carried verbatim: %s", got, item.Get("results").Raw)
	}
	if got := item.Get("results.content.source.data").String(); got != "Go downloads" {
		t.Fatalf("results page text = %q", got)
	}
}

func TestClaudeWebFetchBlocksBecomeOpenPageItem(t *testing.T) {
	var completed ojson.Result
	var added []ojson.Result
	for _, o := range translateClaudeResponsesStreamThroughRegistry(claudeWebFetchStreamChunks()) {
		ev, data := parseClaudeResponsesSSEEvent(t, o)
		switch ev {
		case "response.output_item.added":
			added = append(added, data)
		case "response.completed":
			completed = data
		}
	}
	if len(added) == 0 || added[0].Get("item.action.type").String() != "open_page" || added[0].Get("item.id").String() != "ws_srvtoolu_fetch1" {
		t.Fatalf("first output_item.added = %v, want an open_page web_search_call", added)
	}
	items := completed.Get("response.output").Array()
	if len(items) != 2 {
		t.Fatalf("output items = %d, want 2: %s", len(items), completed.Get("response.output").Raw)
	}
	assertWebFetchCallItem(t, items[0])
	if got := items[1].Get("content.0.text").String(); got != "Go 1.26 is out." {
		t.Fatalf("message text = %q", got)
	}
}

func TestClaudeWebFetchBlocksBecomeOpenPageItemNonStream(t *testing.T) {
	var lines []string
	for _, chunk := range claudeWebFetchStreamChunks() {
		lines = append(lines, string(chunk))
	}
	out := ConvertClaudeResponseToOpenAIResponsesNonStream(
		context.Background(), "claude-test", nil, nil, []byte(strings.Join(lines, "\n")), nil)
	items := ojson.GetBytesNoCopy(out, "output").Array()
	if len(items) != 2 {
		t.Fatalf("output = %s", ojson.GetBytesNoCopy(out, "output").Raw)
	}
	assertWebFetchCallItem(t, items[0])
}

func TestClaudeWebFetchErrorResultKeepsErrorObject(t *testing.T) {
	chunks := [][]byte{
		[]byte(`data: {"type":"message_start","message":{"id":"msg_wf_err","usage":{"input_tokens":1,"output_tokens":0}}}`),
		[]byte(`data: {"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_e","name":"web_fetch","input":{}}}`),
		[]byte(`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"url\":\"https://bad.example/\"}"}}`),
		[]byte(`data: {"type":"content_block_stop","index":0}`),
		[]byte(`data: {"type":"content_block_start","index":1,"content_block":{"type":"web_fetch_tool_result","tool_use_id":"srvtoolu_e","content":{"type":"web_fetch_tool_result_error","error_code":"url_not_accessible"}}}`),
		[]byte(`data: {"type":"content_block_stop","index":1}`),
		[]byte(`data: {"type":"message_stop"}`),
	}
	var completed ojson.Result
	for _, o := range translateClaudeResponsesStreamThroughRegistry(chunks) {
		if ev, data := parseClaudeResponsesSSEEvent(t, o); ev == "response.completed" {
			completed = data
		}
	}
	item := completed.Get("response.output.0")
	if item.Get("action.url").String() != "https://bad.example/" || item.Get("results.error_code").String() != "url_not_accessible" {
		t.Fatalf("item = %s", item.Raw)
	}
}

// --- Responses open_page web_search_call -> Claude web_fetch blocks ---

func TestWebFetchCallItemReplaysAsClaudeWebFetchBlocks(t *testing.T) {
	raw := responsesRequestFromItems(
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"read https://go.dev/dl/"}]}`,
		`{"type":"web_search_call","id":"ws_srvtoolu_fetch1","status":"completed","action":{"type":"open_page","url":"https://go.dev/dl/"},"results":`+claudeWebFetchResultContent+`}`,
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Go 1.26 is out."}]}`,
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"thanks"}]}`,
	)
	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	if got := claudeAssistantBlockTypes(t, out); strings.Join(got, ",") != "server_tool_use,web_fetch_tool_result,text" {
		t.Fatalf("assistant blocks = %v", got)
	}
	use := ojson.GetBytesNoCopy(out, "messages.1.content.0")
	if use.Get("id").String() != "srvtoolu_fetch1" || use.Get("name").String() != "web_fetch" || use.Get("input.url").String() != "https://go.dev/dl/" {
		t.Fatalf("server_tool_use = %s", use.Raw)
	}
	result := ojson.GetBytesNoCopy(out, "messages.1.content.1")
	if result.Get("tool_use_id").String() != "srvtoolu_fetch1" || result.Get("content").Raw != claudeWebFetchResultContent {
		t.Fatalf("web_fetch_tool_result = %s, want the original content verbatim", result.Raw)
	}
}

func TestWebFetchCallWithoutContentReplaysAsUnavailable(t *testing.T) {
	// Codex keeps id and action but drops results.
	raw := responsesRequestFromItems(
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"read it"}]}`,
		`{"type":"web_search_call","id":"ws_srvtoolu_fetch1","status":"completed","action":{"type":"open_page","url":"https://go.dev/dl/"}}`,
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"and?"}]}`,
	)
	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	result := ojson.GetBytesNoCopy(out, "messages.1.content.1")
	if result.Get("type").String() != "web_fetch_tool_result" ||
		result.Get("content.type").String() != "web_fetch_tool_result_error" ||
		result.Get("content.error_code").String() != "unavailable" {
		t.Fatalf("result = %s, want an unavailable web_fetch error", result.Raw)
	}
}

func TestPausedWebFetchReplaysWithoutResult(t *testing.T) {
	raw := responsesRequestFromItems(
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"read it"}]}`,
		`{"type":"web_search_call","id":"ws_srvtoolu_fetch1","status":"in_progress","action":{"type":"open_page","url":"https://go.dev/dl/"}}`,
	)
	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", raw, false)
	if got := claudeAssistantBlockTypes(t, out); strings.Join(got, ",") != "server_tool_use" {
		t.Fatalf("assistant blocks = %v, want the paused fetch alone", got)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.1.content.0.name").String(); got != "web_fetch" {
		t.Fatalf("paused server_tool_use name = %q", got)
	}
}

func TestClaudeWebFetchRoundTripsThroughResponses(t *testing.T) {
	var completed ojson.Result
	for _, o := range translateClaudeResponsesStreamThroughRegistry(claudeWebFetchStreamChunks()) {
		if ev, data := parseClaudeResponsesSSEEvent(t, o); ev == "response.completed" {
			completed = data
		}
	}
	items := []string{`{"type":"message","role":"user","content":[{"type":"input_text","text":"read https://go.dev/dl/"}]}`}
	completed.Get("response.output").ForEach(func(_, item ojson.Result) bool {
		items = append(items, item.Raw)
		return true
	})
	items = append(items, `{"type":"message","role":"user","content":[{"type":"input_text","text":"thanks"}]}`)
	out, _ := ConvertOpenAIResponsesRequestToClaude("claude-test", responsesRequestFromItems(items...), false)

	blocks := ojson.GetBytesNoCopy(out, "messages.1.content")
	if blocks.Get("0.name").String() != "web_fetch" || blocks.Get("0.input.url").String() != "https://go.dev/dl/" {
		t.Fatalf("server_tool_use = %s", blocks.Get("0").Raw)
	}
	if blocks.Get("1.content").Raw != claudeWebFetchResultContent {
		t.Fatalf("web_fetch_tool_result content = %s", blocks.Get("1.content").Raw)
	}
}

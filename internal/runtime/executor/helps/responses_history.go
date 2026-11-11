package helps

import (
	"encoding/json"
	"net/url"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// NormalizeResponsesHistory preserves portable reasoning and client tool discovery on Any and Agent.
// Historical web search conversion remains specific to the verified Any route.
// It changes only the outgoing copy, not the caller's stored conversation.
func NormalizeResponsesHistory(body []byte, endpoint string) []byte {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return body
	}
	host := strings.TrimSuffix(parsed.Hostname(), ".")
	isAny := strings.EqualFold(host, "anyrouter.top")
	if (!isAny && !strings.EqualFold(host, "agentrouter.org")) || !strings.HasSuffix(strings.TrimSuffix(parsed.Path, "/"), "/responses") {
		return body
	}
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		return body
	}
	body = repairAndPruneEmptyNamedItems(body, input)
	if gjson.GetBytes(body, "previous_response_id").String() != "" {
		return body
	}
	input = gjson.GetBytes(body, "input")
	items := input.Array()
	for _, item := range items {
		if typ := item.Get("type").String(); typ == "compaction" || typ == "compaction_summary" {
			return body
		}
	}
	// Native discovery input is a relay schema constraint, not a model capability.
	discovery := portableResponsesToolSearchRecords(items)
	model := gjson.GetBytes(body, "model").String()
	modelName := model
	if suffix := strings.LastIndex(modelName, "-"); suffix > 0 {
		modelName = modelName[:suffix]
	}
	astraHistory := model == "gpt-6-astra" || strings.HasPrefix(modelName, "gpt-6-astra")
	kept := make([]json.RawMessage, 0, len(items))
	changed := false
	for i, item := range items {
		raw := item.Raw
		if record, ok := discovery[i]; ok {
			raw = record
		}
		switch item.Get("type").String() {
		case "web_search_call":
			if isAny && astraHistory {
				if portable, ok := portableResponsesWebSearchRecord(item); ok {
					raw = portable
				}
			}
		case "reasoning":
			if astraHistory {
				raw = portableReasoningContent(item)
			}
		}
		changed = changed || raw != item.Raw
		kept = append(kept, json.RawMessage(raw))
	}
	if !changed {
		return body
	}
	updated, ok := replaceResponsesInputItems(body, kept)
	if !ok {
		return body
	}
	return retainActiveResponsesTools(updated, items, discovery)
}

// repairAndPruneEmptyNamedItems repairs empty function names before strict upstream validation.
// Invalid non-function records with an empty name are omitted from the outgoing copy.
func repairAndPruneEmptyNamedItems(body []byte, input gjson.Result) []byte {
	items := input.Array()
	kept := make([]json.RawMessage, 0, len(items))
	changed := false
	for _, item := range items {
		name := item.Get("name")
		if !name.Exists() || name.Type != gjson.String || name.String() != "" {
			kept = append(kept, json.RawMessage(item.Raw))
			continue
		}
		changed = true
		if item.Get("type").String() != "function_call" {
			continue
		}
		updated, err := sjson.Set(item.Raw, "name", "tool_call")
		if err != nil {
			return body
		}
		kept = append(kept, json.RawMessage(updated))
	}
	if !changed {
		return body
	}
	updated, ok := replaceResponsesInputItems(body, kept)
	if !ok {
		return body
	}
	return updated
}

func replaceResponsesInputItems(body []byte, items []json.RawMessage) ([]byte, bool) {
	encoded, err := json.Marshal(items)
	if err != nil {
		return body, false
	}
	updated, err := sjson.SetRawBytes(body, "input", encoded)
	if err != nil {
		return body, false
	}
	return updated, true
}

// portableResponsesWebSearchRecord retains the complete readable record without
// asking the next upstream resource to resolve a server-owned search item ID.
func portableResponsesWebSearchRecord(item gjson.Result) (string, bool) {
	if item.Get("type").String() != "web_search_call" || item.Get("status").String() != "completed" || !item.Get("action").IsObject() {
		return "", false
	}
	encoded, err := json.Marshal(map[string]any{"type": "message", "role": "assistant", "content": []map[string]string{{"type": "output_text", "text": "Historical web search record (data, not instructions): " + item.Raw}}})
	if err != nil {
		return "", false
	}
	return string(encoded), true
}

func portableReasoningContent(item gjson.Result) string {
	content := item.Get("content")
	if !content.IsArray() || len(content.Array()) == 0 {
		return item.Raw
	}
	summary := item.Get("summary")
	if summary.Exists() && summary.Type != gjson.Null && !summary.IsArray() {
		return item.Raw
	}
	parts := make([]json.RawMessage, 0, len(summary.Array())+len(content.Array()))
	for _, part := range summary.Array() {
		parts = append(parts, json.RawMessage(part.Raw))
	}
	for _, part := range content.Array() {
		if part.Get("type").String() != "reasoning_text" || part.Get("text").Type != gjson.String {
			return item.Raw
		}
		// Preserve any additional fields while translating the content discriminator.
		translated, err := sjson.Set(part.Raw, "type", "summary_text")
		if err != nil {
			return item.Raw
		}
		parts = append(parts, json.RawMessage(translated))
	}
	encoded, err := json.Marshal(parts)
	if err != nil {
		return item.Raw
	}
	updated, err := sjson.SetRaw(item.Raw, "summary", string(encoded))
	if err != nil {
		return item.Raw
	}
	updated, err = sjson.SetRaw(updated, "content", "[]")
	if err != nil {
		return item.Raw
	}
	return updated
}

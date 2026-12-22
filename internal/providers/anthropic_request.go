package providers

import (
	"encoding/json"
	"strings"
)

// CacheBoundaryMarker separates stable from dynamic prompt content.
// Exported so agent package can assert consistency (agent has its own copy
// to avoid circular import; agent_test verifies they match).
const CacheBoundaryMarker = "<!-- GOCLAW_CACHE_BOUNDARY -->"

// splitSystemPromptForCache splits a system prompt at the cache boundary marker.
// Returns 2 blocks if boundary found: stable (with cache_control) + dynamic (without).
// Returns 1 block with cache_control if no boundary (backwards compat).
func splitSystemPromptForCache(content string) []map[string]any {
	ephemeral := map[string]any{"type": "ephemeral"}
	before, after, ok := strings.Cut(content, CacheBoundaryMarker)
	if !ok {
		return []map[string]any{
			{"type": "text", "text": content, "cache_control": ephemeral},
		}
	}
	stable := strings.TrimSpace(before)
	dynamic := strings.TrimSpace(after)
	blocks := []map[string]any{
		{"type": "text", "text": stable, "cache_control": ephemeral},
	}
	if dynamic != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": dynamic})
	}
	return blocks
}

// buildRawBlock reconstructs a complete content block from streaming data.
// This is needed to preserve thinking blocks (with signatures) for tool use passback.
func (p *AnthropicProvider) buildRawBlock(blockType string, result *ChatResponse, toolCallJSON map[int]string, _ int) json.RawMessage {
	switch blockType {
	case "thinking":
		block := map[string]any{
			"type":     "thinking",
			"thinking": result.Thinking,
		}
		if result.ThinkingSignature != "" {
			block["signature"] = result.ThinkingSignature
		}
		if b, err := json.Marshal(block); err == nil {
			return b
		}
	case "text":
		block := map[string]any{
			"type": "text",
			"text": result.Content,
		}
		if b, err := json.Marshal(block); err == nil {
			return b
		}
	case "tool_use":
		if len(result.ToolCalls) > 0 {
			tc := result.ToolCalls[len(result.ToolCalls)-1]
			// Parse accumulated JSON for this tool call
			args := make(map[string]any)
			for i, rawJSON := range toolCallJSON {
				if i == len(result.ToolCalls)-1 && rawJSON != "" {
					_ = json.Unmarshal([]byte(rawJSON), &args)
				}
			}
			block := map[string]any{
				"type":  "tool_use",
				"id":    tc.ID,
				"name":  tc.Name,
				"input": args,
			}
			if b, err := json.Marshal(block); err == nil {
				return b
			}
		}
	case "redacted_thinking":
		// Pass through as-is (we don't have the encrypted data in streaming)
		block := map[string]any{
			"type": "redacted_thinking",
		}
		if b, err := json.Marshal(block); err == nil {
			return b
		}
	}
	return nil
}

func (p *AnthropicProvider) buildRequestBody(model string, req ChatRequest, stream bool) map[string]any {
	// Separate system messages and build conversation messages
	var systemBlocks []map[string]any
	var messages []map[string]any

	for _, msg := range req.Messages {
		switch msg.Role {
		case "system":
			systemBlocks = append(systemBlocks, splitSystemPromptForCache(msg.Content)...)

		case "user":
			if len(msg.Images) > 0 || len(msg.Videos) > 0 {
				var blocks []map[string]any
				for _, img := range msg.Images {
					blocks = append(blocks, map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": img.MimeType,
							"data":       img.Data,
						},
					})
				}
				// Videos are not supported by Anthropic, they are omitted here.
				if msg.Content != "" {
					blocks = append(blocks, map[string]any{
						"type": "text",
						"text": msg.Content,
					})
				}
				messages = append(messages, map[string]any{
					"role":    "user",
					"content": blocks,
				})
			} else {
				messages = append(messages, map[string]any{
					"role":    "user",
					"content": msg.Content,
				})
			}

		case "assistant":
			// If we have raw content blocks (from Anthropic thinking), use them directly
			// to preserve thinking blocks + signatures for tool use passback.
			if msg.RawAssistantContent != nil {
				var rawBlocks []json.RawMessage
				if json.Unmarshal(msg.RawAssistantContent, &rawBlocks) == nil && len(rawBlocks) > 0 {
					messages = append(messages, map[string]any{
						"role":    "assistant",
						"content": rawBlocks,
					})
					continue
				}
			}

			var blocks []map[string]any
			if msg.Content != "" {
				blocks = append(blocks, map[string]any{
					"type": "text",
					"text": msg.Content,
				})
			}
			for _, tc := range msg.ToolCalls {
				blocks = append(blocks, map[string]any{
					"type":  "tool_use",
					"id":    tc.ID,
					"name":  tc.Name,
					"input": tc.Arguments,
				})
			}
			messages = append(messages, map[string]any{
				"role":    "assistant",
				"content": blocks,
			})

		case "tool":
			messages = append(messages, map[string]any{
				"role": "user",
				"content": []map[string]any{
					{
						"type":        "tool_result",
						"tool_use_id": msg.ToolCallID,
						"content":     msg.Content,
					},
				},
			})
		}
	}

	body := map[string]any{
		"model":      model,
		"max_tokens": 4096,
		"messages":   messages,
	}

	if stream {
		body["stream"] = true
	}

	if len(systemBlocks) > 0 {
		body["system"] = systemBlocks
	}

	// Translate tools to Anthropic format
	if len(req.Tools) > 0 {
		var tools []map[string]any
		for _, t := range req.Tools {
			cleanedParams := CleanSchemaForProvider("anthropic", t.Function.Parameters)
			tool := map[string]any{
				"name":         t.Function.Name,
				"description":  t.Function.Description,
				"input_schema": cleanedParams,
			}
			tools = append(tools, tool)
		}
		// Add cache_control breakpoint to the last tool (caches tool definitions prefix).
		if len(tools) > 0 {
			tools[len(tools)-1]["cache_control"] = map[string]any{"type": "ephemeral"}
		}
		body["tools"] = tools
	}

	// Merge options
	if v, ok := req.Options[OptMaxTokens]; ok {
		body["max_tokens"] = v
	}
	if v, ok := req.Options[OptTemperature]; ok {
		if !anthropicSkipsTemperature(model) {
			body["temperature"] = v
		}
	}

	// Enable extended/adaptive thinking if thinking_level is set
	if level, ok := req.Options[OptThinkingLevel].(string); ok && level != "" && level != "off" {
		if anthropicUsesAdaptiveThinking(model) {
			body["thinking"] = map[string]any{"type": "adaptive"}
			if effort := anthropicAdaptiveEffort(level); effort != "" {
				body["output_config"] = map[string]any{"effort": effort}
			}
			// Anthropic rejects temperature when thinking is enabled (and on 4.6+ / 5.x in general).
			delete(body, "temperature")
			// Adaptive thinking tokens count against max_tokens; ensure headroom.
			if maxTok, ok := body["max_tokens"].(int); !ok || maxTok < 16384 {
				body["max_tokens"] = 16384
			}
		} else {
			budget := anthropicThinkingBudget(level)
			body["thinking"] = map[string]any{
				"type":          "enabled",
				"budget_tokens": budget,
			}
			// Anthropic requires no temperature when thinking is enabled
			delete(body, "temperature")
			// Ensure max_tokens accommodates thinking budget + response
			if maxTok, ok := body["max_tokens"].(int); !ok || maxTok < budget+4096 {
				body["max_tokens"] = budget + 8192
			}
		}
	}

	return body
}

// parseClaudeMajorMinor extracts the family ("opus", "sonnet", "haiku", "fable"),
// major version, and minor version from a Claude model ID (e.g. "claude-opus-4-7-20260501").
func parseClaudeMajorMinor(model string) (family string, major, minor int, ok bool) {
	m := strings.ToLower(model)
	for _, f := range []string{"opus", "sonnet", "haiku", "fable"} {
		after, matched := strings.CutPrefix(m, "claude-"+f+"-")
		if !matched {
			continue
		}
		maj, majLen := parseLeadingInt(after)
		if majLen == 0 || majLen >= len(after) || after[majLen] != '-' {
			continue
		}
		minVal, minLen := parseLeadingInt(after[majLen+1:])
		if minLen == 0 {
			continue
		}
		return f, maj, minVal, true
	}
	return "", 0, 0, false
}

func parseLeadingInt(s string) (val, n int) {
	for _, c := range s {
		if c < '0' || c > '9' {
			break
		}
		val = val*10 + int(c-'0')
		n++
	}
	return val, n
}

// anthropicSkipsTemperature reports whether the Messages API rejects sampling
// parameters for this model. Claude Opus/Sonnet 4.6+, Opus 4.7+, and all 5.x
// models return HTTP 400 when temperature (and top_p/top_k) are included.
func anthropicSkipsTemperature(model string) bool {
	family, major, minor, ok := parseClaudeMajorMinor(model)
	if !ok {
		return false
	}
	if major >= 5 {
		return true
	}
	return major == 4 && minor >= 6 && (family == "opus" || family == "sonnet")
}

// anthropicUsesAdaptiveThinking reports whether the model uses adaptive thinking
// (type: "adaptive" + output_config.effort) instead of manual budget_tokens.
func anthropicUsesAdaptiveThinking(model string) bool {
	family, major, minor, ok := parseClaudeMajorMinor(model)
	if !ok {
		return false
	}
	if major >= 5 {
		return true
	}
	return major == 4 && minor >= 7 && (family == "opus" || family == "sonnet")
}

// anthropicAdaptiveEffort maps GoClaw thinking levels to Anthropic output_config.effort.
// Returns "" for "none" or "auto" so output_config is omitted.
func anthropicAdaptiveEffort(level string) string {
	switch level {
	case "minimal", "low":
		return "low"
	case "medium":
		return "medium"
	case "high":
		return "high"
	case "xhigh":
		return "xhigh"
	case "none", "auto":
		return ""
	default:
		return "medium"
	}
}

// anthropicThinkingBudget maps a thinking level to a token budget.
func anthropicThinkingBudget(level string) int {
	switch level {
	case "low":
		return 4096
	case "medium":
		return 10000
	case "high":
		return 32000
	default:
		return 10000
	}
}

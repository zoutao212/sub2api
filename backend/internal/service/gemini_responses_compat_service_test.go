package service

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGeminiResponseToResponsesTextAndUsage(t *testing.T) {
	geminiResp := map[string]any{
		"candidates": []any{map[string]any{
			"content":      map[string]any{"parts": []any{map[string]any{"text": "Hello"}}},
			"finishReason": "STOP",
		}},
		"usageMetadata": map[string]any{"promptTokenCount": 10, "candidatesTokenCount": 5},
	}
	raw, err := json.Marshal(geminiResp)
	require.NoError(t, err)

	got, usage, err := geminiResponseToResponses(geminiResp, "gemini-test", raw, nil)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.NotNil(t, usage)
	require.Equal(t, 10, usage.InputTokens)
	require.Equal(t, 5, usage.OutputTokens)

	out, err := json.Marshal(got)
	require.NoError(t, err)
	require.Contains(t, string(out), "Hello")
}

func TestGeminiResponseToResponsesFunctionCall(t *testing.T) {
	geminiResp := map[string]any{
		"candidates": []any{map[string]any{
			"content": map[string]any{"parts": []any{
				map[string]any{"functionCall": map[string]any{"name": "get_weather", "args": map[string]any{"city": "Paris"}}},
			}},
			"finishReason": "STOP",
		}},
	}
	raw, err := json.Marshal(geminiResp)
	require.NoError(t, err)

	got, _, err := geminiResponseToResponses(geminiResp, "gemini-test", raw, nil)
	require.NoError(t, err)

	out, err := json.Marshal(got)
	require.NoError(t, err)
	var parsed struct {
		Output []struct {
			Type      string `json:"type"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"output"`
	}
	require.NoError(t, json.Unmarshal(out, &parsed))
	require.Len(t, parsed.Output, 1)
	require.Equal(t, "function_call", parsed.Output[0].Type)
	require.Equal(t, "get_weather", parsed.Output[0].Name)
	require.JSONEq(t, `{"city":"Paris"}`, parsed.Output[0].Arguments)
}

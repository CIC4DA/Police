package openai_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/CIC4DA/police/internal/llm"
	"github.com/CIC4DA/police/internal/llm/openai"
)

// These tests call a real Ollama, so they run only when POLICE_TEST_OLLAMA names one.

// ollamaClient returns a Client for model at that server, or skips the test.
func ollamaClient(t *testing.T, model string) *openai.Client {
	t.Helper()
	base := os.Getenv("POLICE_TEST_OLLAMA")
	if base == "" {
		t.Skip("set POLICE_TEST_OLLAMA (such as http://localhost:11434/v1) to run against a real Ollama")
	}
	c, err := openai.New(openai.Config{BaseURL: base, Model: model})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

// testModel is POLICE_TEST_MODEL, or the model Police is tuned for.
func testModel() string {
	if m := os.Getenv("POLICE_TEST_MODEL"); m != "" {
		return m
	}
	return "qwen2.5-coder:7b"
}

func TestOllamaComplete(t *testing.T) {
	c := ollamaClient(t, testModel())
	resp, err := c.Complete(t.Context(), llm.Request{
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: "Reply with one JSON object and nothing else."},
			{Role: llm.RoleUser, Content: `What is 2 + 2? Reply as {"answer": <number>}.`},
		},
		Temperature: new(0.0),
		JSON:        true,
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	t.Logf("reply %q (%s), %d prompt and %d completion tokens",
		resp.Text, resp.FinishReason, resp.PromptTokens, resp.CompletionTokens)

	var got struct {
		Answer int `json:"answer"`
	}
	if err := json.Unmarshal([]byte(resp.Text), &got); err != nil {
		t.Fatalf("reply is not the JSON asked for: %v", err)
	}
	if got.Answer != 4 {
		t.Errorf("answer = %d, want 4", got.Answer)
	}
	if resp.FinishReason != "stop" {
		t.Errorf("FinishReason = %q, want stop", resp.FinishReason)
	}
	if resp.PromptTokens == 0 || resp.CompletionTokens == 0 {
		t.Errorf("token counts = %d and %d, want both above 0", resp.PromptTokens, resp.CompletionTokens)
	}
}

func TestOllamaModelNotFound(t *testing.T) {
	// Checks that Ollama's real error body has the shape errorReply reads.
	c := ollamaClient(t, "police-no-such-model")
	_, err := c.Complete(t.Context(), llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}})

	var apiErr *openai.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v (%T), want an *APIError", err, err)
	}
	if apiErr.StatusCode != http.StatusNotFound || !strings.Contains(apiErr.Message, "not found") {
		t.Errorf("got %d %q, want 404 and a message saying the model was not found", apiErr.StatusCode, apiErr.Message)
	}
}

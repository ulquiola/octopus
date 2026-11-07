package relay

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/tidwall/gjson"
)

// TestMessageToChatStreamUsage 验证客户端使用 Anthropic Message 协议、上游只有 OpenAI Chat 时,
// 转换后的请求会要求上游附带用量, 且聚合出的 Token 数正确。
func TestMessageToChatStreamUsage(t *testing.T) {
	var includeUsage bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		includeUsage = gjson.GetBytes(body, "stream_options.include_usage").Bool()

		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []string{
			`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":null}]}`,
			`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":123,"completion_tokens":7,"total_tokens":130}}`,
			`[DONE]`,
		} {
			if _, err := fmt.Fprintf(w, "data: %s\n\n", event); err != nil {
				t.Error(err)
				return
			}
		}
	}))
	defer server.Close()

	channel := model.Channel{ChannelConfig: model.ChannelConfig{
		BaseURL:                  server.URL,
		OpenAIChatCompletionPath: "/v1/chat/completions",
	}}
	key := model.ChannelKey{ChannelKeyConfig: model.ChannelKeyConfig{Key: "test-key"}}
	grant := model.ChannelGrant{Protocols: model.ProtocolOpenAIChatCompletion}
	outbound, _, passthrough, err := buildOutbound(channel, grant, key, model.ProtocolAnthropicMessage)
	if err != nil {
		t.Fatal(err)
	}
	if passthrough {
		t.Fatal("message request must be converted to chat")
	}

	raw := &httpclient.Request{
		Method:    http.MethodPost,
		Headers:   http.Header{"Content-Type": []string{"application/json"}},
		Body:      []byte(`{"model":"claude-x","stream":true,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`),
		APIFormat: llm.APIFormatAnthropicMessage.String(),
	}
	result, err := sendConverted(context.Background(), llm.APIFormatAnthropicMessage, raw, channel, outbound, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if result.events != nil {
			result.events.Close()
		}
	}()

	if !includeUsage {
		t.Fatal("converted chat request did not request stream usage")
	}

	chunks := []*httpclient.StreamEvent{result.first}
	for result.events.Next() {
		chunks = append(chunks, result.events.Current())
	}
	if err := result.events.Err(); err != nil {
		t.Fatal(err)
	}

	_, meta, err := anthropic.NewInboundTransformer().AggregateStreamChunks(context.Background(), chunks)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Usage == nil {
		t.Fatal("aggregated usage is nil")
	}
	if meta.Usage.PromptTokens != 123 || meta.Usage.CompletionTokens != 7 {
		t.Fatalf("usage = %d/%d, want 123/7", meta.Usage.PromptTokens, meta.Usage.CompletionTokens)
	}
}
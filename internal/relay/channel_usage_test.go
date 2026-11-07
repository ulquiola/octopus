package relay

import (
	"testing"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/tidwall/gjson"
)

// TestApplyChannelConfigRequestsStreamUsage 复现 Claude Code 走 Anthropic Message 协议、
// 上游授权只有 OpenAI Chat 时, 转换后的流式请求没有要求上游附带用量, 导致日志 Token 为 1/0 的问题。
func TestApplyChannelConfigRequestsStreamUsage(t *testing.T) {
	tests := []struct {
		name      string
		format    llm.APIFormat
		body      string
		override  string
		wantUsage bool
	}{
		{
			name:      "chat stream",
			format:    llm.APIFormatOpenAIChatCompletion,
			body:      `{"model":"m","stream":true}`,
			wantUsage: true,
		},
		{
			name:      "chat non-stream",
			format:    llm.APIFormatOpenAIChatCompletion,
			body:      `{"model":"m","stream":false}`,
			wantUsage: false,
		},
		{
			name:      "anthropic stream",
			format:    llm.APIFormatAnthropicMessage,
			body:      `{"model":"m","stream":true}`,
			wantUsage: false,
		},
		{
			name:      "channel override wins",
			format:    llm.APIFormatOpenAIChatCompletion,
			body:      `{"model":"m","stream":true}`,
			override:  `{"stream_options":{"include_usage":false}}`,
			wantUsage: false,
		},
		{
			name:      "non-object stream options",
			format:    llm.APIFormatOpenAIChatCompletion,
			body:      `{"model":"m","stream":true,"stream_options":false}`,
			wantUsage: true,
		},
		{
			name:      "existing stream options preserved",
			format:    llm.APIFormatOpenAIChatCompletion,
			body:      `{"model":"m","stream":true,"stream_options":{"continuous_usage_stats":true}}`,
			wantUsage: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := &httpclient.Request{
				APIFormat: tt.format.String(),
				Body:      []byte(tt.body),
			}
			channel := model.Channel{
				ChannelConfig: model.ChannelConfig{ParamOverride: tt.override},
			}
			if err := applyChannelConfig(channel, request); err != nil {
				t.Fatal(err)
			}
			if got := gjson.GetBytes(request.Body, "stream_options.include_usage").Bool(); got != tt.wantUsage {
				t.Fatalf("include_usage = %v, want %v; body = %s", got, tt.wantUsage, request.Body)
			}
		})
	}
}

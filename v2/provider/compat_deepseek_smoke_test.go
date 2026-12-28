package provider

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gtkit/json/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeepSeekSmoke(t *testing.T) {
	apiKey := os.Getenv("DEEPSEEK_API_KEY")
	if apiKey == "" {
		t.Skip("set DEEPSEEK_API_KEY to run DeepSeek smoke test")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	p, err := NewProviderFromPreset(ProviderDeepSeek, apiKey, "deepseek-v4-flash")
	require.NoError(t, err)

	resp, err := p.Chat(ctx, &ChatRequest{
		Messages: []Message{
			SystemText("只输出简短答案。"),
			UserText("回复 ok"),
		},
		MaxTokens: 1024,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.NotEmpty(t, resp.Content)
	assert.NotZero(t, resp.Usage.TotalTokens)
}

// TestDeepSeekCacheUsageSmoke 检查统一用量是否记录了标准或专有字段提供的命中量。
// 同一长 prompt 连续调用两次，第二次预期命中 DeepSeek 自动缓存（命中粒度 64 token）。
func TestDeepSeekCacheUsageSmoke(t *testing.T) {
	apiKey := os.Getenv("DEEPSEEK_API_KEY")
	if apiKey == "" {
		t.Skip("set DEEPSEEK_API_KEY to run DeepSeek cache usage smoke test")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	p, err := NewProviderFromPreset(ProviderDeepSeek, apiKey, "deepseek-v4-flash")
	require.NoError(t, err)

	// prompt 需超过缓存最小粒度（64 token），用重复长文本保证。
	longSystem := strings.Repeat("你是一个严谨的办公助手，回答保持简短、准确、专业。", 30)
	req := &ChatRequest{
		Messages: []Message{
			SystemText(longSystem),
			UserText("回复 ok"),
		},
		MaxTokens: 1024,
	}

	first, err := p.Chat(ctx, req)
	require.NoError(t, err)
	require.NotZero(t, first.Usage.TotalTokens)

	second, err := p.Chat(ctx, req)
	require.NoError(t, err)
	require.NotZero(t, second.Usage.TotalTokens)

	// 两种来源都可能产生非零统计，不能据此反推平台返回了哪个字段。
	t.Logf("第二次调用 PromptTokens=%d CacheReadTokens=%d",
		second.Usage.PromptTokens, second.Usage.CacheReadTokens)
	if second.Usage.CacheReadTokens == 0 {
		t.Log("本次没有观测到缓存命中量")
	}
}

// TestDeepSeekStreamUsageSmoke 真实验证国内平台的流式计费链路：
// include_usage 自动下发、收尾 chunk 携带 usage、stream_complete 事件
// 携带有效模型名与相同 usage。
func TestDeepSeekStreamUsageSmoke(t *testing.T) {
	apiKey := os.Getenv("DEEPSEEK_API_KEY")
	if apiKey == "" {
		t.Skip("set DEEPSEEK_API_KEY to run DeepSeek stream usage smoke test")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	base, err := NewProviderFromPreset(ProviderDeepSeek, apiKey, "deepseek-v4-flash")
	require.NoError(t, err)

	var complete ObserveEvent
	observed := WithObservability(base, ObserveOptions{
		OnEvent: func(_ context.Context, event ObserveEvent) {
			if event.Operation == ObserveOperationStreamComplete {
				complete = event
			}
		},
	})

	stream, err := observed.ChatStream(ctx, &ChatRequest{
		Messages:  []Message{SystemText("只输出简短答案。"), UserText("回复 ok")},
		MaxTokens: 1024,
	})
	require.NoError(t, err)

	var usage Usage
	var content strings.Builder
	for {
		chunk, err := stream.Recv()
		if err != nil {
			require.ErrorIs(t, err, io.EOF)
			break
		}
		content.WriteString(chunk.Delta)
		if chunk.Usage != (Usage{}) {
			usage = chunk.Usage
		}
	}
	require.NoError(t, stream.Close())

	assert.NotEmpty(t, content.String())
	// include_usage 生效的直接证据：流尾部拿到非零 usage。
	require.NotZero(t, usage.TotalTokens, "未收到流式 usage——检查平台是否支持 stream_options.include_usage")
	assert.Positive(t, usage.PromptTokens)
	assert.Positive(t, usage.CompletionTokens)

	// 计费事件链路：stream_complete 携带相同 usage、请求模型与实际模型。
	// 注意：平台可能把请求别名解析为具体版本回传（如 deepseek-chat → deepseek-v4-flash），
	// 定价口径用 RequestModel，Model 留作审计。
	assert.Equal(t, ObserveOperationStreamComplete, complete.Operation)
	assert.Equal(t, usage, complete.Usage)
	assert.Equal(t, "deepseek-v4-flash", complete.RequestModel)
	assert.NotEmpty(t, complete.Model)
	assert.Equal(t, StreamFinishEOF, complete.StreamFinish)
	t.Logf("流式计费链路实测：usage=%+v request_model=%s effective_model=%s request_id=%s",
		usage, complete.RequestModel, complete.Model, complete.RequestID)
}

func TestDeepSeekStructuredSmoke(t *testing.T) {
	apiKey := os.Getenv("DEEPSEEK_API_KEY")
	if apiKey == "" {
		t.Skip("set DEEPSEEK_API_KEY to run DeepSeek structured smoke test")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	p, err := NewProviderFromPreset(ProviderDeepSeek, apiKey, "deepseek-v4-flash")
	require.NoError(t, err)

	type smokeResult struct {
		Status string `json:"status"`
	}

	resp, err := p.Chat(ctx, &ChatRequest{
		Messages: []Message{
			SystemText("只输出 JSON 对象，不要输出 Markdown。"),
			UserText(`返回 {"status":"ok"}`),
		},
		MaxTokens:      1024,
		ResponseFormat: JSONObjectFormat(),
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	var out smokeResult
	require.NoError(t, json.Unmarshal([]byte(resp.Content), &out))
	assert.Equal(t, "ok", out.Status)
	assert.NotZero(t, resp.Usage.TotalTokens)
}

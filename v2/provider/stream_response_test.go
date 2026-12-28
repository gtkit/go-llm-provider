package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func ExampleCollectStreamResponse() {
	client := &recordingHTTPClient{response: "data: {\"choices\":[{\"delta\":{\"content\":\"你好\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"}
	p, err := NewProvider(ProviderConfig{Name: ProviderQwen, APIKey: "example", Model: "demo", HTTPClient: client})
	if err != nil {
		fmt.Println(err)
		return
	}
	req := &ChatRequest{Messages: []Message{UserText("问候")}}
	reply, err := CollectStreamResponse(context.Background(), p, req, nil)
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(reply.Content, reply.FinishReason)
	// Output: 你好 stop
}

func replayChat(t *testing.T, name ProviderName, body string) Provider {
	t.Helper()
	client := &recordingHTTPClient{response: body, header: http.Header{"X-Request-Id": {"request-1"}}}
	p, err := NewProvider(ProviderConfig{Name: name, APIKey: "example", Model: "demo", HTTPClient: client})
	require.NoError(t, err)
	return p
}

func TestCollectStreamResponseCompat(t *testing.T) {
	t.Parallel()
	// 同一组协议样本走各平台的实际适配器，覆盖空正文、推理、结束帧和单独的用量帧。
	names := []ProviderName{ProviderDeepSeek, ProviderQwen, ProviderZhipu, ProviderQianfan, ProviderArk, ProviderSiliconFlow, ProviderMoonshot, "hunyuan", "minimax"}
	for _, name := range names {
		t.Run(string(name), func(t *testing.T) {
			t.Parallel()
			req := &ChatRequest{Messages: []Message{UserText("问题")}}
			const usage = `"usage":{"prompt_tokens":4,"completion_tokens":3,"total_tokens":7,"completion_tokens_details":{"reasoning_tokens":1},"prompt_tokens_details":{"cached_tokens":2}}`
			const full = `{"model":"actual","choices":[{"message":{"role":"assistant","content":"你好","reasoning_content":"推理"},"finish_reason":"stop"}],` + usage + `}`
			const stream = `: ping

data: {"model":"actual","choices":[{"delta":{"role":"assistant","reasoning_content":"推理","content":null}}]}

data: {"choices":[{"delta":{"content":"你"}}]}

data: {"choices":[{"delta":{"content":"好"},"finish_reason":"stop"}]}

data: {"choices":[],` + usage + `}

data: [DONE]

`
			want, err := replayChat(t, name, full).Chat(t.Context(), req)
			require.NoError(t, err)
			var got []string
			reply, err := CollectStreamResponse(t.Context(), replayChat(t, name, stream), req, func(s string) error {
				got = append(got, s)
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, []string{"你", "好"}, got)
			require.Equal(t, want, reply)
			require.Equal(t, "request-1", reply.Metadata.RequestID)
			require.Equal(t, "推理", reply.Reasoning)
			require.Equal(t, 7, reply.Usage.TotalTokens)
		})
	}
}

func TestCompatMessagePartsAndTools(t *testing.T) {
	t.Parallel()
	req := &ChatRequest{Messages: []Message{UserText("问题")}}
	p := replayChat(t, ProviderQwen, `{"choices":[{"message":{"content":[{"type":"text","text":"甲"},{"type":"text","text":"乙"}]},"finish_reason":"stop"}]}`)
	resp, err := p.Chat(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "甲乙", resp.Content)

	const stream = `data: {"choices":[{"delta":{"tool_calls":[{"id":"a","function":{"name":"one","arguments":"{"}},{"id":"b","function":{"name":"two","arguments":"["}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"]"}},{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}

data: [DONE]

`
	resp, err = CollectStreamResponse(t.Context(), replayChat(t, ProviderZhipu, stream), req, nil)
	require.NoError(t, err)
	require.Equal(t, []ToolCall{
		{ID: "a", Function: FunctionCall{Name: "one", Arguments: "{}"}},
		{ID: "b", Function: FunctionCall{Name: "two", Arguments: "[]"}},
	}, resp.ToolCalls)
}

func TestCompatLateStreamError(t *testing.T) {
	t.Parallel()
	const stream = `data: {"choices":[{"delta":{"content":"部分"},"finish_reason":"stop"}]}

data: {"id":"late","error":{"message":"失败","code":"limited"}}

data: [DONE]

`
	resp, err := CollectStreamResponse(t.Context(), replayChat(t, ProviderArk, stream), &ChatRequest{}, nil)
	require.Nil(t, resp)
	failure, ok := errors.AsType[*ProviderError](err)
	require.True(t, ok)
	require.Equal(t, "limited", failure.RawCode)
}

func streamFixture(frames []*StreamChunk, terminal error, closeFn func() error) Provider {
	return &stubProvider{chatStream: func(context.Context, *ChatRequest) (*StreamReader, error) {
		i := 0
		return NewStreamReaderWithMetadata(func() (*StreamChunk, error) {
			if i == len(frames) {
				return nil, terminal
			}
			chunk := frames[i]
			i++
			return chunk, nil
		}, closeFn, ResponseMetadata{Model: "default", RequestID: "trace"}), nil
	}}
}

func TestCollectStreamResponseExtensions(t *testing.T) {
	t.Parallel()
	search := &SearchMetadata{Queries: []string{"query"}}
	frames := []*StreamChunk{
		{ReasoningDelta: "甲", Model: "actual"},
		{ReasoningDelta: "乙", ThinkingSignature: "s1"},
		{RedactedThinking: "opaque"},
		{ReasoningDelta: "丙", ThinkingSignature: "s2", RedactedThinking: "encrypted"},
		{ToolCalls: []ToolCallDelta{{Index: 1 << 30, ID: "b", Function: FunctionCallDelta{Name: "second", Arguments: "{"}}}},
		{ToolCalls: []ToolCallDelta{{Index: 2, ID: "a", Function: FunctionCallDelta{Name: "first", Arguments: "[]"}}}},
		{ToolCalls: []ToolCallDelta{{Index: 1 << 30, ID: "b", ThoughtSignature: "sig", Function: FunctionCallDelta{Arguments: "}"}}}},
		{Parts: []ContentPart{{ImageData: []byte("image")}}, Search: search, Usage: Usage{TotalTokens: 3}, FinishReason: "tool_calls"},
		{Usage: Usage{TotalTokens: 5}},
		{},
	}
	result, err := CollectStreamResponse(t.Context(), streamFixture(frames, io.EOF, nil), &ChatRequest{}, nil)
	require.NoError(t, err)
	require.Equal(t, ResponseMetadata{RequestID: "trace", Model: "actual"}, result.Metadata)
	require.Equal(t, "甲乙丙", result.Reasoning)
	require.Equal(t, []ThinkingBlock{
		{Thinking: "甲乙", Signature: "s1"},
		{Redacted: "opaque"},
		{Thinking: "丙", Signature: "s2", Redacted: "encrypted"},
	}, result.ThinkingBlocks)
	require.Equal(t, frames[7].Parts, result.Parts)
	require.Equal(t, search, result.Search)
	require.Equal(t, 5, result.Usage.TotalTokens)
	require.Equal(t, []ToolCall{
		{ID: "a", Function: FunctionCall{Name: "first", Arguments: "[]"}},
		{ID: "b", ThoughtSignature: "sig", Function: FunctionCall{Name: "second", Arguments: "{}"}},
	}, result.ToolCalls)
}

func TestCollectStreamResponseFailures(t *testing.T) {
	t.Parallel()
	closed := errors.New("close")
	write := errors.New("write")
	read := errors.New("read")
	stopped := &StreamChunk{Delta: "文本", FinishReason: "stop"}
	tests := []struct {
		name     string
		frames   []*StreamChunk
		terminal error
		onDelta  func(string) error
		want     error
	}{
		{"empty", nil, io.EOF, nil, io.ErrUnexpectedEOF},
		{"truncated", []*StreamChunk{{Delta: "部分"}}, io.EOF, nil, io.ErrUnexpectedEOF},
		{"nil chunk", []*StreamChunk{nil}, io.EOF, nil, io.ErrUnexpectedEOF},
		{"late failure", []*StreamChunk{stopped}, read, nil, read},
		{"callback", []*StreamChunk{stopped}, read, func(string) error { return write }, write},
		{"close only", []*StreamChunk{stopped}, io.EOF, nil, closed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			count := 0
			p := streamFixture(tc.frames, tc.terminal, func() error {
				count++
				return closed
			})
			resp, err := CollectStreamResponse(t.Context(), p, &ChatRequest{}, tc.onDelta)
			require.Nil(t, resp)
			require.ErrorIs(t, err, tc.want)
			require.ErrorIs(t, err, closed)
			require.Equal(t, 1, count)
		})
	}
}

func TestCollectStreamResponseInvalidTools(t *testing.T) {
	t.Parallel()
	tests := []ToolCallDelta{{Index: -1}, {ID: "other"}, {Function: FunctionCallDelta{Name: "other"}}, {ThoughtSignature: "other"}}
	for _, delta := range tests {
		first := ToolCallDelta{ID: "id", Function: FunctionCallDelta{Name: "original"}, ThoughtSignature: "s"}
		frames := []*StreamChunk{{ToolCalls: []ToolCallDelta{first, delta}, FinishReason: "tool_calls"}}
		resp, err := CollectStreamResponse(t.Context(), streamFixture(frames, io.EOF, nil), &ChatRequest{}, nil)
		require.Error(t, err)
		require.Nil(t, resp)
	}
}

func TestCollectStreamResponseValidation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancelCause(t.Context())
	req := &ChatRequest{}
	_, err := CollectStreamResponse(ctx, nil, req, nil)
	require.ErrorIs(t, err, ErrNilProvider)
	_, err = CollectStreamResponse(ctx, (*stubProvider)(nil), req, nil)
	require.ErrorIs(t, err, ErrNilProvider)
	_, err = CollectStreamResponse(ctx, &stubProvider{}, nil, nil)
	require.ErrorIs(t, err, ErrNilChatRequest)
	cause := errors.New("cancel")
	p := &stubProvider{chatStream: func(context.Context, *ChatRequest) (*StreamReader, error) {
		return nil, cause
	}}
	_, err = CollectStreamResponse(ctx, p, req, nil)
	require.ErrorIs(t, err, cause)
	p.chatStream = func(context.Context, *ChatRequest) (*StreamReader, error) {
		return NewStreamReader(func() (*StreamChunk, error) {
			cancel(cause)
			return &StreamChunk{Delta: "不应输出"}, nil
		}, nil), nil
	}
	_, err = CollectStreamResponse(ctx, p, req, func(string) error {
		t.Fatal("取消后仍触发回调")
		return nil
	})
	require.ErrorIs(t, err, cause)
	_, err = CollectStreamResponse(ctx, &stubProvider{}, req, nil)
	require.ErrorIs(t, err, cause)
}

func TestCollectStreamResponseFinishReasons(t *testing.T) {
	t.Parallel()
	reasons := []string{"stop", "length", "content_filter", "vendor_reason"}
	for _, reason := range reasons {
		frames := []*StreamChunk{{FinishReason: reason}}
		resp, err := CollectStreamResponse(t.Context(), streamFixture(frames, io.EOF, nil), &ChatRequest{}, nil)
		require.NoError(t, err)
		require.Equal(t, reason, resp.FinishReason)
	}
}

func BenchmarkCollectStreamResponse(b *testing.B) {
	frames := make([]*StreamChunk, 128)
	for i := range frames {
		frames[i] = &StreamChunk{Delta: strings.Repeat("字", 8)}
	}
	frames[len(frames)-1].FinishReason = "stop"
	p := streamFixture(frames, io.EOF, nil)
	req := &ChatRequest{}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := CollectStreamResponse(b.Context(), p, req, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func TestDeepSeekUsageFallback(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		fields string
		want   int
	}{
		{"exclusive", `"prompt_cache_hit_tokens":3`, 3},
		{"both", `"prompt_cache_hit_tokens":3,"prompt_tokens_details":{"cached_tokens":2}`, 2},
		{"explicit zero", `"prompt_cache_hit_tokens":3,"prompt_tokens_details":{"cached_tokens":0}`, 0},
		{"impossible", `"prompt_cache_hit_tokens":8`, 0},
		{"malformed", `"prompt_cache_hit_tokens":"bad"`, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			usage := `"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6,` + tc.fields + `}`
			full := `{"choices":[{"message":{"content":"好"},"finish_reason":"stop"}],` + usage + `}`
			stream := `data: {"choices":[{"delta":{"content":"好"},"finish_reason":"stop"}]}

data: {"choices":[],` + usage + `}

data: [DONE]

`
			req := &ChatRequest{Messages: []Message{UserText("问题")}}
			one, err := replayChat(t, ProviderDeepSeek, full).Chat(t.Context(), req)
			require.NoError(t, err)
			two, err := CollectStreamResponse(t.Context(), replayChat(t, ProviderDeepSeek, stream), req, nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, one.Usage.CacheReadTokens)
			require.Equal(t, one.Usage, two.Usage)
			require.Equal(t, "好", two.Content)
		})
	}
}

func TestDeepSeekCaptureOverflow(t *testing.T) {
	t.Parallel()
	var capture deepSeekUsageCapture
	for range 3 {
		n, err := capture.Write(make([]byte, 1<<19))
		require.NoError(t, err)
		require.Equal(t, 1<<19, n)
	}
	_, err := capture.Write([]byte("tail"))
	require.NoError(t, err)
	require.Nil(t, capture.body)
}

func TestCollectStreamResponseSearch(t *testing.T) {
	t.Parallel()
	const stream = `data: {"search_result":[{"title":"示例","link":"https://example.org"}]}

data: {"choices":[{"delta":{"content":"回答"},"finish_reason":"stop"}]}

data: {"choices":[],"usage":{"total_tokens":7}}

data: [DONE]

`
	req := &ChatRequest{Messages: []Message{UserText("问题")}, Tools: []Tool{WebSearchTool()}}
	names := []ProviderName{ProviderZhipu, ProviderQwen}
	for _, name := range names {
		reply, err := CollectStreamResponse(t.Context(), replayChat(t, name, stream), req, nil)
		require.NoError(t, err)
		require.NotNil(t, reply.Search)
		require.Equal(t, 7, reply.Usage.TotalTokens)
		if name == ProviderZhipu {
			require.Equal(t, []SearchSource{{Title: "示例", URL: "https://example.org"}}, reply.Search.Sources)
		} else {
			require.True(t, reply.Search.SourcesUnavailable)
		}
	}
}

func TestLegacyCollectorsKeepPartialStreamBehavior(t *testing.T) {
	t.Parallel()
	p := streamFixture([]*StreamChunk{{}, {Delta: "部分"}}, io.EOF, nil)
	var chunks []string
	collect := func(s string) { chunks = append(chunks, s) }
	req := &ChatRequest{}
	text, err := CollectStream(t.Context(), p, req, collect)
	require.NoError(t, err)
	require.Equal(t, "部分", text)
	require.Equal(t, []string{"", "部分"}, chunks)
	chunks = nil
	result, err := CollectStreamResult(t.Context(), p, req, collect)
	require.NoError(t, err)
	require.Equal(t, "部分", result.Content)
	require.Equal(t, []string{"部分"}, chunks)
}

func TestCollectStreamResponseCancelFromCallback(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	frames := []*StreamChunk{{Delta: "一"}, {Delta: "二", FinishReason: "stop"}}
	reply, err := CollectStreamResponse(ctx, streamFixture(frames, io.EOF, nil), &ChatRequest{}, func(string) error {
		calls++
		cancel()
		return nil
	})
	require.Nil(t, reply)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, calls)
}

func TestCollectStreamResponseTransportErrors(t *testing.T) {
	t.Parallel()
	req := &ChatRequest{Messages: []Message{UserText("问题")}}
	cause := errors.New("offline")
	p, err := NewProvider(ProviderConfig{Name: ProviderDeepSeek, APIKey: "example", Model: "demo", HTTPClient: &errHTTPClient{err: cause}})
	require.NoError(t, err)
	_, err = p.Chat(t.Context(), req)
	require.ErrorIs(t, err, cause)

	p = replayChat(t, ProviderQianfan, "data: {broken}\n\n")
	resp, err := CollectStreamResponse(t.Context(), p, req, nil)
	require.Nil(t, resp)
	var failure *ProviderError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, ProviderQianfan, failure.Provider)
}

package provider

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPrimaryCandidateIsolation(t *testing.T) {
	t.Parallel()
	const full = `{"choices":[{"index":1,"message":{"content":"丢弃"},"finish_reason":"length"},{"index":0,"message":{"content":"甲乙","reasoning_content":"想"},"finish_reason":"stop"}],"usage":{"total_tokens":14}}`
	const stream = `data: {"choices":[{"index":1,"delta":{"content":"丢弃","reasoning_content":"丢弃","tool_calls":[{"index":0,"id":"ignored"}]},"finish_reason":"length"}]}

data: {"choices":[{"index":1,"delta":{"content":"丢弃"}},{"index":0,"delta":{"content":[{"type":"text","text":"甲"},{"type":"image_url","image_url":{"url":"ignored"}},{"type":"text","text":"乙"}],"reasoning_content":"想"}}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: {"choices":[{"index":1,"delta":{"content":"丢弃"},"finish_reason":"length"}]}

data: {"choices":[],"usage":{"total_tokens":14}}

data: [DONE]

`
	req := &ChatRequest{Model: "override", CandidateCount: 2, Messages: []Message{UserText("hi")}}
	reply, err := replayChat(t, ProviderQwen, full).Chat(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "甲乙", reply.Content)
	require.Equal(t, "想", reply.Reasoning)
	require.Equal(t, "override", reply.Metadata.Model)
	var output []string
	got, err := CollectStreamResponse(t.Context(), replayChat(t, ProviderQwen, stream), req, func(text string) error { output = append(output, text); return nil })
	require.NoError(t, err)
	require.Equal(t, []string{"甲乙"}, output)
	require.Equal(t, reply, got)
	require.Equal(t, 14, got.Usage.TotalTokens)
	require.Empty(t, got.ToolCalls)
	require.Equal(t, "stop", got.FinishReason)

	const other = `{"choices":[{"index":1,"finish_reason":"stop"}]}`
	_, err = replayChat(t, ProviderQwen, other).Chat(t.Context(), req)
	require.Error(t, err)
	_, err = CollectStreamResponse(t.Context(), replayChat(t, ProviderQwen, "data: "+other+"\n\ndata: [DONE]\n\n"), req, nil)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
}

func TestToolDeltaIdentity(t *testing.T) {
	t.Parallel()
	const start = `data: {"choices":[{"delta":{"tool_calls":[{"index":4,"id":"a","function":{"name":"first","arguments":"{"}},{"index":9,"id":"b","function":{"name":"second","arguments":"["}}]}}]}

`
	const end = `data: {"choices":[{"delta":{"tool_calls":[{"id":"b","function":{"arguments":"]"}},{"id":"a","function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}

data: [DONE]

`
	reply, err := CollectStreamResponse(t.Context(), replayChat(t, ProviderZhipu, start+end), &ChatRequest{}, nil)
	require.NoError(t, err)
	require.Len(t, reply.ToolCalls, 2)
	require.Equal(t, "{}", reply.ToolCalls[0].Function.Arguments)
	require.Equal(t, "[]", reply.ToolCalls[1].Function.Arguments)
	badFrames := []string{
		`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"}"}},{"function":{"arguments":"]"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"id":"a","index":9}]}}]}`,
	}
	for _, frame := range badFrames {
		_, err = CollectStreamResponse(t.Context(), replayChat(t, ProviderZhipu, start+"data: "+frame+"\n\n"+end), &ChatRequest{}, nil)
		require.Error(t, err)
	}
}

func TestToolDeltaSingleSparseIndex(t *testing.T) {
	t.Parallel()
	const start = `data: {"choices":[{"delta":{"tool_calls":[{"id":"a","index":4,"function":{"arguments":"{"}}]}}]}

`
	const end = `data: {"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}

data: [DONE]

`
	reply, err := CollectStreamResponse(t.Context(), replayChat(t, ProviderQwen, start+end), &ChatRequest{}, nil)
	require.NoError(t, err)
	require.Len(t, reply.ToolCalls, 1)
	require.Equal(t, "{}", reply.ToolCalls[0].Function.Arguments)
	const unclear = `data: {"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"x"}},{"function":{"arguments":"y"}}]}}]}

`
	_, err = CollectStreamResponse(t.Context(), replayChat(t, ProviderQwen, start+unclear+end), &ChatRequest{}, nil)
	require.ErrorContains(t, err, "missing index")
}

func TestToolDeltaPositionalContinuation(t *testing.T) {
	t.Parallel()
	const stream = `data: {"choices":[{"delta":{"tool_calls":[{"id":"a","function":{"arguments":"{"}},{"id":"b","function":{"arguments":"["}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"}"}},{"function":{"arguments":"]"}}]},"finish_reason":"tool_calls"}]}

data: [DONE]

`
	reply, err := CollectStreamResponse(t.Context(), replayChat(t, ProviderQwen, stream), &ChatRequest{}, nil)
	require.NoError(t, err)
	require.Len(t, reply.ToolCalls, 2)
	require.Equal(t, "{}", reply.ToolCalls[0].Function.Arguments)
	require.Equal(t, "[]", reply.ToolCalls[1].Function.Arguments)
}

func TestPrimarySearchAndGemini(t *testing.T) {
	t.Parallel()
	src := scanSearchSources([]byte(`{"choices":[{"index":1,"message":{"search_result":[{"title":"other"}]}},{"index":0,"message":{"search_result":[{"title":"first"}]}}]}`))
	require.Equal(t, []SearchSource{{Title: "first"}}, src)
	const other = `{"index":1,"content":{"parts":[{"text":"other"}]},"groundingMetadata":{"webSearchQueries":["other"]},"finishReason":"STOP"}`
	const zero = `{"index":0,"content":{"parts":[{"text":"first"}]},"finishReason":"STOP"}`
	const full = `{"candidates":[` + other + `,` + zero + `]}`
	client := &recordingHTTPClient{response: full}
	p, err := NewGeminiProvider(NativeProviderConfig{APIKey: "example", HTTPClient: client})
	require.NoError(t, err)
	req := &ChatRequest{CandidateCount: 2, Messages: []Message{UserText("hi")}}
	reply, err := p.Chat(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "first", reply.Content)
	require.Nil(t, reply.Search)
	client.response = "data: {\"candidates\":[" + other + "]}\n\ndata: " + full + "\n\ndata: {\"usageMetadata\":{\"totalTokenCount\":17}}\n\n"
	got, err := CollectStreamResponse(t.Context(), p, req, nil)
	require.NoError(t, err)
	require.Equal(t, reply.Content, got.Content)
	require.Nil(t, got.Search)
	require.Equal(t, 17, got.Usage.TotalTokens)
}

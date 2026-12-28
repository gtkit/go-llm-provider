package provider

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gtkit/json/v2"
	"github.com/stretchr/testify/require"
)

func ExampleNewRequestClient() {
	client, err := NewRequestClient(&recordingHTTPClient{}, map[string]string{"X-Project": "demo"}, map[string]any{"metadata": map[string]string{"source": "office"}})
	if err != nil {
		fmt.Println(err)
		return
	}
	p, err := NewProvider(ProviderConfig{Name: ProviderQwen, APIKey: "example", Model: "demo", HTTPClient: client})
	if err != nil {
		fmt.Println(err)
		return
	}
	reply, err := p.Chat(context.Background(), &ChatRequest{Messages: []Message{UserText("你好")}})
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(reply.Content)
	// Output: ok
}

func TestRequestClientShared(t *testing.T) {
	t.Parallel()
	tags := map[string]int{"x": 1}
	headers := map[string]string{"X-Project": "demo"}
	rec := &recordingHTTPClient{}
	client, err := NewRequestClient(rec, headers, map[string]any{"metadata": tags})
	require.NoError(t, err)
	tags["x"] = 2
	headers["X-Project"] = "changed"
	p, err := NewProvider(ProviderConfig{Name: ProviderQwen, APIKey: "example", Model: "chat", HTTPClient: client})
	require.NoError(t, err)
	req := &ChatRequest{Messages: []Message{UserText("你好")}, Thinking: &Thinking{Enabled: new(false)}, Temperature: new(float32(0))}
	_, err = p.Chat(t.Context(), req)
	require.NoError(t, err)
	rec.response = "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	_, err = CollectStreamResponse(t.Context(), p, req, nil)
	require.NoError(t, err)
	e, err := NewEmbedder(EmbedderConfig{Name: ProviderQwen, APIKey: "example", Model: "vec", HTTPClient: client})
	require.NoError(t, err)
	rec.response = `{"data":[{"index":0,"embedding":[0.1,0.2]}]}`
	result, err := e.Embed(t.Context(), &EmbeddingRequest{Input: []string{"hi"}, Model: "actual"})
	require.NoError(t, err)
	require.Equal(t, "actual", result.Model)
	require.Equal(t, result.Model, result.Metadata.Model)
	require.Equal(t, http.StatusOK, result.Metadata.StatusCode)
	require.Equal(t, []float32{0.1, 0.2}, result.Data[0].Vector)
	require.Len(t, rec.requests, 3)
	for i, r := range rec.requests {
		require.Equal(t, "demo", r.Header.Get("X-Project"))
		require.Equal(t, "Bearer example", r.Header.Get("Authorization"))
		b, readErr := io.ReadAll(r.Body)
		require.NoError(t, readErr)
		require.NoError(t, r.Body.Close())
		require.Equal(t, int64(len(b)), r.ContentLength)
		replay, replayErr := r.GetBody()
		require.NoError(t, replayErr)
		copyBody, readErr := io.ReadAll(replay)
		require.NoError(t, readErr)
		require.NoError(t, replay.Close())
		require.Equal(t, b, copyBody)
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(b, &fields))
		require.JSONEq(t, `{"x":1}`, string(fields["metadata"]))
		if i < 2 {
			require.Equal(t, "false", string(fields["enable_thinking"]))
			require.Equal(t, "0", string(fields["temperature"]))
		}
	}
}

func redirectExtensionRequest(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/" {
		http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func TestRequestClientRedirect(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(redirectExtensionRequest))
	t.Cleanup(srv.Close)
	client, err := NewRequestClient(nil, map[string]string{"X-Project": "demo"}, nil)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, strings.NewReader("{}"))
	require.NoError(t, err)
	resp, err := client.Do(req)
	if err == nil {
		require.NoError(t, resp.Body.Close())
	}
	require.ErrorContains(t, err, "redirect blocked")
}

func TestRequestClientConflicts(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"Authorization", "HOST", "content-length", "Connection", "Transfer-Encoding", "Content-Type", "X Bad", ""} {
		_, err := NewRequestClient(nil, map[string]string{key: "value"}, nil)
		require.ErrorIs(t, err, ErrInvalidRequest)
	}
	_, err := NewRequestClient(nil, map[string]string{"X-Thread": "bad\r\nvalue"}, nil)
	require.ErrorIs(t, err, ErrInvalidRequest)
	examples := []map[string]any{{"Model": "x"}, {"messages": nil}, {"TOOLS": nil}, {"Input": "x"}, {"stream": true}, {"foo": 1, "FOO": 2}, {"": 1}, {"x": make(chan int)}}
	for _, fields := range examples {
		_, err = NewRequestClient(nil, nil, fields)
		require.ErrorIs(t, err, ErrInvalidRequest)
	}
	rec := &recordingHTTPClient{}
	client, err := NewRequestClient(rec, nil, map[string]any{"enable_thinking": true})
	require.NoError(t, err)
	p, err := NewProvider(ProviderConfig{Name: ProviderQwen, APIKey: "example", Model: "demo", HTTPClient: client})
	require.NoError(t, err)
	_, err = p.Chat(t.Context(), &ChatRequest{Thinking: &Thinking{Enabled: new(false)}})
	require.ErrorIs(t, err, ErrInvalidRequest)
	require.Empty(t, rec.requests)
}

func serveRetryAfter(w http.ResponseWriter, r *http.Request) {
	var data struct {
		Model  string `json:"model"`
		Source string `json:"source"`
	}
	if err := json.NewDecoder(r.Body).Decode(&data); err != nil || data.Source != "test" || r.Header.Get("X-Project") != "demo" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	w.Header().Set("Retry-After", data.Model)
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = io.WriteString(w, `{"error":{"message":"limit","type":"rate_limit"}}`)
}

func TestCompatRetryAfter(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(serveRetryAfter))
	t.Cleanup(server.Close)
	client, err := NewRequestClient(server.Client(), map[string]string{"X-Project": "demo"}, map[string]any{"source": "test"})
	require.NoError(t, err)
	p, err := NewProvider(ProviderConfig{Name: "test", APIKey: "example", BaseURL: server.URL, Model: "demo", HTTPClient: client})
	require.NoError(t, err)
	e, err := NewEmbedder(EmbedderConfig{Name: "test", APIKey: "example", BaseURL: server.URL, Model: "demo", HTTPClient: client})
	require.NoError(t, err)
	for i := 1; i <= 4; i++ {
		model := fmt.Sprint(i)
		t.Run(model, func(t *testing.T) {
			t.Parallel()
			_, chatErr := p.Chat(t.Context(), &ChatRequest{Model: model})
			_, streamErr := p.ChatStream(t.Context(), &ChatRequest{Model: model})
			_, embedErr := e.Embed(t.Context(), &EmbeddingRequest{Model: model, Input: []string{"text"}})
			for _, callErr := range []error{chatErr, streamErr, embedErr} {
				require.ErrorIs(t, callErr, ErrRateLimit)
				require.Equal(t, time.Duration(i)*time.Second, retryAfterFromError(callErr))
			}
		})
	}
}

func TestCompatStreamFailureClosesBody(t *testing.T) {
	t.Parallel()
	body := &trackingReadCloser{Buffer: bytes.NewBufferString("unavailable")}
	client := &recordingNativeStreamClient{response: &http.Response{StatusCode: http.StatusServiceUnavailable, Body: body, Header: http.Header{"Retry-After": {"3"}}}}
	p, err := NewProvider(ProviderConfig{Name: ProviderOpenAI, APIKey: "example", Model: "demo", HTTPClient: client})
	require.NoError(t, err)
	_, err = p.ChatStream(t.Context(), &ChatRequest{})
	require.Error(t, err)
	require.True(t, body.closed)
	require.Equal(t, 3*time.Second, retryAfterFromError(err))
	require.Zero(t, parseRetryAfter("9223372036854775807"))
}

func TestRequestClientHeaderConflict(t *testing.T) {
	t.Parallel()
	rec := &recordingHTTPClient{}
	client, err := NewRequestClient(rec, map[string]string{"X-Test": "demo"}, nil)
	require.NoError(t, err)
	body := &trackingReadCloser{Buffer: bytes.NewBufferString("{}")}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://example.test", body)
	require.NoError(t, err)
	req.Header["x-test"] = []string{"existing"}
	resp, err := client.Do(req)
	if resp != nil {
		require.NoError(t, resp.Body.Close())
	}
	require.ErrorIs(t, err, ErrInvalidRequest)
	require.True(t, body.closed)
	require.Empty(t, rec.requests)
}

func BenchmarkRequestClient(b *testing.B) {
	client, err := NewRequestClient(&errHTTPClient{err: io.EOF}, nil, map[string]any{"trace": true})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		req, err := http.NewRequestWithContext(b.Context(), http.MethodPost, "https://example.test", strings.NewReader(`{"input":["text"]}`))
		if err != nil {
			b.Fatal(err)
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			b.Fatal("expected transport error")
		}
	}
}

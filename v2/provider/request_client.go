package provider

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/gtkit/json/v2"
)

// NewRequestClient 为聊天和嵌入等 JSON 请求附加固定请求头与顶层字段。
// next 为 nil 时采用默认传输配置，携带扩展时禁止自动重定向。自定义客户端负责限制转发。
// 构造时冻结扩展，底层客户端并发安全时可并发复用。
// 仅供指定的可信服务使用。禁止覆盖鉴权、传输、核心参数及已有字段，冲突返回 ErrInvalidRequest。
func NewRequestClient(next HTTPDoer, headers map[string]string, extraBody map[string]any) (HTTPDoer, error) {
	if next == nil {
		client := DefaultHTTPClient()
		if len(headers) > 0 || len(extraBody) > 0 {
			// HTTP 默认重定向可能把非标准鉴权头和请求体一并带到其他服务。
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return errors.New("request extensions: redirect blocked") }
		}
		next = client
	}
	if len(headers) == 0 && len(extraBody) == 0 {
		return next, nil
	}
	client := &requestClient{
		next:    next,
		headers: make(map[string]string, len(headers)),
		keys:    make(map[string]bool, len(extraBody)),
	}
	for name, value := range headers {
		key := http.CanonicalHeaderKey(name)
		if !validExtensionHeader(key, value) {
			return nil, fmt.Errorf("%w: invalid or protected header", ErrInvalidRequest)
		}
		if _, exists := client.headers[key]; exists {
			return nil, fmt.Errorf("%w: duplicate header %s", ErrInvalidRequest, key)
		}
		client.headers[key] = value
	}
	for name := range extraBody {
		key := strings.ToLower(name)
		switch key {
		case "model", "messages", "input", "dimensions", "user", "encoding_format", "stream", "stream_options", "n",
			"tools", "tool_choice", "parallel_tool_calls", "response_format", "stop", "seed", "temperature", "top_p",
			"max_tokens", "max_completion_tokens", "reasoning_effort":
			return nil, fmt.Errorf("%w: protected field %q", ErrInvalidRequest, name)
		}
		if strings.TrimSpace(key) != key || client.keys[key] {
			return nil, fmt.Errorf("%w: invalid or duplicate field %q", ErrInvalidRequest, name)
		}
		client.keys[key] = true
	}
	encoded, err := encodeExtraFields(extraBody)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	client.encoded = encoded
	return client, nil
}

type requestClient struct {
	next    HTTPDoer
	headers map[string]string
	keys    map[string]bool
	encoded []byte
}

func validExtensionHeader(key, value string) bool {
	switch key {
	case "", "Host", "Authorization", "Proxy-Authorization", "Api-Key", "X-Api-Key", "X-Goog-Api-Key",
		"Content-Length", "Content-Type", "Content-Encoding", "Connection", "Transfer-Encoding",
		"Trailer", "Upgrade", "Accept", "Accept-Encoding", "Te":
		return false
	}
	for _, r := range key {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("!#$%&'*+-.^_\x60|~", r) {
			continue
		}
		return false
	}
	for _, r := range value {
		if r == 127 || r < 32 && r != '\t' {
			return false
		}
	}
	return true
}

func (c *requestClient) Do(req *http.Request) (*http.Response, error) {
	for name := range req.Header {
		if _, exists := c.headers[http.CanonicalHeaderKey(name)]; exists {
			var closeErr error
			if req.Body != nil {
				closeErr = req.Body.Close()
			}
			return nil, errors.Join(fmt.Errorf("%w: header %s already set", ErrInvalidRequest, name), closeErr)
		}
	}
	var clone *http.Request
	if len(c.encoded) > 0 {
		if req.Body == nil {
			return nil, fmt.Errorf("%w: missing JSON request body", ErrInvalidRequest)
		}
		var err error
		clone, err = extendRequest(req, c.extendBody)
		if err != nil {
			return nil, err
		}
	} else {
		clone = req.Clone(req.Context())
	}
	if clone.Header == nil {
		clone.Header = make(http.Header)
	}
	applyExtraHeaders(clone, c.headers)
	resp, err := c.next.Do(clone)
	if err != nil {
		return resp, fmt.Errorf("send extended request: %w", err)
	}
	return resp, nil
}

// 仅显式扩展请求体时检查实际载荷，连同厂商动态注入的字段一起保护。
func (c *requestClient) extendBody(body []byte) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return nil, fmt.Errorf("%w: expected JSON object", ErrInvalidRequest)
	}
	for name := range fields {
		if c.keys[strings.ToLower(name)] {
			return nil, fmt.Errorf("%w: field %q already set", ErrInvalidRequest, name)
		}
	}
	return appendEncodedFields(body, c.encoded)
}

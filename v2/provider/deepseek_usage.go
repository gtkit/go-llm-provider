package provider

import (
	"bytes"
	"fmt"
	"io"
	"net/http"

	"github.com/gtkit/json/v2"
)

// SDK 只保留标准缓存字段。非流式响应随 SDK 读取旁路捕获，流式只检查用量帧。
type deepSeekUsageKey struct{}

type deepSeekUsageDoer struct {
	next HTTPDoer
}

type deepSeekUsageCapture struct {
	body     []byte
	overflow bool
}

func (d *deepSeekUsageDoer) Do(req *http.Request) (*http.Response, error) {
	resp, err := d.next.Do(req)
	if err != nil {
		return nil, fmt.Errorf("deepseek request: %w", err)
	}
	capture, _ := req.Context().Value(deepSeekUsageKey{}).(*deepSeekUsageCapture)
	if capture != nil && resp.StatusCode == http.StatusOK && resp.Body != nil {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.TeeReader(resp.Body, capture), resp.Body}
	}
	return resp, nil
}

// 额外拷贝最多 1 MiB，超长响应只保留 SDK 的标准统计，不影响正文读取。
func (c *deepSeekUsageCapture) Write(p []byte) (int, error) {
	const maxCapture = 1 << 20
	if len(p) > maxCapture-len(c.body) {
		c.body = nil
		c.overflow = true
	}
	if !c.overflow {
		c.body = append(c.body, p...)
	}
	return len(p), nil
}

// 标准字段显式为零时也以它为准，避免同一次命中被两套字段重复计入。
func applyDeepSeekCache(usage *Usage, body []byte) {
	if usage.CacheReadTokens != 0 || !bytes.Contains(body, []byte(`"prompt_cache_hit_tokens"`)) {
		return
	}
	var frame struct {
		Usage struct {
			Hit     int `json:"prompt_cache_hit_tokens"`
			Details struct {
				Cached *int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &frame) == nil && frame.Usage.Details.Cached == nil &&
		frame.Usage.Hit > 0 && frame.Usage.Hit <= usage.PromptTokens {
		usage.CacheReadTokens = frame.Usage.Hit
	}
}

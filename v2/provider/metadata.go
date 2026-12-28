package provider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

// ResponseMetadata contains provider response diagnostics that are safe to expose.
type ResponseMetadata struct {
	Provider   ProviderName
	Model      string
	RequestID  string
	Headers    http.Header
	StatusCode int
	Status     string
}

// Header returns the first whitelisted response header value for key.
func (m ResponseMetadata) Header(key string) string {
	if len(m.Headers) == 0 {
		return ""
	}
	return m.Headers.Get(key)
}

var metadataHeaderAllowlist = map[string]struct{}{
	"x-request-id":                   {},
	"x-requestid":                    {},
	"x-correlation-id":               {},
	"x-amzn-requestid":               {},
	"request-id":                     {},
	"openai-request-id":              {},
	"x-typesafe-request-id":          {},
	"x-ratelimit-limit-requests":     {},
	"x-ratelimit-remaining-requests": {},
	"x-ratelimit-reset-requests":     {},
	"x-ratelimit-limit-tokens":       {},
	"x-ratelimit-remaining-tokens":   {},
	"x-ratelimit-reset-tokens":       {},
	"x-ratelimit-limit-reqs":         {},
}

func metadataFromHeader(provider ProviderName, model string, header http.Header) ResponseMetadata {
	return ResponseMetadata{
		Provider:  provider,
		Model:     model,
		RequestID: requestIDFromHeader(header),
		Headers:   cloneMetadataHeaders(header),
	}
}

func requestIDFromHeader(header http.Header) string {
	for _, key := range []string{
		"x-request-id",
		"x-requestid",
		"x-correlation-id",
		"x-amzn-requestid",
		"request-id",
		"openai-request-id",
		"x-typesafe-request-id",
	} {
		if value := header.Get(key); value != "" {
			return value
		}
	}
	return ""
}

func cloneMetadataHeaders(header http.Header) http.Header {
	if len(header) == 0 {
		return nil
	}

	out := make(http.Header)
	for key, values := range header {
		normalized := strings.ToLower(key)
		if _, ok := metadataHeaderAllowlist[normalized]; !ok {
			continue
		}
		out[key] = append([]string(nil), values...)
	}
	return out
}

// 兼容协议的 SDK 不在错误中返回响应头。每次调用单独保存诊断信息，
// 同步请求返回后再读取，避免同一个客户端的并发调用互相覆盖。
type compatResponseKey struct{}

type compatResponseInfo struct {
	retryAfter    time.Duration
	streamFailure io.Closer
	statusCode    int
	status        string
}

func captureCompatResponse(ctx context.Context) (context.Context, *compatResponseInfo) {
	info := &compatResponseInfo{}
	return context.WithValue(ctx, compatResponseKey{}, info), info
}

func (info *compatResponseInfo) wrapError(name ProviderName, err error) error {
	wrapped := withRetryAfter(WrapProviderError(name, err), info.retryAfter)
	// go-openai 的开流失败路径读取错误体后不会返回可关闭的流，需在此释放。
	if info.streamFailure != nil {
		if closeErr := info.streamFailure.Close(); closeErr != nil {
			return errors.Join(wrapped, closeErr)
		}
	}
	return wrapped
}

func (info *compatResponseInfo) metadata(name ProviderName, model string, h http.Header) ResponseMetadata {
	m := metadataFromHeader(name, model, h)
	m.StatusCode, m.Status = info.statusCode, info.status
	return m
}

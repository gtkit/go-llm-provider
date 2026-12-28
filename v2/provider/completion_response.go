package provider

import (
	"fmt"
	"strings"

	"github.com/gtkit/json/v2"
	openai "github.com/sashabaranov/go-openai"
)

// completionText 兼容字符串和有序文本块，图片地址等非正文内容不拼入文本。
func completionText(message openai.ChatCompletionMessage) string {
	if message.Content != "" || len(message.MultiContent) == 0 {
		return message.Content
	}
	var text strings.Builder
	for _, part := range message.MultiContent {
		if part.Type == openai.ChatMessagePartTypeText {
			text.WriteString(part.Text)
		}
	}
	return text.String()
}

// readCompletionChunk 复用 SDK 的 SSE 分帧和结束标记，按字段识别流内错误。
// 有的兼容网关先写请求标识再写 error，只匹配行首会把错误当作用量空帧。
func readCompletionChunk(stream *openai.ChatCompletionStream, name ProviderName) (*StreamChunk, error) {
	var frame struct {
		openai.ChatCompletionStreamResponse
		Error *openai.APIError `json:"error"`
	}
	raw, err := stream.RecvRaw()
	if err != nil {
		return nil, fmt.Errorf("read completion frame: %w", err)
	}
	if err := json.Unmarshal(raw, &frame); err != nil {
		return nil, fmt.Errorf("decode completion frame: %w", err)
	}
	if frame.Error != nil {
		return nil, frame.Error
	}
	chunk := openaiStreamChunk(frame.ChatCompletionStreamResponse)
	if name == ProviderDeepSeek && frame.Usage != nil {
		applyDeepSeekCache(&chunk.Usage, raw)
	}
	return chunk, nil
}

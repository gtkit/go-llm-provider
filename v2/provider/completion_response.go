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

// 单结果接口固定选择零号候选，缺省索引按零处理。其他候选即使先到也不能提前结束响应。
func primaryCandidate[T any](items []T, index func(*T) int) *T {
	for i := range items {
		if index(&items[i]) == 0 {
			return &items[i]
		}
	}
	return nil
}

type completionChoice struct {
	Index int `json:"index"`
	// 复用消息的解码规则，同时支持字符串和有序文本块。
	Delta        openai.ChatCompletionMessage `json:"delta"`
	FinishReason string                       `json:"finish_reason"`
}

// readCompletionChunk 复用 SDK 的 SSE 分帧和结束标记，按字段识别流内错误。
func readCompletionChunk(stream *openai.ChatCompletionStream, name ProviderName, tools *completionToolIndices) (*StreamChunk, error) {
	raw, err := stream.RecvRaw()
	if err != nil {
		return nil, fmt.Errorf("read completion frame: %w", err)
	}
	var frame struct {
		Model   string             `json:"model"`
		Choices []completionChoice `json:"choices"`
		Error   *openai.APIError   `json:"error"`
		Usage   *openai.Usage      `json:"usage"`
	}
	if err := json.Unmarshal(raw, &frame); err != nil {
		return nil, fmt.Errorf("decode completion frame: %w", err)
	}
	if frame.Error != nil {
		return nil, frame.Error
	}
	chunk := &StreamChunk{Model: frame.Model}
	if frame.Usage != nil {
		chunk.Usage = usageFromOpenAI(*frame.Usage)
		if name == ProviderDeepSeek {
			applyDeepSeekCache(&chunk.Usage, raw)
		}
	}
	choice := primaryCandidate(frame.Choices, func(c *completionChoice) int { return c.Index })
	if choice == nil {
		return chunk, nil
	}
	chunk.Delta = completionText(choice.Delta)
	chunk.ReasoningDelta = choice.Delta.ReasoningContent
	chunk.FinishReason = choice.FinishReason
	calls := choice.Delta.ToolCalls
	positional := tools.allowPositions(calls)
	for i, tc := range calls {
		index, indexErr := tools.resolve(tc, i, len(calls), positional)
		if indexErr != nil {
			return nil, indexErr
		}
		chunk.ToolCalls = append(chunk.ToolCalls, ToolCallDelta{
			Index: index, ID: tc.ID,
			Function: FunctionCallDelta{Name: tc.Function.Name, Arguments: tc.Function.Arguments},
		})
	}
	return chunk, nil
}

// 每条流独立记录工具标识。显式索引优先，缺失时先按已知标识匹配，
// 单一工具可沿用上次索引。多工具分片无法归属时拒绝拼接。
type completionToolIndices struct {
	byID    map[string]int
	indices map[int]bool
}

// 首帧可用数组位置编号。后续并行分片只有完整覆盖连续索引且已知标识顺序一致时，
// 才能沿用位置。稀疏索引或局部返回时不能用位置新建调用。
func (t *completionToolIndices) allowPositions(calls []openai.ToolCall) bool {
	if len(t.indices) == 0 {
		return true
	}
	if len(calls) != len(t.indices) {
		return false
	}
	for i, call := range calls {
		if !t.indices[i] || (call.Index != nil && *call.Index != i) {
			return false
		}
		if index, ok := t.byID[call.ID]; ok && index != i {
			return false
		}
	}
	return true
}

func (t *completionToolIndices) resolve(call openai.ToolCall, pos, count int, positional bool) (int, error) {
	index := pos
	previous, known := t.byID[call.ID]
	switch {
	case call.Index != nil:
		index = *call.Index
		if known && index != previous {
			return 0, fmt.Errorf("tool index changed from %d to %d", previous, index)
		}
	case known:
		index = previous
	case !positional:
		if count != 1 || len(t.indices) != 1 {
			return 0, fmt.Errorf("missing index for parallel tool call")
		}
		for only := range t.indices {
			index = only
		}
	}
	if t.indices == nil {
		t.indices = make(map[int]bool)
	}
	t.indices[index] = true
	if call.ID != "" {
		if t.byID == nil {
			t.byID = make(map[string]int)
		}
		t.byID[call.ID] = index
	}
	return index, nil
}

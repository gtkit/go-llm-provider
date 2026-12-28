package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"strings"
)

// CollectStreamResponse 发起一次流式对话，按 Chat 的结果结构收集完整响应。
// onDelta 可为 nil，只同步接收非空正文。返回错误会停止读取，已交付的正文无法撤回。
// 收到结束原因后仍读取尾帧。缺少结束原因返回 io.ErrUnexpectedEOF，
// length、content_filter 等原因原样保留，调用方应检查 FinishReason。
// 每次调用独立聚合。并发调用时，共享的提供方和回调须自行保证并发安全。
func CollectStreamResponse(ctx context.Context, p Provider, req *ChatRequest, onDelta func(string) error) (reply *ChatResponse, err error) {
	if v := reflect.ValueOf(p); providerIsNil(p) || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return nil, ErrNilProvider
	}
	if req == nil {
		return nil, ErrNilChatRequest
	}
	if err := context.Cause(ctx); err != nil {
		return nil, fmt.Errorf("open chat stream: %w", err)
	}
	stream, err := p.ChatStream(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("open chat stream: %w", err)
	}
	defer func() {
		if closeErr := stream.Close(); closeErr != nil {
			reply = nil
			err = errors.Join(err, fmt.Errorf("close chat stream: %w", closeErr))
		}
	}()

	return collectChatChunks(ctx, stream, onDelta)
}

func collectChatChunks(ctx context.Context, stream *StreamReader, onDelta func(string) error) (*ChatResponse, error) {
	state := chatStreamState{reply: ChatResponse{Metadata: stream.Metadata()}}
	for {
		if err := context.Cause(ctx); err != nil {
			return nil, fmt.Errorf("read chat stream: %w", err)
		}
		chunk, err := stream.Recv()
		if cause := context.Cause(ctx); cause != nil {
			return nil, fmt.Errorf("read chat stream: %w", cause)
		}
		if errors.Is(err, io.EOF) {
			return state.finish()
		}
		if err != nil {
			return nil, fmt.Errorf("read chat stream: %w", err)
		}
		if chunk == nil {
			return nil, io.ErrUnexpectedEOF
		}
		if err := state.consume(chunk); err != nil {
			return nil, err
		}
		if onDelta != nil && chunk.Delta != "" {
			if err := onDelta(chunk.Delta); err != nil {
				return nil, fmt.Errorf("deliver chat delta: %w", err)
			}
		}
	}
}

type chatStreamState struct {
	reply         ChatResponse
	text          strings.Builder
	reasoning     strings.Builder
	thinkingStart int
	tools         map[int]*streamToolCall
}

type streamToolCall struct {
	call ToolCall
	args strings.Builder
}

func (s *chatStreamState) consume(chunk *StreamChunk) error {
	if chunk.Model != "" {
		s.reply.Metadata.Model = chunk.Model
	}
	// 用量是累计快照，结束后的独立尾帧可能才包含最终统计。
	if chunk.Usage != (Usage{}) {
		s.reply.Usage = chunk.Usage
	}
	if chunk.FinishReason != "" {
		s.reply.FinishReason = chunk.FinishReason
	}
	if chunk.Search != nil {
		s.reply.Search = chunk.Search
	}
	s.reply.Parts = append(s.reply.Parts, chunk.Parts...)
	s.text.WriteString(chunk.Delta)
	s.reasoning.WriteString(chunk.ReasoningDelta)
	if chunk.ThinkingSignature != "" || chunk.RedactedThinking != "" {
		block := ThinkingBlock{Signature: chunk.ThinkingSignature, Redacted: chunk.RedactedThinking}
		if block.Signature != "" {
			block.Thinking = s.reasoning.String()[s.thinkingStart:]
		}
		s.thinkingStart = s.reasoning.Len()
		s.reply.ThinkingBlocks = append(s.reply.ThinkingBlocks, block)
	}
	for _, delta := range chunk.ToolCalls {
		if err := s.mergeTool(delta); err != nil {
			return err
		}
	}
	return nil
}

// 工具索引可能是原生协议里的内容块编号，并不连续。只按实际收到的调用分配空间。
func (s *chatStreamState) mergeTool(delta ToolCallDelta) error {
	if delta.Index < 0 {
		return errors.New("negative stream tool index")
	}
	if s.tools == nil {
		s.tools = make(map[int]*streamToolCall)
	}
	entry := s.tools[delta.Index]
	if entry == nil {
		entry = &streamToolCall{}
		s.tools[delta.Index] = entry
	}
	call := &entry.call
	if !mergeToolField(&call.ID, delta.ID) ||
		!mergeToolField(&call.Function.Name, delta.Function.Name) ||
		!mergeToolField(&call.ThoughtSignature, delta.ThoughtSignature) {
		return fmt.Errorf("conflicting tool identity at index %d", delta.Index)
	}
	entry.args.WriteString(delta.Function.Arguments)
	return nil
}

// 相同的标识可能在多个分片中重复出现，不能像参数一样重复拼接。
func mergeToolField(field *string, value string) bool {
	if value == "" {
		return true
	}
	if *field == "" {
		*field = value
	}
	return *field == value
}

func (s *chatStreamState) finish() (*ChatResponse, error) {
	if s.reply.FinishReason == "" {
		return nil, io.ErrUnexpectedEOF
	}
	s.reply.Content = s.text.String()
	s.reply.Reasoning = s.reasoning.String()
	if len(s.tools) != 0 {
		s.reply.ToolCalls = make([]ToolCall, 0, len(s.tools))
		for _, index := range slices.Sorted(maps.Keys(s.tools)) {
			entry := s.tools[index]
			entry.call.Function.Arguments = entry.args.String()
			s.reply.ToolCalls = append(s.reply.ToolCalls, entry.call)
		}
	}
	return &s.reply, nil
}

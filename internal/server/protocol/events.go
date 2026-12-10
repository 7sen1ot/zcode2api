package protocol

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"strings"
	"zcode2api/internal/server/shared"
)

type Frame struct{ Data, Raw string }

func ReadSSE(body io.Reader, consume func(Frame) error) error {
	return readSSE(body, consume, true)
}

// ReadSSEData keeps the same framing and size checks without copying raw events.
func ReadSSEData(body io.Reader, consume func(Frame) error) error {
	return readSSE(body, consume, false)
}

func readSSE(body io.Reader, consume func(Frame) error, preserveRaw bool) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 4096), 32<<20)
	var lines, data []string
	hasLines := false
	size := 0
	flush := func() error {
		size = 0
		if !hasLines {
			return nil
		}
		f := Frame{Data: strings.Join(data, "\n")}
		if preserveRaw {
			f.Raw = strings.Join(lines, "\n") + "\n\n"
		}
		// Reuse small index slices without retaining strings from prior frames
		// or the capacity of an unusually large multiline event.
		clear(lines)
		if cap(lines) > 64 {
			lines = nil
		} else {
			lines = lines[:0]
		}
		clear(data)
		if cap(data) > 64 {
			data = nil
		} else {
			data = data[:0]
		}
		hasLines = false
		return consume(f)
	}
	for scanner.Scan() {
		line := scanner.Bytes()
		size += len(line) + 1
		if size > 32<<20 {
			return fmt.Errorf("上游 SSE 事件超过 32MB")
		}
		if len(line) == 0 {
			if e := flush(); e != nil {
				return e
			}
		} else {
			hasLines = true
			isData := bytes.HasPrefix(line, []byte("data:"))
			if preserveRaw || isData {
				// Copy retained lines: the scanner reuses its byte buffer.
				text := string(line)
				if preserveRaw {
					lines = append(lines, text)
				}
				if isData {
					data = append(data, strings.TrimPrefix(text[5:], " "))
				}
			}
		}
	}
	if e := scanner.Err(); e != nil {
		return e
	}
	return flush()
}

type Event struct {
	Type, Text, Delta, ID, Name string
	Index                       int
	Frame                       Frame
	Block                       shared.M
}

func (e Event) HasText() bool {
	return (e.Type == "text_delta" || e.Type == "reasoning_delta") && e.Text != ""
}

func (e Event) StartsStream(protocol string) bool {
	if protocol == "anthropic" {
		return e.Type == "native_event"
	}
	return e.HasText() || e.Type == "tool_start" || protocol == "responses" && e.Type == "web_search_start"
}

type Result struct {
	Text, Reasoning, FinishReason string
	TraceID, UsageWarning         string
	Native, Usage                 shared.M
	Calls, Output                 []any
	IncompleteCalls               map[string]bool
	Attempts                      int
	HTTPStatus                    int `json:"-"`
}

// Only in-memory gateway history can carry native blocks into ResponseMessages.
type nativeAssistantHistory struct {
	Content []any
}

func IsToolUseBlock(kind string) bool {
	return kind == "tool_use" || kind == "server_tool_use" || kind == "mcp_tool_use"
}

// Native JSON cannot express a fragment of tool input. Omit that call and its
// result from both the response and reusable history, preserving block order.
func (r *Result) completeNativeContent() []any {
	content := shared.Arr(r.Native["content"])
	if len(r.IncompleteCalls) == 0 {
		return content
	}
	complete := make([]any, 0, len(content))
	for _, value := range content {
		block := shared.Obj(value)
		if r.IncompleteCalls[shared.Str(block["tool_use_id"])] {
			continue
		}
		if IsToolUseBlock(shared.Str(block["type"])) && r.IncompleteCalls[shared.Str(block["id"])] {
			continue
		}
		complete = append(complete, value)
	}
	return complete
}

func (r *Result) ContinuationItem() any {
	content := []any{}
	hasMessage := false
	for _, value := range r.completeNativeContent() {
		block := shared.Obj(value)
		switch shared.Str(block["type"]) {
		case "thinking":
			if !shared.Truth(block["signature"]) {
				continue
			}
		case "redacted_thinking":
		default:
			hasMessage = true
		}
		content = append(content, block)
	}
	if !hasMessage {
		return nil
	}
	return nativeAssistantHistory{Content: content}
}

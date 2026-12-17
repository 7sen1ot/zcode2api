package server

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	accountdata "zcode2api/internal/account"
	"zcode2api/internal/fault"
	wire "zcode2api/internal/protocol"
	routing "zcode2api/internal/proxy"
	"zcode2api/internal/shared"
)

type contentBuffer struct{ text, thinking, signature, partial strings.Builder }

func opaqueContentBlock(block shared.M) bool {
	switch shared.Str(block["type"]) {
	case "", "text", "thinking", "tool_use":
		return false
	}
	return true
}

var errStopSSE = errors.New("message_stop")

func watchStreamIdle(timeout time.Duration, cancel context.CancelCauseFunc) (func(), func()) {
	if timeout <= 0 {
		noop := func() {}
		return noop, noop
	}
	var mu sync.Mutex
	var timer *time.Timer
	deadline := time.Now().Add(timeout)
	mu.Lock()
	timer = time.AfterFunc(timeout, func() {
		mu.Lock()
		defer mu.Unlock()
		if deadline.IsZero() {
			return
		}
		// A timer callback can run after fresh output has moved the deadline.
		if remaining := time.Until(deadline); remaining > 0 {
			timer.Reset(remaining)
			return
		}
		deadline = time.Time{}
		cancel(&fault.Failure{Kind: "timeout", Code: "stream_idle_timeout", Message: "上游长时间未返回有效内容"})
	})
	mu.Unlock()
	progress := func() {
		mu.Lock()
		if now := time.Now(); now.Before(deadline) {
			deadline = now.Add(timeout)
		}
		mu.Unlock()
	}
	stop := func() {
		mu.Lock()
		deadline = time.Time{}
		timer.Stop()
		mu.Unlock()
	}
	return progress, stop
}

func readModelBody(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(body)) > limit {
		return body[:limit], errors.New("上游响应体超过读取上限")
	}
	return body, err
}

// Proxies sometimes replace the media type. Look only as far as the first
// field, leaving the original bytes for the SSE or JSON decoder.
func modelResponseFormat(body *bufio.Reader, contentType string) (stream, jsonObject bool) {
	mediaType, _, _ := strings.Cut(contentType, ";")
	stream = strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream")
	for n := 1; n <= body.Size(); n++ {
		prefix, err := body.Peek(n)
		if err != nil {
			break
		}
		switch prefix[n-1] {
		case '\r', '\n', ' ', '\t':
			continue
		case 0xef:
			if bom, _ := body.Peek(3); n == 1 && bytes.Equal(bom, []byte("\xef\xbb\xbf")) {
				n = 3
				continue
			}
		case '{':
			return false, true
		case ':':
			return true, false
		case 'd', 'e', 'i', 'r':
			if !stream {
				field, _ := body.Peek(n + 5)
				start := string(field[n-1:])
				stream = strings.HasPrefix(start, "data:") || strings.HasPrefix(start, "event:") || strings.HasPrefix(start, "id:") || strings.HasPrefix(start, "retry:")
			}
		}
		break
	}
	return stream, false
}

func validModelMessage(message shared.M) bool {
	blocks, ok := message["content"].([]any)
	if !ok || message["type"] != "message" || message["role"] != "assistant" || message["error"] != nil {
		return false
	}
	for _, value := range blocks {
		block := shared.Obj(value)
		kind, _ := block["type"].(string)
		if kind == "" {
			return false
		}
		if kind == "text" || kind == "thinking" {
			if _, ok := block[kind].(string); !ok {
				return false
			}
		}
		if wire.IsToolUseBlock(kind) {
			// Only real SSE starts can omit input pending later deltas.
			if _, ok := block["input"].(shared.M); !ok {
				return false
			}
		}
	}
	return true
}

// A completed Messages response can arrive even when stream=true. Feed it
// through the normal block, tool, stop-reason and usage checks exactly once.
func consumeModelMessage(message shared.M, nativeStream bool, consume func(shared.M, wire.Frame) error) error {
	send := func(event shared.M) error {
		var frame wire.Frame
		if nativeStream {
			frame.Raw = "event: " + shared.Str(event["type"]) + "\ndata: " + shared.JSON(event) + "\n\n"
		}
		return consume(event, frame)
	}
	blocks := shared.Arr(message["content"])
	delta := shared.M{"stop_reason": message["stop_reason"]}
	shared.CopyFields(delta, message, "stop_sequence")
	message["content"], message["stop_reason"], message["stop_sequence"] = []any{}, nil, nil
	if err := send(shared.M{"type": "message_start", "message": message}); err != nil {
		return err
	}
	for i, value := range blocks {
		block := shared.Obj(value)
		kind := shared.Str(block["type"])
		// Native SDKs expose generated content through their delta iterators.
		var part shared.M
		if nativeStream {
			switch {
			case (kind == "text" || kind == "thinking") && block[kind] != "":
				part = shared.M{"type": kind + "_delta", kind: block[kind]}
				block[kind] = ""
			case wire.IsToolUseBlock(kind) && len(shared.Obj(block["input"])) > 0:
				part = shared.M{"type": "input_json_delta", "partial_json": shared.JSON(block["input"])}
				block["input"] = shared.M{}
			}
		}
		if err := send(shared.M{"type": "content_block_start", "index": i, "content_block": block}); err != nil {
			return err
		}
		if part != nil {
			if err := send(shared.M{"type": "content_block_delta", "index": i, "delta": part}); err != nil {
				return err
			}
		}
		if err := send(shared.M{"type": "content_block_stop", "index": i}); err != nil {
			return err
		}
	}
	end := shared.M{"type": "message_delta", "delta": delta}
	shared.CopyFields(end, message, "usage")
	if err := send(end); err != nil {
		return err
	}
	return send(shared.M{"type": "message_stop"})
}

// Execution evidence is meaningful even when the response ends prematurely.
func modelErrorOutcome(f *fault.Failure, rawUsage shared.M, complete bool) fault.InferenceOutcome {
	counts := wire.ReportedUsage(rawUsage)
	if shared.Integer(counts["outputTokens"]) > 0 || shared.Integer(counts["reasoningTokens"]) > 0 {
		return fault.InferenceStarted
	}
	for _, n := range shared.Obj(rawUsage["server_tool_use"]) {
		if shared.Integer(n) > 0 {
			return fault.InferenceStarted
		}
	}
	if !complete {
		return fault.InferenceUnknown
	}
	for _, n := range counts {
		if shared.Integer(n) > 0 {
			return fault.InferenceUnknown
		}
	}
	switch fault.Classify(f).Kind {
	case "auth", "quota", "busy", "rate_limit", "permission", "invalid", "context", "risk", "account_risk":
		return fault.InferenceRejected
	case "overload":
		// Retry-After also applies to future requests. Only an explicit
		// provider refusal tells us what happened to this generation.
		switch f.Code {
		case "1312", "engine_overloaded_error", "overloaded_error":
			return fault.InferenceRejected
		}
	}
	if f.Status == http.StatusProxyAuthRequired {
		return fault.InferenceRejected
	}
	return fault.InferenceUnknown
}

func (a *App) inferHTTP(parent context.Context, account shared.M, o inferOptions, attempts *[]attemptUsage) (result *wire.Result, failure *fault.Failure) {
	step := attemptTrace{AccountID: shared.Str(account["id"]), Stage: "admission", Delivery: fault.InferenceNotSent}
	defer func() { o.Timing.finishStep(step, failure) }()
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	params := shared.Obj(a.configValue("http"))
	totalTimeout := shared.Ms(params["total_timeout_ms"])
	firstTokenTimeout := shared.Ms(params["first_token_timeout_ms"])
	idleTimeout := shared.Ms(params["idle_timeout_ms"])
	timers := []*time.Timer{}
	timer := func(code, label string, d time.Duration) *time.Timer {
		if d <= 0 {
			return nil
		}
		t := time.AfterFunc(d, func() { cancel(&fault.Failure{Kind: "timeout", Code: code, Message: label}) })
		timers = append(timers, t)
		return t
	}
	timer("inference_timeout", "上游推理超时", totalTimeout)
	firstTimer := timer("first_token_timeout", "上游首字超时", firstTokenTimeout)
	refreshIdle, stopIdle := watchStreamIdle(idleTimeout, cancel)
	defer stopIdle()
	admission := timer("retry_budget_exhausted", "故障重试超时", o.Admission)
	defer func() {
		for _, t := range timers {
			t.Stop()
		}
	}()
	admit := func() {
		if step.Delivery == fault.InferenceStarted {
			return
		}
		step.Delivery = fault.InferenceStarted
		if o.OnAdmitted != nil {
			o.OnAdmitted()
		}
		if firstTimer != nil {
			firstTimer.Stop()
		}
	}
	var usage shared.M
	var res *http.Response
	upstreamAttempted := false
	var requestDetail shared.M
	var requestSecrets []string
	defer func() {
		if failure == nil {
			return
		}
		failure.InferenceOutcome = step.Delivery
		if failure.GatewayAdmissionFailure() {
			return
		}
		failure.Detail = fault.FailureDetail(failure)
		failure.Detail["inference_outcome"] = string(step.Delivery)
		if failure.SharedRestriction {
			failure.Detail["shared_restriction"] = true
		}
		for key, value := range requestDetail {
			failure.Detail[key] = value
		}
		if !failure.LocalOnly && !shared.Truth(failure.Detail["local_cooldown"]) {
			failure.Detail["upstream_attempted"] = upstreamAttempted
			failure.Detail["upstream_response_received"] = res != nil
		}
		if res != nil && !failure.LocalOnly {
			failure.Detail["http_status"] = res.StatusCode
			// ParsedHTTPFailure already filtered these headers with the same secrets.
			headers, ok := failure.Detail["response_headers"].(shared.M)
			if !ok {
				headers = fault.FailureResponseHeaders(res.Header, requestSecrets...)
				failure.Detail["response_headers"] = headers
			}
			if id := shared.First(headers["X-Request-Id"], headers["Request-Id"]); id != nil {
				failure.Detail["request_id"] = id
			}
			if id := headers["X-Query-Id"]; id != nil {
				failure.Detail["query_id"] = id
			}
			if step.TraceID != "" {
				failure.Detail["trace_id"] = step.TraceID
			}
		}
		if len(usage) > 0 {
			// Preserve reported usage without filling in missing counters.
			failure.Detail["partial_usage"] = fault.ParsedFailureBody("", usage, requestSecrets...)
		}
		// Upstream errors occasionally echo a credential in free-form text.
		for _, key := range []string{"message", "body", "partial_usage"} {
			if value, ok := failure.Detail[key].(string); ok {
				failure.Detail[key] = fault.RedactSecrets(value, requestSecrets)
			}
		}
		defer func() { failure.Message = fault.ConciseFailureMessage(failure) }()
		if step.Delivery == fault.InferenceStarted {
			failure.Detail["upstream_execution_started"] = true
		}
		// Keep a known refusal for account health even if cancellation races
		// with reading it. infer still honors cancellation before any replay.
		if step.Delivery == fault.InferenceRejected || failure.Kind == "auth" || failure.Kind == "quota" || failure.SharedRestriction {
			return
		}
		if parent.Err() != nil {
			failure.Kind, failure.Code, failure.Message = "canceled", "canceled", "客户端已断开"
			return
		}
		if cause, ok := context.Cause(ctx).(*fault.Failure); ok {
			failure.Kind, failure.Code, failure.Message = cause.Kind, cause.Code, cause.Message
			failure.Retryable = true
			failure.Detail["kind"], failure.Detail["code"], failure.Detail["message"] = cause.Kind, cause.Code, cause.Message
		}
	}()
	r := &wire.Result{Calls: []any{}, Usage: shared.M{}}
	metadata := maps.Clone(shared.Obj(o.Upstream.Body["metadata"]))
	metadata["user_id"] = requestMetadataUserID(
		shared.Str(account["device_mid"]),
		o.SessionID,
	)
	upstreamBody := shared.Merge(o.Upstream.Body, shared.M{"metadata": metadata})
	beta := anthropicBetaHeader(o.AnthropicBeta, o.WebSearchBeta)
	ctx, release, e := a.pinOutboundProxy(ctx, account)
	if e != nil {
		return nil, routing.AsProxyFailure(e)
	}
	defer release()
	scope := a.upstreamScope(ctx, account, a.origin, true)
	scope.inference = true
	scope.model = modelCooldownKey(scope.account, o.Model)
	ctx, finish, gateFailure := a.beginUpstreamRequest(ctx, scope)
	if gateFailure != nil {
		return nil, gateFailure
	}
	defer func() { a.prepareProxyFailover(ctx, failure) }()
	defer func() { finish(failure) }()
	client, e := a.upstreamClient(upstreamClientKey{proxy: routing.SelectedProxy(ctx), inference: true})
	if e != nil {
		return nil, &fault.Failure{Kind: "invalid", Message: e.Error()}
	}
	req, err := http.NewRequestWithContext(ctx, "POST", a.origin+"/api/v1/zcode-plan/anthropic/v1/messages", bytes.NewReader(shared.JSONBytes(upstreamBody)))
	if err != nil {
		return nil, &fault.Failure{Message: err.Error()}
	}
	step.Stage = "credential"
	current, token, tokenFailure := a.currentAccountCredential(ctx, step.AccountID, true)
	if tokenFailure != nil {
		return nil, tokenFailure
	}
	if !sameAccountSnapshot(current, account) {
		return nil, &fault.Failure{Kind: "server", Code: "account_snapshot_changed", Retryable: true, LocalOnly: true, Message: "账号凭据或出站配置已更新，需重新调度"}
	}
	if accountdata.LoginJWTExpiredAt(accountdata.JwtExpiresAt(token), shared.NowMS()) {
		return nil, &fault.Failure{Kind: "auth", Code: "login_expired", Status: 401, Message: "ZCode 登录已过期，请重新授权"}
	}
	// This endpoint accepts the JSON body without a media type. Keep the configured
	// app version and send the credential only once.
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Zcode-App-Version", a.zcodeVersion())
	req.Header["User-Agent"] = nil // Suppress net/http's default User-Agent.
	if beta != "" {
		req.Header.Set("Anthropic-Beta", beta)
	}
	if o.Source.ForwardAttribution {
		req.Header.Set("X-Zcode-Session-Type", o.Source.SessionType)
		if o.Source.QuerySource != "" {
			req.Header.Set("X-Zcode-Query-Source", o.Source.QuerySource)
		}
	}
	step.Stage = "key_admission"
	if denied := a.authorizeDispatch(ctx, o, step.AccountID); denied != nil {
		return nil, denied
	}
	requestDetail = shared.M{"session_id": o.SessionID, "session_type": o.Source.SessionType, "query_source": o.Source.QuerySource, "template_mode": o.Source.Template.Mode}
	requestSecrets = []string{token}
	step.Stage, step.Delivery = "transport", fault.InferenceUnknown
	*attempts = append(*attempts, attemptUsage{AccountID: step.AccountID, State: "unknown"})
	attempt := &(*attempts)[len(*attempts)-1]
	upstreamAttempted = true
	o.Timing.sent = time.Now()
	// The configured net/http Transport calls GotConn before it can write
	// the model POST, including on reused connections and HTTP/2 streams.
	var gotConn atomic.Bool
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { gotConn.Store(true) }}
	res, e = client.Do(req.WithContext(httptrace.WithClientTrace(ctx, trace)))
	if e != nil {
		if _, standard := client.Transport.(*http.Transport); standard && !gotConn.Load() {
			step.Delivery = fault.InferenceNotSent
		}
		return nil, routing.TransportFailure(ctx, e)
	}
	step.Stage, step.Status = "http_response", res.StatusCode
	// The upstream may return only a request ID. Use it to correlate logs for this attempt.
	for _, name := range []string{"X-Zcode-Trace-Id", "X-Trace-Id", "Trace-Id", "X-Request-Id", "Request-Id"} {
		if id := res.Header.Get(name); id != "" && len(id) <= 256 {
			r.TraceID = fault.RedactSecrets(id, requestSecrets)
			step.TraceID = r.TraceID
			break
		}
	}
	refreshIdle()
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		b, readError := readModelBody(res.Body, 1<<20)
		decoded := shared.ParseBytes(b, nil)
		payload, parsed := decoded.(shared.M)
		rawUsage := shared.Obj(payload["usage"])
		attempt.record(rawUsage, false)
		if readError != nil {
			failure := routing.TransportFailure(ctx, readError)
			failure.Detail = fault.FailureDetail(failure)
			failure.Detail["body"] = fault.ParsedFailureBody(string(b), decoded, requestSecrets...)
			switch res.StatusCode {
			case http.StatusTooManyRequests:
				failure.Kind, failure.Code, failure.Status, failure.Message = "rate_limit", "rate_limit_error", res.StatusCode, "请求频率受限"
				failure.RetryAfter = fault.RetryAfter(res.Header.Get("Retry-After"), time.Now())
			case http.StatusServiceUnavailable, 529:
				failure.Kind, failure.Code, failure.Status, failure.Message = "overload", "overloaded_error", res.StatusCode, "上游服务过载"
				failure.RetryAfter = fault.RetryAfter(res.Header.Get("Retry-After"), time.Now())
			}
			failure.Detail["model_http_status"] = res.StatusCode
			step.Delivery = modelErrorOutcome(failure, rawUsage, false)
			return nil, failure
		}
		failure := fault.ParsedHTTPFailure(res, b, decoded, requestSecrets...)
		failure.Detail["model_http_status"] = res.StatusCode
		// A 429 body may end in the middle of its usage object even with
		// a clean HTTP EOF. Keep the rate limit and withhold replay.
		complete := res.StatusCode != http.StatusTooManyRequests || parsed
		step.Delivery = modelErrorOutcome(failure, rawUsage, complete)
		return nil, failure
	}
	// Accepted requests use the first-token timeout from here on.
	if admission != nil {
		admission.Stop()
	}
	r.HTTPStatus = res.StatusCode
	reader := bufio.NewReaderSize(res.Body, 512)
	stream, jsonObject := modelResponseFormat(reader, res.Header.Get("Content-Type"))
	var message shared.M
	if !stream {
		limit := int64(fault.FailureBodyLimit)
		if jsonObject {
			limit = upstreamJSONBodyLimit
		}
		body, readError := readModelBody(reader, limit)
		if len(body) == 0 && readError == nil {
			return nil, &fault.Failure{Status: http.StatusBadGateway, Code: "upstream_empty_response", Message: "上游结束响应，但未返回任何内容"}
		}
		decoded := shared.ParseBytes(body, nil)
		payload := shared.Obj(decoded)
		refused := upstreamRefused(payload)
		if readError == nil && !refused && validModelMessage(payload) {
			// For a buffered message the final status is already known. Reject a
			// truncated response before sending a single synthesized content event.
			if reason, _ := payload["stop_reason"].(string); strings.TrimSpace(reason) == "" {
				rawUsage := shared.Obj(payload["usage"])
				attempt.record(rawUsage, false)
				failure := &fault.Failure{Kind: "server", Status: http.StatusBadGateway, Code: "upstream_missing_stop_reason", Message: "上游结束响应时缺少有效的 stop_reason"}
				step.Delivery = modelErrorOutcome(failure, rawUsage, false)
				return nil, failure
			}
			message = payload
		} else {
			rawUsage := shared.Obj(payload["usage"])
			attempt.record(rawUsage, false)
			// A large JSON success is valid, but an oversized error must not
			// expand diagnostics or become new evidence for replay.
			if len(body) > fault.FailureBodyLimit {
				body, decoded = nil, nil
				if readError == nil {
					readError = errors.New("上游错误响应体超过诊断上限")
				}
			}
			if readError == nil && refused {
				// A successful HTTP status can still carry a business refusal.
				failure := fault.ParsedHTTPFailure(res, body, decoded, requestSecrets...)
				failure.Detail["model_http_status"] = res.StatusCode
				blocks, list := payload["content"].([]any)
				noContent := payload["content"] == nil || list && len(blocks) == 0
				step.Delivery = modelErrorOutcome(failure, rawUsage, noContent)
				return nil, failure
			}
			detail := shared.M{"body": fault.ParsedFailureBody(string(body), decoded, requestSecrets...)}
			if readError != nil {
				detail["read_error"] = fault.BoundedFailureText(readError.Error())
			}
			failure := &fault.Failure{Status: 502, Code: "upstream_invalid_content_type", Message: "上游未返回有效的 SSE 或消息", Detail: detail}
			step.Delivery = modelErrorOutcome(failure, rawUsage, readError == nil)
			return nil, failure
		}
	}
	content := map[int]shared.M{}
	step.Stage = "stream"
	openBlocks := map[int]*contentBuffer{}
	calls := map[int]shared.M{}
	toolIDs := map[string]bool{}
	// Chat streams consume deltas and Anthropic streams forward raw frames.
	// Responses also needs ordered native blocks for continuation history.
	keepBlocks := o.Protocol == "responses" || o.Protocol == "anthropic" && !o.Stream
	keepChat := o.Protocol == "chat" && !o.Stream
	var text, reasoning strings.Builder
	nativePending := []wire.Frame{}
	pendingBytes := 0
	// A buffered message already includes the final provider counters. They
	// remain valid even when a downstream write or local tool check fails.
	stopped, finalUsage := false, !stream
	usage = shared.Obj(message["usage"])
	defer func() {
		if failure != nil {
			attempt.record(usage, !stream || stopped && finalUsage)
		}
	}()
	hasOutput := false
	lastContentIndex := -1
	emptyCallIndices := []int{}
	var incompleteEvents []wire.Event
	// A retried non-streaming request starts with a fresh output. Streaming
	// requests feed the same assembler through Stream.OnEvent.
	var responseOutput *wire.ResponseOutput
	if o.Protocol == "responses" && !o.Stream {
		responseOutput = wire.NewResponseOutput(o.Tools)
	}
	nativeOutput := func() {
		if o.Protocol == "anthropic" {
			o.Timing.observeOutput("native_event")
		}
		refreshIdle()
		admit()
	}
	emit := func(ev wire.Event) error {
		hasText := ev.HasText()
		if hasText {
			if ev.Type == "text_delta" {
				r.HasText = true
				if keepChat || o.Protocol == "responses" {
					text.WriteString(ev.Text)
				}
			} else {
				r.HasReasoning = true
				if keepChat {
					reasoning.WriteString(ev.Text)
				}
			}
		}
		if hasText || ev.Type == "tool_start" || ev.Type == "web_search_start" {
			o.Timing.observeOutput(ev.Type)
			refreshIdle()
			admit()
		} else if ev.Type == "tool_delta" && ev.Delta != "" || ev.Type == "tool_end" ||
			ev.Type == "web_search_query" || ev.Type == "web_search_result" {
			refreshIdle()
		}
		if responseOutput != nil {
			return responseOutput.OnEvent(ev)
		}
		if o.OnEvent == nil {
			return nil
		}
		return o.OnEvent(ev)
	}
	finishTool := func(idx int, block shared.M, raw string) error {
		arguments := block["input"]
		if err := o.Tools.ValidateCall(ctx, shared.Str(block["name"]), arguments); err != nil {
			return err
		}
		if raw == "" && o.Protocol != "anthropic" {
			raw = shared.JSON(arguments)
			if err := emit(wire.Event{Type: "tool_delta", Index: idx, Delta: raw}); err != nil {
				return err
			}
		}
		hasOutput = true
		if o.Protocol == "chat" {
			calls[idx] = o.Tools.ChatCall(block, raw)
		}
		return emit(wire.Event{Type: "tool_end", Index: idx, Delta: raw, Block: block})
	}
	markIncompleteTool := func(idx int, block shared.M, partial string) {
		if r.IncompleteCalls == nil {
			r.IncompleteCalls = map[string]bool{}
		}
		r.IncompleteCalls[shared.Str(block["id"])] = true
		if block["type"] == "tool_use" {
			// Chat can expose partial function arguments. A custom call needs
			// a complete, validated input string, including for an empty input.
			if o.Protocol == "chat" && o.Tools.ByName[shared.Str(block["name"])].Kind == "function" {
				calls[idx] = o.Tools.ChatCall(block, partial)
			}
			if o.Protocol == "responses" {
				incompleteEvents = append(incompleteEvents, wire.Event{Type: "tool_incomplete", Index: idx, Delta: partial})
			}
		}
	}
	streamActivity := false
	nativeStream := o.Stream && o.Protocol == "anthropic"
	consume := func(event shared.M, f wire.Frame) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if event == nil {
			if f.Data == "" {
				return nil
			}
			decoded := shared.Parse(f.Data, nil)
			var ok bool
			event, ok = decoded.(shared.M)
			if !ok {
				return &fault.Failure{Status: 502, Code: "upstream_invalid_sse_json", Message: "上游 SSE JSON 无效", Detail: shared.M{"body": fault.ParsedFailureBody(f.Data, decoded, requestSecrets...)}}
			}
		}
		typ := shared.Str(event["type"])
		idx := int(shared.Integer(event["index"]))
		if typ == "error" {
			wire.MergeUsageDelta(usage, shared.Obj(event["usage"]))
			failure := fault.ProviderFailure(event, 502, "", requestSecrets...)
			outcome := modelErrorOutcome(failure, usage, true)
			if step.Delivery != fault.InferenceStarted && (!streamActivity || outcome == fault.InferenceStarted) {
				step.Delivery = outcome
			}
			failure.Detail["body"] = fault.ParsedFailureBody(f.Data, event, requestSecrets...)
			return failure
		}
		if typ != "ping" {
			streamActivity = true
		}
		// Each decoded frame owns its maps. Raw forwarding uses the original SSE bytes.
		if typ == "message_start" {
			r.Native = shared.Obj(event["message"])
			if stream {
				maps.Copy(usage, shared.Obj(r.Native["usage"]))
			}
		}
		if typ == "content_block_start" {
			b := shared.Obj(event["content_block"])
			// Hosted calls and opaque native output are execution evidence for
			// every client protocol, even when there is no public event to emit.
			if opaqueContentBlock(b) && (b["type"] == "server_tool_use" || len(b) > 1) {
				nativeOutput()
			}
			if _, exists := content[idx]; exists {
				return fault.ProviderFailure(shared.M{"message": "上游内容块重复开始"}, 502, "")
			}
			lastContentIndex = idx
			content[idx] = b
			buffer := &contentBuffer{}
			if keepBlocks {
				buffer.text.WriteString(shared.Str(b["text"]))
				buffer.thinking.WriteString(shared.Str(b["thinking"]))
				buffer.signature.WriteString(shared.Str(b["signature"]))
			}
			openBlocks[idx] = buffer
			kind := shared.Str(b["type"])
			if wire.IsToolUseBlock(kind) {
				id, _ := b["id"].(string)
				name, _ := b["name"].(string)
				if strings.TrimSpace(id) == "" || toolIDs[id] || strings.TrimSpace(name) == "" {
					admit()
					return &fault.Failure{Kind: "server", Status: http.StatusBadGateway, Code: "invalid_tool_call", Message: "上游工具调用缺少 ID 或名称，或重复使用了 ID"}
				}
				toolIDs[id] = true
				if !o.Upstream.AllowsTool(name) {
					admit()
					return &fault.Failure{Kind: "server", Status: http.StatusBadGateway, Code: "invalid_tool_call", Message: "上游调用了本轮指定范围以外的工具"}
				}
				if kind == "tool_use" && o.Protocol != "anthropic" {
					if d := o.Tools.ByName[name]; d.Kind != "function" && d.Kind != "custom" {
						admit()
						return &fault.Failure{Kind: "server", Status: http.StatusBadGateway, Code: "invalid_tool_call", Message: "上游工具调用引用了未声明的工具"}
					}
				}
				if kind == "tool_use" {
					if e := emit(wire.Event{Type: "tool_start", Index: idx, ID: id, Name: name, Block: b}); e != nil {
						return e
					}
				}
			}
			if o.Protocol == "responses" && o.WebSearchBeta && b["type"] == "server_tool_use" && b["name"] == "web_search" {
				id := shared.Str(b["id"])
				hasOutput = true
				if e := emit(wire.Event{Type: "web_search_start", ID: id}); e != nil {
					return e
				}
			}
			if shared.Truth(b["text"]) {
				if e := emit(wire.Event{Type: "text_delta", Index: idx, Text: shared.Str(b["text"])}); e != nil {
					return e
				}
			}
			if shared.Truth(b["thinking"]) {
				if e := emit(wire.Event{Type: "reasoning_delta", Index: idx, Text: shared.Str(b["thinking"])}); e != nil {
					return e
				}
			}
		}
		if typ == "content_block_delta" {
			buffer := openBlocks[idx]
			if buffer == nil {
				// Drop orphan deltas before forwarding raw frames to Anthropic clients.
				return nil
			}
			b := content[idx]
			d := shared.Obj(event["delta"])
			switch shared.Str(d["type"]) {
			case "text_delta":
				s := shared.Str(d["text"])
				if keepBlocks {
					buffer.text.WriteString(s)
				}
				if e := emit(wire.Event{Type: "text_delta", Index: idx, Text: s}); e != nil {
					return e
				}
			case "thinking_delta":
				s := shared.Str(d["thinking"])
				if keepBlocks {
					buffer.thinking.WriteString(s)
				}
				if e := emit(wire.Event{Type: "reasoning_delta", Index: idx, Text: s}); e != nil {
					return e
				}
			case "signature_delta":
				if signature := shared.Str(d["signature"]); signature != "" {
					if keepBlocks {
						buffer.signature.WriteString(signature)
					} else if o.Protocol == "anthropic" && opaqueContentBlock(b) {
						hasOutput = true
					}
					nativeOutput()
				}
			case "citations_delta":
				b["citations"] = append(shared.Arr(b["citations"]), d["citation"])
			case "input_json_delta":
				s := shared.Str(d["partial_json"])
				buffer.partial.WriteString(s)
				if (b["type"] == "server_tool_use" || b["type"] == "mcp_tool_use") && s != "" {
					refreshIdle()
				}
				if b["type"] == "tool_use" {
					if e := emit(wire.Event{Type: "tool_delta", Index: idx, Delta: s}); e != nil {
						return e
					}
				}
			}
		}
		if typ == "content_block_stop" {
			buffer := openBlocks[idx]
			if buffer == nil {
				// Ignore stops for missing or already closed blocks.
				return nil
			}
			delete(openBlocks, idx)
			b := content[idx]
			if keepBlocks {
				for field, value := range map[string]*strings.Builder{"text": &buffer.text, "thinking": &buffer.thinking, "signature": &buffer.signature} {
					if value.Len() > 0 || b[field] != nil {
						b[field] = value.String()
					}
				}
			}
			kind := shared.Str(b["type"])
			partial := buffer.partial.String()
			inputComplete := true
			if wire.IsToolUseBlock(kind) {
				input, ok := b["input"].(shared.M)
				if partial != "" {
					input, ok = shared.Parse(partial, nil).(shared.M)
					if !ok {
						// A token limit may split a JSON object between deltas.
						inputComplete = false
						markIncompleteTool(idx, b, partial)
					} else {
						b["input"] = input
					}
				} else if b["input"] != nil && !ok {
					return &fault.Failure{Kind: "server", Status: http.StatusBadGateway, Code: "invalid_tool_input", Message: "上游工具调用的 input 必须为 JSON 对象"}
				}
				if partial == "" && len(input) == 0 {
					// Resolve the ambiguous empty placeholder at message_stop.
					emptyCallIndices = append(emptyCallIndices, idx)
				} else if kind == "tool_use" && inputComplete {
					if e := finishTool(idx, b, partial); e != nil {
						return e
					}
				}
			}
			if o.Protocol == "responses" {
				switch kind {
				case "server_tool_use":
					if b["name"] != "web_search" || !inputComplete {
						break
					}
					input := shared.Obj(b["input"])
					query, _ := input["search_query"].(string)
					if strings.TrimSpace(query) == "" {
						query, _ = input["query"].(string)
					}
					if e := emit(wire.Event{Type: "web_search_query", ID: shared.Str(b["id"]), Text: strings.TrimSpace(query)}); e != nil {
						return e
					}
				case "web_search_tool_result":
					if e := emit(wire.Event{Type: "web_search_result", ID: shared.Str(b["tool_use_id"]), Block: b}); e != nil {
						return e
					}
				case "text", "thinking":
					if e := emit(wire.Event{Type: "content_end", Index: idx, Block: b}); e != nil {
						return e
					}
				}
			}
		}
		if stream && (typ == "message_delta" || typ == "message_stop") {
			if delta := shared.Obj(event["usage"]); len(delta) > 0 && wire.MergeUsageDelta(usage, delta) {
				finalUsage = true
			}
		}
		if typ == "message_delta" {
			if r.Native == nil {
				return fault.ProviderFailure(shared.M{"message": "上游缺少 message_start"}, 502, "")
			}
			maps.Copy(r.Native, shared.Obj(event["delta"]))
		}
		if typ == "message_stop" {
			if r.Native == nil {
				return &fault.Failure{Status: http.StatusBadGateway, Code: "truncated_stream", Message: "上游事件流缺少 message_start"}
			}
			if len(openBlocks) > 0 {
				return fault.ProviderFailure(shared.M{"message": "上游事件流提前结束，内容块未关闭"}, 502, "")
			}
			// Final usage may still be available even if the terminal message is malformed.
			stopped = true
			r.FinishReason, _ = r.Native["stop_reason"].(string)
			if strings.TrimSpace(r.FinishReason) == "" {
				return &fault.Failure{
					Kind: "server", Status: http.StatusBadGateway, Code: "upstream_missing_stop_reason",
					Message: "上游结束响应时缺少有效的 stop_reason",
					Detail:  shared.M{"has_output_text": r.HasText, "has_reasoning_text": r.HasReasoning, "tool_calls_seen": len(toolIDs)},
				}
			}
			if len(r.IncompleteCalls) > 0 && !r.Incomplete() {
				return &fault.Failure{Kind: "server", Status: http.StatusBadGateway, Code: "invalid_tool_input", Message: "上游工具参数 JSON 不完整", Detail: shared.M{"stop_reason": r.FinishReason, "incomplete_tool_calls": len(r.IncompleteCalls)}}
			}
			for _, idx := range emptyCallIndices {
				block := content[idx]
				// A paused hosted turn can be resumed with its native call intact.
				pausedHostedCall := r.FinishReason == "pause_turn" && block["type"] != "tool_use" && block["input"] != nil
				if idx == lastContentIndex && r.Incomplete() && !pausedHostedCall {
					markIncompleteTool(idx, block, "")
					continue
				}
				if block["input"] == nil {
					block["input"] = shared.M{}
				}
				if block["type"] == "tool_use" {
					if e := finishTool(idx, block, ""); e != nil {
						return e
					}
				}
			}
			for _, event := range incompleteEvents {
				if e := emit(event); e != nil {
					return e
				}
			}
			hasOutput = hasOutput || r.HasText || r.HasReasoning || len(r.IncompleteCalls) > 0
			if !hasOutput && o.Protocol == "anthropic" {
				for _, block := range content {
					if len(block) > 1 && opaqueContentBlock(block) {
						hasOutput = true
						break
					}
				}
			}
			if !hasOutput && !r.Incomplete() && r.FinishReason != "stop_sequence" {
				return &fault.Failure{Status: http.StatusBadGateway, Code: "upstream_empty_response", Message: "上游结束响应，但未返回任何内容", Detail: shared.M{"stop_reason": r.FinishReason}}
			}
			admit()
		}
		if nativeStream {
			if step.Delivery == fault.InferenceStarted {
				for _, p := range nativePending {
					if e := emit(wire.Event{Type: "native_event", Frame: p}); e != nil {
						return e
					}
				}
				nativePending = nil
				pendingBytes = 0
				// Only pre-admission events need buffering. Forward later frames directly.
				if e := emit(wire.Event{Type: "native_event", Frame: f}); e != nil {
					return e
				}
			} else {
				nativePending = append(nativePending, f)
				pendingBytes += len(f.Raw)
				if pendingBytes > 1<<20 {
					return fault.ProviderFailure(shared.M{"message": "上游 SSE 前导事件超过 1MB"}, 502, "")
				}
			}
		}
		if stopped {
			return errStopSSE
		}
		return nil
	}
	if message != nil {
		e = consumeModelMessage(message, nativeStream, consume)
	} else {
		readSSE := wire.ReadSSEData
		if nativeStream {
			readSSE = wire.ReadSSE
		}
		e = readSSE(reader, func(f wire.Frame) error {
			return consume(nil, f)
		})
	}
	if e != nil && e != errStopSSE {
		if f, ok := e.(*fault.Failure); ok {
			return nil, f
		}
		return nil, &fault.Failure{Kind: "network", Code: "upstream_stream_error", Message: e.Error(), Retryable: true}
	}
	if !stopped {
		return nil, &fault.Failure{Status: 502, Code: "truncated_stream", Kind: "server", Message: "上游事件流提前结束，缺少 message_stop", Retryable: true}
	}
	if keepBlocks {
		blocks := make([]any, 0, len(content))
		for _, i := range slices.Sorted(maps.Keys(content)) {
			blocks = append(blocks, content[i])
		}
		r.Native["content"], r.Native["usage"] = blocks, usage
	}
	for _, i := range slices.Sorted(maps.Keys(calls)) {
		r.Calls = append(r.Calls, calls[i])
	}
	r.Text, r.Reasoning = text.String(), reasoning.String()
	if responseOutput != nil {
		r.Output = responseOutput.Finish(r)
	}
	attempt.record(usage, finalUsage)
	r.Usage = attempt.Usage
	if hasOutput {
		switch {
		case attempt.State != "complete" || r.Usage["inputTokens"] == nil || r.Usage["outputTokens"] == nil:
			r.UsageWarning = "upstream_usage_missing"
		case shared.Num(r.Usage["outputTokens"]) == 0:
			r.UsageWarning = "upstream_usage_zero"
		}
	}
	return r, nil
}

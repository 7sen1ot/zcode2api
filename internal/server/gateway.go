package server

import (
	"context"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	accountdata "zcode2api/internal/account"
	settings "zcode2api/internal/config"
	"zcode2api/internal/fault"
	wire "zcode2api/internal/protocol"
	"zcode2api/internal/shared"
)

func (a *App) GatewayHandler() http.Handler {
	return a.guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "authorization, content-type, x-api-key, anthropic-version, anthropic-beta, x-session-id, thread-id, session-id, x-zcode-instruction-mode, x-zcode-session-type, x-zcode-query-source, x-zcode-template-mode, x-zcode-reuse-tools")
		w.Header().Set("Access-Control-Expose-Headers", "X-Zcode-Instruction-Mode, X-Zcode-Compatibility, X-Zcode-Grammar-Validation, X-Zcode-Session-Type, X-Zcode-Query-Source, X-Zcode-Template-Mode, X-Zcode-Tools-Reused, X-Zcode-Token-Count, Retry-After, X-Retry-Attempts")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, PUT, DELETE, OPTIONS")
		if r.Method == "OPTIONS" {
			w.WriteHeader(204)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1/v1/") || r.URL.Path == "/v1/v1" {
			r.URL.Path = strings.TrimPrefix(r.URL.Path, "/v1")
		}
		if a.health(w, r, "gateway") {
			return
		}
		protocol := "chat"
		if strings.HasPrefix(r.URL.Path, "/v1/messages") {
			protocol = "anthropic"
		} else if strings.HasPrefix(r.URL.Path, "/v1/responses") {
			protocol = "responses"
		}
		identity, f := a.authenticate(r)
		if f != nil {
			a.rejectBeforeBody(w, r, f, protocol)
			return
		}
		k := identity.Key
		path := r.URL.Path
		switch {
		case r.Method == "GET" && (path == "/v1/models" || strings.HasPrefix(path, "/v1/models/")):
			aliases := shared.Obj(a.configValue("aliases"))
			models, err := a.models(r.Context(), k, aliases)
			if err != nil {
				a.log.Printf("read gateway model catalog: %v", err)
				a.sendFailure(w, gatewayStorageUnavailable("暂时无法读取模型列表"), protocol)
				return
			}
			if path != "/v1/models" {
				target := resolveModel(strings.TrimPrefix(path, "/v1/models/"), aliases)
				for _, v := range models {
					if v["id"] == target {
						w.Header().Set("X-Upstream-Model", target)
						writeJSON(w, 200, v)
						return
					}
				}
				writeJSON(w, 404, shared.M{"error": shared.M{"type": "not_found_error", "code": "model_not_found", "message": "模型不存在或当前密钥不可访问"}})
				return
			}
			var firstID, lastID any
			if len(models) > 0 {
				firstID = models[0]["id"]
				lastID = models[len(models)-1]["id"]
			}
			writeJSON(w, 200, shared.M{"object": "list", "data": models, "has_more": false, "first_id": firstID, "last_id": lastID})
			return
		case r.Method == "GET" && path == "/v1/usage":
			var remain any
			if k["quota_limit"] != nil {
				remain = max(int64(0), shared.Integer(k["quota_limit"])-shared.Integer(k["used_units"]))
			}
			writeJSON(w, 200, shared.M{"key": shared.M{"id": k["id"], "name": k["name"], "created_at": k["created_at"]}, "used_units": k["used_units"], "quota_limit": k["quota_limit"], "remaining": remain, "expires_at": k["expires_at"], "last_used_at": k["last_used_at"], "server_time": shared.NowMS()})
			return
		case strings.HasPrefix(path, "/v1/responses/") && (r.Method == "GET" || r.Method == "DELETE"):
			id := strings.TrimPrefix(path, "/v1/responses/")
			keyID := shared.Str(k["id"])
			if r.Method == "DELETE" {
				writeJSON(w, 200, shared.M{"id": id, "object": "response", "deleted": a.responses.delete(id, keyID)})
				return
			}
			entry, ok := a.responses.get(id, keyID, true)
			if ok {
				writeJSON(w, 200, entry.Response)
			} else {
				writeJSON(w, 404, shared.M{"error": shared.M{"type": "invalid_request_error", "code": "response_not_found", "message": fmt.Sprintf("响应不存在（仅保留最近 %d 条，重启后失效）", maxStoredResponses)}})
			}
			return
		case r.Method == "POST" && (path == "/v1/chat/completions" || path == "/v1/messages" || path == "/v1/responses" || path == "/v1/messages/count_tokens"):
			if path != "/v1/messages/count_tokens" {
				if failure := keyQuotaFailure(k); failure != nil {
					a.rejectBeforeBody(w, r, failure, protocol)
					return
				}
			}
			preparing := time.Now()
			body, e := readBody(w, r)
			if e != nil {
				a.sendFailure(w, e.(*fault.Failure), protocol)
				return
			}
			requestedModel := shared.Str(body["model"])
			aliases := shared.Obj(a.configValue("aliases"))
			model := resolveModel(requestedModel, aliases)
			if model == "" {
				a.sendFailure(w, &fault.Failure{Kind: "invalid", Code: "unsupported_model", Message: "网关仅支持 " + strings.Join(wire.SupportedModels(), "、")}, protocol)
				return
			}
			w.Header().Set("X-Upstream-Model", model)
			if wire.ModelSuffix.MatchString(requestedModel) {
				w.Header().Set("X-Model-Context-Hint", "not-enforced")
			}
			if !modelAllowed(k, model, aliases) {
				a.sendFailure(w, &fault.Failure{Kind: "permission", Code: "model_not_allowed", Message: "模型不在该密钥白名单"}, protocol)
				return
			}
			level, err := a.effectiveEffort(body, k)
			if err != nil {
				a.sendFailure(w, &fault.Failure{Kind: "invalid", Code: "invalid_reasoning_effort", Message: err.Error()}, protocol)
				return
			}
			if path == "/v1/messages/count_tokens" {
				a.handleCountTokens(w, r, body, model, level)
				return
			}
			a.handleInference(w, r, body, identity, protocol, model, level, &requestTiming{start: started, preparing: preparing})
			return
		}
		writeJSON(w, 404, shared.M{"error": shared.M{"type": "invalid_request_error", "code": "not_found", "message": "未知路径 " + r.Method + " " + path}})
	}))
}

func (a *App) models(ctx context.Context, k, aliases shared.M) ([]shared.M, error) {
	pools, err := a.accountPools(ctx, shared.Str(k["group_order"]), "a.id,a.capabilities")
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	wildcard := false
	for _, pool := range pools {
		for _, account := range pool.accounts {
			models := accountdata.AccountModels(account.row)
			wildcard = wildcard || len(models) == 0
			for _, id := range models {
				ids[strings.ToLower(id)] = true
			}
		}
	}
	aliasesByTarget := map[string][]string{}
	for alias := range aliases {
		target := resolveModel(alias, aliases)
		aliasesByTarget[target] = append(aliasesByTarget[target], alias)
	}
	out := []shared.M{}
	for _, target := range wire.SupportedModels() {
		if (!wildcard && !ids[strings.ToLower(target)]) || !modelAllowed(k, target, aliases) {
			continue
		}
		matches := aliasesByTarget[target]
		if matches == nil {
			matches = []string{}
		}
		sort.Strings(matches)
		out = append(out, shared.M{"id": target, "object": "model", "type": "model", "created": 0, "created_at": "1970-01-01T00:00:00Z", "display_name": target, "owned_by": "zcode-start-plan", "aliases": matches, "context_window": wire.ContextWindow, "max_output_tokens": wire.MaxOutputTokens})
	}
	sort.Slice(out, func(i, j int) bool {
		return shared.Str(out[i]["id"]) < shared.Str(out[j]["id"])
	})
	return out, nil
}

func (a *App) handleCountTokens(w http.ResponseWriter, r *http.Request, body shared.M, model, level string) {
	const protocol = "anthropic"
	source, err := a.parseInferenceSource(r)
	if err != nil {
		a.sendFailure(w, err.(*fault.Failure), protocol)
		return
	}
	tools, err := wire.NewToolCatalog(r.Context(), a.root, body["tools"], protocol)
	if err != nil {
		a.sendFailure(w, err.(*fault.Failure), protocol)
		return
	}
	upstream, err := wire.BuildRequest(wire.ForTokenCount, body, protocol, model, level, tools, &wire.InstructionContext{}, source.Template)
	if err != nil {
		a.sendFailure(w, err.(*fault.Failure), protocol)
		return
	}
	setCompatibilityHeader(w, upstream)
	w.Header().Set("X-Zcode-Token-Count", "estimated")
	writeJSON(w, 200, shared.M{"input_tokens": wire.EstimateInputTokens(upstream.Body)})
}

func setCompatibilityHeader(w http.ResponseWriter, upstream *wire.PreparedRequest) {
	if len(upstream.Compatibility) > 0 {
		w.Header().Set("X-Zcode-Compatibility", strings.Join(upstream.Compatibility, ", "))
	}
}

func (a *App) rejectBeforeBody(w http.ResponseWriter, r *http.Request, f *fault.Failure, protocol string) {
	// On closing HTTP/1 connections net/http skips its normal body drain.
	// Unread upload data can then reset the socket before the client receives the error.
	if r.ProtoMajor == 1 && r.Close && r.ContentLength != 0 && r.Header.Get("Expect") == "" {
		if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(250 * time.Millisecond)); err == nil {
			_, _ = io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 256<<10))
		}
	}
	a.sendFailure(w, f, protocol)
}

func (a *App) sendFailure(w http.ResponseWriter, f *fault.Failure, protocol string) {
	status, shape := wire.ErrorShape(f, protocol)
	if f.RetryAfter > 0 || status == 429 && f.Code != "quota_exceeded" || status == 503 || status == 529 {
		d := f.RetryAfter
		if d <= 0 {
			d = busyWait(a.retryParams())
		}
		w.Header().Set("Retry-After", fmt.Sprint(fault.RetryAfterSeconds(d)))
	}
	w.Header().Set("X-Retry-Attempts", fmt.Sprint(f.Attempts))
	body := shared.M{"error": shape}
	if protocol == "anthropic" {
		body["type"] = "error"
	}
	writeJSON(w, status, body)
}

func (a *App) handleInference(w http.ResponseWriter, r *http.Request, body shared.M, identity gatewayIdentity, protocol, model, level string, timing *requestTiming) {
	k := identity.Key
	options, e := parseResponseOptions(body, protocol)
	if e != nil {
		a.sendFailure(w, e.(*fault.Failure), protocol)
		return
	}
	source, failure := a.parseInferenceSource(r)
	if failure != nil {
		a.sendFailure(w, failure.(*fault.Failure), protocol)
		return
	}
	w.Header().Set("X-Zcode-Session-Type", source.SessionType)
	w.Header().Set("X-Zcode-Template-Mode", source.Template.Mode)
	if source.QuerySource != "" {
		w.Header().Set("X-Zcode-Query-Source", source.QuerySource)
	}
	payload := body
	var previous responseEntry
	if protocol == "responses" && shared.Truth(body["previous_response_id"]) {
		if err := wire.ValidateResponseInput(body["input"]); err != nil {
			a.sendFailure(w, err.(*fault.Failure), protocol)
			return
		}
		entry, ok := a.responses.get(shared.Str(body["previous_response_id"]), shared.Str(k["id"]), false)
		if !ok {
			writeJSON(w, 404, shared.M{"error": shared.M{"type": "invalid_request_error", "code": "response_not_found", "message": "previous_response_id 不存在或不属于当前密钥"}})
			return
		}
		previous = entry
		// Only continuation overrides mutate the payload. Store the original
		// input separately so the history records just this turn.
		payload = maps.Clone(body)
		payload["input"] = previous.History.withInput(inputItems(body["input"]))
	}
	var keepTools bool
	var reusedTools *responseToolSet
	if protocol == "responses" {
		switch strings.ToLower(strings.TrimSpace(r.Header.Get("X-Zcode-Reuse-Tools"))) {
		case "":
			keepTools = previous.Tools != nil
		case "true":
			keepTools = true
		case "false":
		default:
			a.sendFailure(w, &fault.Failure{Kind: "invalid", Code: "unsupported_request", Message: "X-Zcode-Reuse-Tools 只能为 true 或 false"}, protocol)
			return
		}
		if keepTools {
			reusedTools = previous.reuseTools(payload)
		}
	}
	mode := shared.Str(shared.Fallback(r.Header.Get("X-Zcode-Instruction-Mode"), payload["instruction_mode"]))
	if mode == "" && protocol != "anthropic" {
		mode = shared.Str(shared.Fallback(previous.InstructionMode, k["default_instruction_mode"]))
	}
	instructions, e := wire.NewInstructionContext(mode)
	if e != nil {
		a.sendFailure(w, e.(*fault.Failure), protocol)
		return
	}
	tools, e := wire.NewToolCatalog(r.Context(), a.root, payload["tools"], protocol)
	if e != nil {
		a.sendFailure(w, e.(*fault.Failure), protocol)
		return
	}
	upstream, e := wire.BuildRequest(wire.ForInference, payload, protocol, model, level, tools, instructions, source.Template)
	if e != nil {
		a.sendFailure(w, e.(*fault.Failure), protocol)
		return
	}
	// Log the effort actually sent to the model, including compatibility conversions.
	level = shared.Str(shared.Obj(upstream.Body["output_config"])["effort"])
	setCompatibilityHeader(w, upstream)
	if reusedTools != nil {
		w.Header().Set("X-Zcode-Tools-Reused", "true")
	}
	if protocol != "anthropic" && instructions.Mode == "history" {
		w.Header().Set("X-Zcode-Instruction-Mode", "history")
	} else if instructions.Used {
		w.Header().Set("X-Zcode-Instruction-Mode", "scoped-system")
	}
	for _, definition := range tools.ByName {
		if definition.Grammar != nil {
			w.Header().Set("X-Zcode-Grammar-Validation", "llguidance-post-generation")
			break
		}
	}
	prefix := "chatcmpl-"
	if protocol == "responses" {
		prefix = "resp_"
	}
	if protocol == "anthropic" {
		prefix = "msg_"
	}
	id := prefix + shared.UUID()
	keyID := shared.Str(k["id"])
	sessionID := conversationSessionID(r.Header, shared.Obj(body["metadata"]), keyID, previous.SessionID)
	// Responses keeps the session for continuations. Anonymous Chat and
	// Messages requests share only the key's account preference across turns.
	conversation := sessionID != "" || protocol == "responses"
	if sessionID == "" {
		sessionID = shared.Random(16)
	}
	affinity, sticky := keyID, shared.Num(k["sticky_minutes"])
	if conversation {
		sticky = math.Max(0, shared.Num(a.configValue("conversation_affinity_minutes")))
		if sticky > 0 {
			affinity = "session:" + sessionID + ":" + model
		}
	}
	o := inferOptions{
		gatewayIdentity: identity, Upstream: upstream, Tools: tools, Source: source,
		Protocol: protocol, Model: model, Level: level, ID: id, SessionID: sessionID,
		Affinity: affinity, Sticky: sticky, Stream: options.stream, Timing: timing,
		WebSearchBeta: wire.NeedsWebSearchBeta(upstream.Body, protocol),
	}
	if protocol == "anthropic" {
		o.AnthropicBeta = r.Header.Values("Anthropic-Beta")
	}
	ctx, cancel := a.operationContext(r.Context(), 0)
	defer cancel()
	w.Header().Set("X-Inference-Driver", settings.InferenceDriver)
	var storageReason string
	defer func() { a.finishUsageTiming(id, timing, storageReason) }()
	var stream *wire.Stream
	if o.Stream {
		stream = wire.NewStream(w, r, protocol, id, model, options.includeUsage, tools)
		defer stream.End()
		o.OnEvent = stream.OnEvent
		stopStream := context.AfterFunc(stream.Ctx, cancel)
		defer stopStream()
	}
	timing.prepare = time.Since(timing.preparing)
	result, f := a.infer(ctx, o)
	if f != nil {
		if stream == nil || !stream.Fail(f) {
			a.sendFailure(w, f, protocol)
		}
		return
	}
	var response shared.M
	if stream == nil {
		response = wire.BuildResponse(protocol, result, model, id)
	} else if protocol == "responses" {
		response = stream.FinalResponse(result)
	}
	if protocol == "responses" {
		response["store"] = options.store
	}
	var encoded []byte
	if options.store {
		entry := responseEntry{Key: keyID, SessionID: sessionID, Response: response}
		if stream == nil {
			encoded = shared.JSONBytes(response)
			entry.Bytes = len(encoded)
		} else {
			entry.Bytes = shared.JSONSize(response)
		}
		// Keep the instruction layout stable when the next turn omits a mode.
		if instructions.Mode == "history" || instructions.Mode == "scoped" {
			entry.InstructionMode = instructions.Mode
		}
		if keepTools {
			entry.Tools = reusedTools
			if definitions := shared.Arr(payload["tools"]); entry.Tools == nil && len(definitions) > 0 {
				entry.Tools = &responseToolSet{definitions: definitions, bytes: shared.JSONSize(definitions)}
			}
			if entry.Tools != nil {
				entry.ToolOptions = shared.M{}
				shared.CopyFields(entry.ToolOptions, payload, "tool_choice", "parallel_tool_calls")
			}
		}
		storageReason = a.responses.remember(entry, previous.History, inputItems(body["input"]), result.ContinuationItem())
		if storageReason != "" {
			encoded = nil // The response now includes the storage error.
			response["store"] = false
			response["x_zcode_storage_error"] = shared.M{"code": storageReason, "message": "本轮已生成，历史超过保存上限。下一轮请显式提交会话历史。"}
			a.log.Printf("response %s 未保存: %s", id, storageReason)
		}
	}
	if stream != nil {
		stream.Complete(result, response)
		return
	}
	w.Header().Set("X-Retry-Attempts", fmt.Sprint(result.Attempts))
	if encoded == nil {
		encoded = shared.JSONBytes(response)
	}
	writeJSONBytes(w, 200, encoded)
}

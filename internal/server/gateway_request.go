package server

import (
	_ "embed"
	"net/http"
	"regexp"
	"strings"

	"zcode2api/internal/fault"
	wire "zcode2api/internal/protocol"
	"zcode2api/internal/shared"
)

// Default insertion between the fixed custom-template opening and Harness.
// Embed it so packaged deployments do not need the source tree at runtime.
//
//go:embed system-prompt.md
var defaultSubagentInsert string

type inferenceSource struct {
	SessionType        string
	QuerySource        string
	Template           wire.SystemTemplate
	ForwardAttribution bool
}

// Claude Code composes user_id as user_<id>_session_<sid>_account_<acct>, so
// the session id must be extracted from the middle of the string, not its end.
// The quantifier stays lazy so the capture cannot swallow a following segment.
var sessionPattern = regexp.MustCompile(`(?:^|_)session_([a-zA-Z0-9-]{8,128}?)(?:_|$)`)

func validSessionID(id string) string {
	if len(id) > 1024 {
		return ""
	}
	return strings.TrimSpace(id)
}

// An explicit session may override a Responses parent. Codex headers are
// fallbacks, with each thread taking precedence over its enclosing session.
func conversationSessionID(h http.Header, metadata shared.M, keyID, parentID string) string {
	id := validSessionID(h.Get("X-Session-Id"))
	if userID, _ := metadata["user_id"].(string); id == "" && userID != "" {
		if m, ok := shared.Parse(userID, nil).(shared.M); ok {
			raw, _ := m["session_id"].(string)
			id = validSessionID(raw)
		} else if match := sessionPattern.FindStringSubmatch(userID); match != nil {
			id = match[1]
		}
	}
	if id == "" && parentID != "" {
		return parentID
	}
	if id == "" {
		id = validSessionID(h.Get("Thread-Id"))
	}
	if id == "" {
		id = validSessionID(h.Get("Session-Id"))
	}
	if id == "" {
		return ""
	}
	// Preserve the upstream ID that existing clients get for an explicit session.
	return shared.Hash(keyID + ":" + shared.Hash(id)[:24])[:32]
}

func inputItems(v any) []any {
	if s, ok := v.(string); ok {
		return []any{shared.M{"role": "user", "content": s}}
	}
	return shared.Arr(v)
}

// Matches ZCode runner-attribution.ts at fec975905a2abd4c07e35c40d51fa097a2258ec9.
var querySourcePattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

func (a *App) parseInferenceSource(r *http.Request) (inferenceSource, error) {
	cfg := a.config(
		"zcode_template_mode", "zcode_subagent_template",
		"zcode_subagent_insert_enabled", "zcode_subagent_harness_enabled", "zcode_subagent_files_enabled", "zcode_subagent_comments_enabled",
		"zcode_subagent_finishing_work_enabled", "zcode_subagent_memory_notes_enabled",
	)
	mode := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Zcode-Template-Mode")))
	explicitMode := mode != ""
	source := inferenceSource{
		SessionType: strings.ToLower(strings.TrimSpace(r.Header.Get("X-Zcode-Session-Type"))),
		QuerySource: strings.TrimSpace(r.Header.Get("X-Zcode-Query-Source")),
	}
	switch source.SessionType {
	case "", "main", "subagent":
	default:
		return source, fault.Invalid("X-Zcode-Session-Type 仅支持 main 或 subagent")
	}
	if !explicitMode {
		mode = shared.Str(shared.Fallback(cfg["zcode_template_mode"], wire.TemplateMain))
		if source.SessionType == "main" {
			mode = wire.TemplateMain
		} else if source.SessionType == "subagent" {
			mode = wire.TemplateSubagent
		}
	}
	custom := shared.Str(cfg["zcode_subagent_template"])
	if mode == wire.TemplateSubagent && shared.Truth(cfg["zcode_subagent_insert_enabled"]) && strings.TrimSpace(custom) == "" {
		custom = defaultSubagentInsert
	}
	template, err := wire.NewSystemTemplate(mode, custom)
	if err != nil {
		return source, err
	}
	template.InsertEnabled = shared.Truth(cfg["zcode_subagent_insert_enabled"])
	template.HarnessEnabled = shared.Truth(cfg["zcode_subagent_harness_enabled"])
	template.FilesEnabled = shared.Truth(cfg["zcode_subagent_files_enabled"])
	template.CommentsEnabled = shared.Truth(cfg["zcode_subagent_comments_enabled"])
	template.FinishingWorkEnabled = shared.Truth(cfg["zcode_subagent_finishing_work_enabled"])
	template.MemoryNotesEnabled = shared.Truth(cfg["zcode_subagent_memory_notes_enabled"])
	if explicitMode && source.SessionType != "" && source.SessionType != template.SessionType() {
		return source, fault.Invalid("X-Zcode-Session-Type 与 X-Zcode-Template-Mode 不一致")
	}
	// Ordinary main turns only need local attribution. Preserve explicit client choices.
	source.ForwardAttribution = template.SessionType() == wire.TemplateSubagent || source.SessionType != "" || querySourcePattern.MatchString(source.QuerySource)
	source.Template, source.SessionType = template, template.SessionType()
	if source.QuerySource == "" {
		source.QuerySource = template.QuerySource()
	} else if !querySourcePattern.MatchString(source.QuerySource) {
		// Official attribution omits invalid query sources instead of sending them.
		source.QuerySource = ""
	}
	return source, nil
}

type responseOptions struct {
	stream, includeUsage, store bool
}

func parseResponseOptions(body shared.M, protocol string) (responseOptions, error) {
	var opts responseOptions
	var ok bool
	if value := body["stream"]; value != nil {
		if opts.stream, ok = value.(bool); !ok {
			return opts, fault.Invalid("stream 必须为布尔值")
		}
	}
	switch protocol {
	case "chat":
		if value := body["stream_options"]; value != nil {
			fields, ok := value.(shared.M)
			if !ok {
				return opts, fault.Invalid("stream_options 必须为对象")
			}
			if usage := fields["include_usage"]; usage != nil {
				if opts.includeUsage, ok = usage.(bool); !ok {
					return opts, fault.Invalid("stream_options.include_usage 必须为布尔值")
				}
			}
		}
	case "responses":
		opts.store = true
		if value := body["store"]; value != nil {
			if opts.store, ok = value.(bool); !ok {
				return opts, fault.Invalid("store 必须为布尔值")
			}
		}
	}
	return opts, nil
}

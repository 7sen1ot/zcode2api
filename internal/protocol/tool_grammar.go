package protocol

import (
	"context"
	_ "embed"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"zcode2api/internal/fault"
	"zcode2api/internal/platform"
	"zcode2api/internal/shared"
)

//go:embed grammar_check.py
var grammarCheckScript string

var grammarSlots = make(chan struct{}, 4)

type grammarSpec struct{ Syntax, Definition string }

type toolGrammar struct {
	grammarSpec
	Python string
}

func grammarPython(root string) (string, error) {
	configured := os.Getenv("ZCODE2API_GRAMMAR_PYTHON")
	if configured == "" {
		return platform.DefaultPython(root, "grammar_python")
	}
	// Preserve existing working-directory paths, also support --root when
	// the service runs from a different directory.
	binary, err := exec.LookPath(configured)
	if err != nil && !filepath.IsAbs(configured) && strings.ContainsAny(configured, "/\\") {
		return platform.ResolveExecutable(root, configured)
	}
	return binary, err
}

// Share successful definition checks within one request. Each generated input
// still goes through its own isolated check.
func (c *ToolCatalog) toolGrammar(format shared.M) (*toolGrammar, error) {
	spec := grammarSpec{Syntax: shared.Str(format["syntax"]), Definition: shared.Str(format["definition"])}
	if (spec.Syntax != "lark" && spec.Syntax != "regex") || spec.Definition == "" || len(spec.Definition) > 64<<10 {
		return nil, fault.Invalid("grammar 必须使用 lark 或 regex，且定义不超过 64 KiB")
	}
	if g := c.grammars[spec]; g != nil {
		return g, nil
	}
	if c.grammars == nil {
		python, err := grammarPython(c.root)
		if err != nil {
			return nil, &fault.Failure{Kind: "exhausted", Code: "grammar_runtime_unavailable", Message: "找不到 grammar 校验的 Python；请检查 ZCODE2API_GRAMMAR_PYTHON 和 grammar_python/.venv"}
		}
		c.grammarPython = python
		c.grammars = make(map[grammarSpec]*toolGrammar)
	}
	g := &toolGrammar{grammarSpec: spec, Python: c.grammarPython}
	if e := g.check(c.ctx, nil); e != nil {
		return nil, e
	}
	c.grammars[spec] = g
	return g, nil
}

func (g *toolGrammar) check(parent context.Context, input *string) error {
	if input != nil && len(*input) > 1<<20 {
		return &fault.Failure{Kind: "server", Code: "grammar_input_too_large", Message: "grammar 工具输入超过 1 MiB，已阻止返回工具调用"}
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	select {
	case grammarSlots <- struct{}{}:
		defer func() { <-grammarSlots }()
	case <-ctx.Done():
		return &fault.Failure{Kind: "timeout", Code: "grammar_validation_timeout", Message: "等待 grammar 校验超时"}
	}
	request := shared.M{"syntax": g.Syntax, "definition": g.Definition}
	if input != nil {
		request["input"] = *input
	}
	command, output := platform.NewJSONCommand(ctx, g.Python, request, "-I", "-c", grammarCheckScript)
	if e := command.Run(); e != nil {
		if ctx.Err() != nil {
			return &fault.Failure{Kind: "timeout", Code: "grammar_validation_timeout", Message: "grammar 校验超时，已阻止返回工具调用"}
		}
		return &fault.Failure{Kind: "exhausted", Code: "grammar_runtime_unavailable", Message: "grammar 校验器无法运行；请安装 grammar_python/requirements.txt"}
	}
	result := shared.Obj(shared.ParseBytes(output.Value, nil))
	if shared.Truth(result["ok"]) {
		return nil
	}
	switch shared.Str(result["code"]) {
	case "invalid_grammar":
		return &fault.Failure{Kind: "invalid", Code: "invalid_grammar", Message: "grammar 无法完整校验：" + shared.Str(result["message"])}
	case "grammar_mismatch":
		return &fault.Failure{Kind: "server", Code: "grammar_mismatch", Message: "上游 custom 工具输入不符合 grammar，已阻止返回该工具调用"}
	default:
		return &fault.Failure{Kind: "exhausted", Code: "grammar_runtime_unavailable", Message: "grammar 校验器不可用；请安装 grammar_python/requirements.txt"}
	}
}

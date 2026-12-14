package stanzaexpr

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/parser"
	"github.com/expr-lang/expr/vm"
	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/stanza/entry"
)

type envCallPatcher struct{}

func (*envCallPatcher) Visit(node *ast.Node) {
	n, ok := (*node).(*ast.CallNode)
	if !ok {
		return
	}
	c, ok := n.Callee.(*ast.IdentifierNode)
	if !ok {
		return
	}
	if c.Value == "env" {
		c.Value = "os_env_func"
	}
}

type bodyFieldRefFinder struct {
	found bool
}

func (f *bodyFieldRefFinder) Visit(node *ast.Node) {
	if f.found {
		return
	}
	m, ok := (*node).(*ast.MemberNode)
	if !ok {
		return
	}
	if rootIdentifier(m.Node) == "body" {
		f.found = true
	}
}

func rootIdentifier(n ast.Node) string {
	switch cur := n.(type) {
	case *ast.IdentifierNode:
		return cur.Value
	case *ast.MemberNode:
		return rootIdentifier(cur.Node)
	default:
		return ""
	}
}

func exprOptions(extra ...expr.Option) []expr.Option {
	opts := []expr.Option{
		expr.AllowUndefinedVariables(),
		expr.Patch(&envCallPatcher{}),
		expr.Function("isJSON",
			func(params ...any) (any, error) {
				if len(params) != 1 {
					return false, fmt.Errorf("isJSON expects 1 argument, got %d", len(params))
				}
				s, ok := params[0].(string)
				if !ok {
					return false, nil
				}
				return json.Valid([]byte(s)), nil
			},
			new(func(any) bool),
		),
		expr.Function("unquote",
			func(params ...any) (any, error) {
				if len(params) != 1 {
					return "", fmt.Errorf("unquote expects 1 argument, got %d", len(params))
				}
				s, ok := params[0].(string)
				if !ok {
					return params[0], nil
				}
				if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
					if u, err := strconv.Unquote(s); err == nil {
						return u, nil
					}
				}
				return s, nil
			},
			new(func(any) any),
		),
	}
	return append(opts, extra...)
}

func detectBodyFieldRef(input string) bool {
	tree, err := parser.Parse(input)
	if err != nil {
		return false
	}
	finder := &bodyFieldRefFinder{}
	ast.Walk(&tree.Node, finder)
	return finder.found
}

// ExprCompile compiles an expression with stanza log helpers.
func ExprCompile(input string) (*vm.Program, bool, error) {
	prog, err := expr.Compile(input, exprOptions()...)
	if err != nil {
		return nil, false, err
	}
	return prog, detectBodyFieldRef(input), nil
}

// ExprCompileBool compiles a boolean expression for log filtering/routing and
// reports whether the expression accesses nested fields of `body`.
func ExprCompileBool(input string) (*vm.Program, bool, bool, error) {
	prog, err := expr.Compile(input, exprOptions(expr.AsBool())...)
	if err != nil {
		return nil, false, false, err
	}
	return prog, detectBodyFieldRef(input), false, nil
}

// RunWithExprEnv constructs the expression evaluation environment for e and
// invokes fn. When parseJSONBody is true and e.Body is a JSON object string,
// env["body"] is exposed as the decoded map so dotted body field lookups work.
func RunWithExprEnv(e *entry.Entry, parseJSONBody bool, extra map[string]any, fn func(env map[string]any) error) error {
	env := make(map[string]any, 12+len(extra))
	env["os_env_func"] = os.Getenv

	bodyVal := e.Body
	if parseJSONBody {
		if s, ok := bodyVal.(string); ok {
			trimmed := strings.TrimSpace(s)
			if len(trimmed) > 0 && trimmed[0] == '{' {
				var m map[string]any
				if err := json.Unmarshal([]byte(trimmed), &m); err == nil {
					bodyVal = m
				}
			}
		}
	}

	env["$"] = bodyVal
	env["body"] = bodyVal
	if e.Attributes != nil {
		env["attributes"] = e.Attributes
	} else {
		env["attributes"] = map[string]any{}
	}
	if e.Resource != nil {
		env["resource"] = e.Resource
	} else {
		env["resource"] = map[string]any{}
	}
	env["timestamp"] = e.Timestamp
	env["severity"] = int(e.Severity)
	env["severity_text"] = e.SeverityText
	if len(e.TraceID) > 0 {
		env["trace_id"] = e.TraceID
	} else {
		env["trace_id"] = nil
	}
	if len(e.SpanID) > 0 {
		env["span_id"] = e.SpanID
	} else {
		env["span_id"] = nil
	}
	if len(e.TraceFlags) > 0 {
		env["trace_flags"] = e.TraceFlags
	} else {
		env["trace_flags"] = nil
	}
	for k, v := range extra {
		env[k] = v
	}

	return fn(env)
}

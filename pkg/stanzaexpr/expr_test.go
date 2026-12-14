package stanzaexpr

import (
	"testing"

	"github.com/expr-lang/expr/vm"
	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/stanza/entry"
	"github.com/stretchr/testify/require"
)

func TestExprCompileBoolAndRunWithExprEnv(t *testing.T) {
	e := entry.New()
	e.Body = `{"msg":"hello world","code":200}`
	e.Attributes = map[string]any{"service": "api", "count": int64(5)}
	e.Resource = map[string]any{"env": "prod"}
	e.TraceID = []byte("trace123")

	t.Run("string body check", func(t *testing.T) {
		prog, hasBodyField, _, err := ExprCompileBool(`type(body) == "string" && isJSON(body) && type(fromJSON(unquote(body))) == "map"`)
		require.NoError(t, err)
		require.False(t, hasBodyField)

		var matched bool
		err = RunWithExprEnv(e, hasBodyField, nil, func(env map[string]any) error {
			out, err := vm.Run(prog, env)
			if err != nil {
				return err
			}
			matched = out.(bool)
			return nil
		})
		require.NoError(t, err)
		require.True(t, matched)
	})

	t.Run("dotted body field access parses JSON string body", func(t *testing.T) {
		prog, hasBodyField, _, err := ExprCompileBool(`body.msg != nil && lower(body.msg) contains "hello"`)
		require.NoError(t, err)
		require.True(t, hasBodyField)

		var matched bool
		err = RunWithExprEnv(e, hasBodyField, nil, func(env map[string]any) error {
			out, err := vm.Run(prog, env)
			if err != nil {
				return err
			}
			matched = out.(bool)
			return nil
		})
		require.NoError(t, err)
		require.True(t, matched)
	})

	t.Run("trace_id and span_id nil semantics", func(t *testing.T) {
		prog, hasBodyField, _, err := ExprCompileBool(`trace_id != nil && span_id == nil`)
		require.NoError(t, err)
		require.False(t, hasBodyField)

		var matched bool
		err = RunWithExprEnv(e, hasBodyField, nil, func(env map[string]any) error {
			out, err := vm.Run(prog, env)
			if err != nil {
				return err
			}
			matched = out.(bool)
			return nil
		})
		require.NoError(t, err)
		require.True(t, matched)
	})
}

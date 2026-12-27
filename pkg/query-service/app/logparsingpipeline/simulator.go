package logparsingpipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/expr-lang/expr/vm"
	"github.com/open-telemetry/opentelemetry-collector-contrib/pkg/stanza/entry"
	stanzahelper "github.com/open-telemetry/opentelemetry-collector-contrib/pkg/stanza/operator/helper"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"

	"hanzo.ai/o11y/pkg/stanzaexpr"
	"hanzo.ai/o11y/pkg/types/pipelinetypes"
)

// ErrInvalidConfig is returned when generated collector pipeline config fails
// validation or cannot be compiled.
var ErrInvalidConfig = errors.New("invalid pipeline collector config")

const baseSimulatorCollectorConfig = `receivers:
  noop:
processors:
  batch:
exporters:
  noop:
service:
  pipelines:
    logs:
      receivers: [noop]
      processors: [batch]
      exporters: [noop]
`

type compiledRoute struct {
	prog         *vm.Program
	hasBodyField bool
	output       string
}

type compiledOperator struct {
	op             pipelinetypes.PipelineOperator
	ifProg         *vm.Program
	ifHasBodyField bool
	routes         []compiledRoute
	regex          *regexp.Regexp
	grok           *compiledGrok
	timeParser     *stanzahelper.TimeParser
	severityParser *stanzahelper.SeverityParser
	traceParser    *stanzahelper.TraceParser
	parseFromField *entry.Field
	parseToField   *entry.Field
	fromField      *entry.Field
	toField        *entry.Field
	targetField    *entry.Field
	retainFields   []entry.Field
}

type compiledProcessor struct {
	name      string
	operators []*compiledOperator
	indexByID map[string]int
}

func simulateLogsProcessing(
	ctx context.Context,
	configGenerator func([]byte) ([]byte, error),
	inputPLogs []plog.Logs,
) ([]plog.Logs, []string, error) {
	updatedConf, err := configGenerator([]byte(baseSimulatorCollectorConfig))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}

	processors, err := compileProcessorsFromCollectorYAML(updatedConf)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}

	var outPLogs []plog.Logs
	var collectorErrs []string

	for _, pl := range inputPLogs {
		if err := ctx.Err(); err != nil {
			return nil, collectorErrs, err
		}
		entries := plogToEntries(pl)
		kept := make([]*entry.Entry, 0, len(entries))
		for _, ent := range entries {
			dropped := false
			for _, proc := range processors {
				errs, drop := proc.run(ent)
				collectorErrs = append(collectorErrs, errs...)
				if drop {
					dropped = true
					break
				}
			}
			if !dropped {
				kept = append(kept, ent)
			}
		}
		if len(kept) > 0 {
			outPLogs = append(outPLogs, entriesToPlogs(kept))
		}
	}

	return outPLogs, collectorErrs, nil
}

func compileProcessorsFromCollectorYAML(confBytes []byte) ([]*compiledProcessor, error) {
	var root map[string]any
	if err := yaml.Unmarshal(confBytes, &root); err != nil {
		return nil, fmt.Errorf("unmarshal collector config: %w", err)
	}

	pipe, err := getOtelPipelineFromConfig(root)
	if err != nil {
		return nil, err
	}
	if pipe.Pipelines.Logs == nil {
		return nil, fmt.Errorf("missing service.pipelines.logs")
	}

	rawProcs, _ := root["processors"].(map[string]any)
	var compiled []*compiledProcessor

	for _, procName := range pipe.Pipelines.Logs.Processors {
		if !hasO11yPipelineProcessorPrefix(procName) {
			continue
		}
		rawProcConf, ok := rawProcs[procName]
		if !ok {
			return nil, fmt.Errorf("processor %q referenced in pipeline not found in processors section", procName)
		}

		// Unescape `$$` -> `$` to mirror OTel Collector confmap env-var unescaping.
		unescaped := unescapeDollarValues(rawProcConf)
		procYAML, err := yaml.Marshal(unescaped)
		if err != nil {
			return nil, fmt.Errorf("marshal processor %q: %w", procName, err)
		}

		var proc pipelinetypes.Processor
		if err := yaml.Unmarshal(procYAML, &proc); err != nil {
			return nil, fmt.Errorf("unmarshal processor %q: %w", procName, err)
		}

		cp, err := compileProcessor(procName, proc.Operators)
		if err != nil {
			return nil, fmt.Errorf("compile processor %q: %w", procName, err)
		}
		compiled = append(compiled, cp)
	}

	return compiled, nil
}

func unescapeDollarValues(v any) any {
	switch x := v.(type) {
	case string:
		return strings.ReplaceAll(x, "$$", "$")
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = unescapeDollarValues(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[strings.ReplaceAll(k, "$$", "$")] = unescapeDollarValues(val)
		}
		return out
	default:
		return v
	}
}

func parseStanzaField(raw string) (*entry.Field, error) {
	if raw == "" {
		return nil, nil
	}
	var f entry.Field
	switch raw {
	case "body":
		f = entry.NewBodyField()
		return &f, nil
	case "attributes":
		f = entry.NewAttributeField()
		return &f, nil
	case "resource":
		f = entry.NewResourceField()
		return &f, nil
	}
	cleaned := strings.ReplaceAll(raw, "?.", ".")
	f, err := entry.NewField(cleaned)
	if err != nil {
		return nil, fmt.Errorf("invalid field %q: %w", raw, err)
	}
	return &f, nil
}

func compileProcessor(name string, ops []pipelinetypes.PipelineOperator) (*compiledProcessor, error) {
	cp := &compiledProcessor{
		name:      name,
		operators: make([]*compiledOperator, 0, len(ops)),
		indexByID: make(map[string]int, len(ops)),
	}

	for idx, op := range ops {
		co := &compiledOperator{op: op}
		if op.If != "" {
			prog, hasBody, _, err := stanzaexpr.ExprCompileBool(op.If)
			if err != nil {
				return nil, fmt.Errorf("operator %q invalid if expr %q: %w", op.ID, op.If, err)
			}
			co.ifProg = prog
			co.ifHasBodyField = hasBody
		}

		var err error
		switch op.Type {
		case "router":
			if op.Routes != nil {
				for _, r := range *op.Routes {
					prog, hasBody, _, err := stanzaexpr.ExprCompileBool(r.Expr)
					if err != nil {
						return nil, fmt.Errorf("router %q invalid route expr %q: %w", op.ID, r.Expr, err)
					}
					co.routes = append(co.routes, compiledRoute{
						prog:         prog,
						hasBodyField: hasBody,
						output:       r.Output,
					})
				}
			}

		case "noop", "normalize":
			// No extra compilation required.

		case "add":
			if co.targetField, err = parseStanzaField(op.Field); err != nil {
				return nil, err
			}

		case "remove":
			if co.targetField, err = parseStanzaField(op.Field); err != nil {
				return nil, err
			}

		case "copy", "move":
			if co.fromField, err = parseStanzaField(op.From); err != nil {
				return nil, err
			}
			if co.toField, err = parseStanzaField(op.To); err != nil {
				return nil, err
			}

		case "retain":
			for _, fStr := range op.Fields {
				f, err := parseStanzaField(fStr)
				if err != nil {
					return nil, err
				}
				if f != nil {
					co.retainFields = append(co.retainFields, *f)
				}
			}

		case "regex_parser":
			re, err := regexp.Compile(op.Regex)
			if err != nil {
				return nil, fmt.Errorf("regex_parser %q invalid regex: %w", op.ID, err)
			}
			co.regex = re
			pf := op.ParseFrom
			if pf == "" {
				pf = "body"
			}
			pt := op.ParseTo
			if pt == "" {
				pt = "attributes"
			}
			if co.parseFromField, err = parseStanzaField(pf); err != nil {
				return nil, err
			}
			if co.parseToField, err = parseStanzaField(pt); err != nil {
				return nil, err
			}

		case "grok_parser":
			g, err := compileGrok(op.Pattern)
			if err != nil {
				return nil, fmt.Errorf("grok_parser %q: %w", op.ID, err)
			}
			co.grok = g
			pf := op.ParseFrom
			if pf == "" {
				pf = "body"
			}
			pt := op.ParseTo
			if pt == "" {
				pt = "attributes"
			}
			if co.parseFromField, err = parseStanzaField(pf); err != nil {
				return nil, err
			}
			if co.parseToField, err = parseStanzaField(pt); err != nil {
				return nil, err
			}

		case "json_parser":
			pf := op.ParseFrom
			if pf == "" {
				pf = "body"
			}
			pt := op.ParseTo
			if pt == "" {
				pt = "attributes"
			}
			if co.parseFromField, err = parseStanzaField(pf); err != nil {
				return nil, err
			}
			if co.parseToField, err = parseStanzaField(pt); err != nil {
				return nil, err
			}

		case "time_parser":
			pf, err := parseStanzaField(op.ParseFrom)
			if err != nil {
				return nil, err
			}
			tp := stanzahelper.NewTimeParser()
			tp.ParseFrom = pf
			tp.Layout = op.Layout
			tp.LayoutType = op.LayoutType
			if err := tp.Validate(); err != nil {
				return nil, fmt.Errorf("time_parser %q: %w", op.ID, err)
			}
			co.timeParser = &tp

		case "severity_parser":
			pf, err := parseStanzaField(op.ParseFrom)
			if err != nil {
				return nil, err
			}
			sc := stanzahelper.NewSeverityConfig()
			sc.ParseFrom = pf
			sc.OverwriteText = op.OverwriteSeverityText
			if len(op.Mapping) > 0 {
				sc.Mapping = make(map[string]any, len(op.Mapping))
				for level, vals := range op.Mapping {
					items := make([]any, len(vals))
					for i, v := range vals {
						items[i] = v
					}
					sc.Mapping[level] = items
				}
			}
			sp, err := sc.Build(component.TelemetrySettings{Logger: zap.NewNop()})
			if err != nil {
				return nil, fmt.Errorf("severity_parser %q: %w", op.ID, err)
			}
			co.severityParser = &sp

		case "trace_parser":
			tp := stanzahelper.NewTraceParser()
			if op.TraceParser != nil {
				if op.TraceId != nil && op.TraceId.ParseFrom != "" {
					f, err := parseStanzaField(op.TraceId.ParseFrom)
					if err != nil {
						return nil, err
					}
					tp.TraceID = &stanzahelper.TraceIDConfig{ParseFrom: f}
				}
				if op.SpanId != nil && op.SpanId.ParseFrom != "" {
					f, err := parseStanzaField(op.SpanId.ParseFrom)
					if err != nil {
						return nil, err
					}
					tp.SpanID = &stanzahelper.SpanIDConfig{ParseFrom: f}
				}
				if op.TraceFlags != nil && op.TraceFlags.ParseFrom != "" {
					f, err := parseStanzaField(op.TraceFlags.ParseFrom)
					if err != nil {
						return nil, err
					}
					tp.TraceFlags = &stanzahelper.TraceFlagsConfig{ParseFrom: f}
				}
			}
			if err := tp.Validate(); err != nil {
				return nil, fmt.Errorf("trace_parser %q: %w", op.ID, err)
			}
			co.traceParser = &tp

		default:
			return nil, fmt.Errorf("unsupported operator type %q in operator %q", op.Type, op.ID)
		}

		cp.operators = append(cp.operators, co)
		if op.ID != "" {
			cp.indexByID[op.ID] = idx
		}
	}

	return cp, nil
}

func (cp *compiledProcessor) run(e *entry.Entry) ([]string, bool) {
	if len(cp.operators) == 0 {
		return nil, false
	}

	var errs []string
	idx := 0
	const maxSteps = 1000
	for step := 0; step < maxSteps && idx >= 0 && idx < len(cp.operators); step++ {
		co := cp.operators[idx]

		// Evaluate optional `if` guard.
		if co.ifProg != nil {
			matched, evalErr := evalBoolProg(e, co.ifProg, co.ifHasBodyField)
			if evalErr != nil || !matched {
				idx = cp.nextIndex(co.op, idx)
				continue
			}
		}

		// Router selects the next operator explicitly.
		if co.op.Type == "router" {
			nextID := co.op.Default
			for _, r := range co.routes {
				matched, evalErr := evalBoolProg(e, r.prog, r.hasBodyField)
				if evalErr == nil && matched {
					nextID = r.output
					break
				}
			}
			if nextID == "" {
				return errs, false
			}
			targetIdx, ok := cp.indexByID[nextID]
			if !ok {
				return errs, false
			}
			idx = targetIdx
			continue
		}

		if err := co.exec(e); err != nil {
			onErr := co.op.OnError
			if onErr != stanzahelper.SendOnErrorQuiet && onErr != stanzahelper.DropOnErrorQuiet {
				errs = append(errs, fmt.Sprintf("operator %s (%s): %v", co.op.ID, co.op.Type, err))
			}
			if onErr == stanzahelper.DropOnError || onErr == stanzahelper.DropOnErrorQuiet {
				return errs, true
			}
		}

		idx = cp.nextIndex(co.op, idx)
	}
	return errs, false
}

func (cp *compiledProcessor) nextIndex(op pipelinetypes.PipelineOperator, cur int) int {
	if op.Output != "" {
		if next, ok := cp.indexByID[op.Output]; ok {
			return next
		}
		return len(cp.operators)
	}
	return cur + 1
}

func evalBoolProg(e *entry.Entry, prog *vm.Program, hasBodyField bool) (bool, error) {
	var matched bool
	err := stanzaexpr.RunWithExprEnv(e, hasBodyField, nil, func(env map[string]any) error {
		out, err := vm.Run(prog, env)
		if err != nil {
			return err
		}
		b, ok := out.(bool)
		if !ok {
			return fmt.Errorf("expression did not evaluate to bool: %T", out)
		}
		matched = b
		return nil
	})
	return matched, err
}

func (co *compiledOperator) exec(e *entry.Entry) error {
	switch co.op.Type {
	case "noop", "normalize":
		return nil

	case "add":
		val, ok, err := evalAddValue(e, co.op.Value)
		if err != nil {
			return err
		}
		if !ok || val == nil {
			return nil
		}
		return co.targetField.Set(e, val)

	case "remove":
		co.targetField.Delete(e)
		return nil

	case "copy":
		v, ok := co.fromField.Get(e)
		if !ok {
			return fmt.Errorf("field %s does not exist", co.op.From)
		}
		return co.toField.Set(e, v)

	case "move":
		v, ok := co.fromField.Delete(e)
		if !ok {
			return fmt.Errorf("field %s does not exist", co.op.From)
		}
		return co.toField.Set(e, v)

	case "retain":
		saved := make([]struct {
			field entry.Field
			val   any
		}, 0, len(co.retainFields))
		for _, f := range co.retainFields {
			if v, ok := f.Get(e); ok {
				saved = append(saved, struct {
					field entry.Field
					val   any
				}{field: f, val: v})
			}
		}
		e.Attributes = map[string]any{}
		for _, item := range saved {
			if err := item.field.Set(e, item.val); err != nil {
				return err
			}
		}
		return nil

	case "regex_parser":
		raw, ok := co.parseFromField.Get(e)
		if !ok {
			return fmt.Errorf("parse_from field %s not found", co.op.ParseFrom)
		}
		str, ok := raw.(string)
		if !ok {
			return fmt.Errorf("parse_from field %s is not a string (%T)", co.op.ParseFrom, raw)
		}
		matches := co.regex.FindStringSubmatch(str)
		if matches == nil {
			return fmt.Errorf("regex did not match input")
		}
		parsed := make(map[string]any)
		for i, name := range co.regex.SubexpNames() {
			if i == 0 || name == "" {
				continue
			}
			parsed[name] = matches[i]
		}
		return writeParsedMap(e, co.op.ParseTo, co.parseToField, parsed)

	case "grok_parser":
		raw, ok := co.parseFromField.Get(e)
		if !ok {
			return fmt.Errorf("parse_from field %s not found", co.op.ParseFrom)
		}
		str, ok := raw.(string)
		if !ok {
			return fmt.Errorf("parse_from field %s is not a string (%T)", co.op.ParseFrom, raw)
		}
		parsed, matched := co.grok.parse(str)
		if !matched {
			return fmt.Errorf("grok pattern did not match input")
		}
		return writeParsedMap(e, co.op.ParseTo, co.parseToField, parsed)

	case "json_parser":
		raw, ok := co.parseFromField.Get(e)
		if !ok {
			return fmt.Errorf("parse_from field %s not found", co.op.ParseFrom)
		}
		var parsed any
		switch v := raw.(type) {
		case string:
			s := v
			if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
				if u, err := strconv.Unquote(s); err == nil {
					s = u
				}
			}
			if err := json.Unmarshal([]byte(s), &parsed); err != nil {
				return fmt.Errorf("invalid JSON: %w", err)
			}
		case map[string]any:
			parsed = v
		default:
			return fmt.Errorf("parse_from field %s is not a string or map (%T)", co.op.ParseFrom, raw)
		}

		if m, ok := parsed.(map[string]any); ok {
			if co.op.EnableFlattening {
				prefix := ""
				if co.op.EnablePaths {
					prefix = co.op.PathPrefix
				}
				m = flattenMap(m, prefix, co.op.MaxFlatteningDepth, 0)
			}
			return writeParsedMap(e, co.op.ParseTo, co.parseToField, m)
		}
		return co.parseToField.Set(e, parsed)

	case "time_parser":
		return co.timeParser.Parse(e)

	case "severity_parser":
		return co.severityParser.Parse(e)

	case "trace_parser":
		return co.traceParser.Parse(e)

	default:
		return fmt.Errorf("unsupported operator type %q", co.op.Type)
	}
}

func writeParsedMap(e *entry.Entry, parseTo string, field *entry.Field, parsed map[string]any) error {
	target := parseTo
	if target == "" {
		target = "attributes"
	}
	switch target {
	case "attributes":
		if e.Attributes == nil {
			e.Attributes = make(map[string]any, len(parsed))
		}
		for k, v := range parsed {
			e.Attributes[k] = v
		}
		return nil
	case "resource":
		if e.Resource == nil {
			e.Resource = make(map[string]any, len(parsed))
		}
		for k, v := range parsed {
			e.Resource[k] = v
		}
		return nil
	default:
		return field.Set(e, parsed)
	}
}

func flattenMap(src map[string]any, prefix string, maxDepth int, depth int) map[string]any {
	out := make(map[string]any, len(src))
	for k, v := range src {
		key := k
		if prefix != "" {
			key = prefix + "." + k
		}
		if sub, ok := v.(map[string]any); ok && (maxDepth <= 0 || depth < maxDepth) {
			for fk, fv := range flattenMap(sub, key, maxDepth, depth+1) {
				out[fk] = fv
			}
		} else {
			out[key] = v
		}
	}
	return out
}

func evalAddValue(e *entry.Entry, raw string) (any, bool, error) {
	if !strings.Contains(raw, "EXPR(") {
		return raw, true, nil
	}
	if strings.HasPrefix(raw, "EXPR(") && strings.HasSuffix(raw, ")") && strings.Count(raw, "EXPR(") == 1 {
		inner := strings.TrimSuffix(strings.TrimPrefix(raw, "EXPR("), ")")
		prog, hasBody, err := stanzaexpr.ExprCompile(inner)
		if err != nil {
			return nil, false, err
		}
		var result any
		err = stanzaexpr.RunWithExprEnv(e, hasBody, nil, func(env map[string]any) error {
			out, err := vm.Run(prog, env)
			if err != nil {
				return err
			}
			result = out
			return nil
		})
		if err != nil {
			return nil, false, err
		}
		return result, true, nil
	}

	es, err := stanzahelper.ExprStringConfig(raw).Build()
	if err != nil {
		return nil, false, err
	}
	var rendered string
	err = stanzaexpr.RunWithExprEnv(e, false, nil, func(env map[string]any) error {
		s, err := es.Render(env)
		if err != nil {
			return err
		}
		rendered = s
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return rendered, true, nil
}

func plogToEntries(pl plog.Logs) []*entry.Entry {
	var out []*entry.Entry
	rls := pl.ResourceLogs()
	for i := 0; i < rls.Len(); i++ {
		rl := rls.At(i)
		resMap := rl.Resource().Attributes().AsRaw()
		sls := rl.ScopeLogs()
		for j := 0; j < sls.Len(); j++ {
			sl := sls.At(j)
			lrs := sl.LogRecords()
			for k := 0; k < lrs.Len(); k++ {
				lr := lrs.At(k)
				e := entry.New()
				if ts := lr.Timestamp(); ts != 0 {
					e.Timestamp = ts.AsTime()
				} else {
					e.Timestamp = time.Time{}
				}
				if ots := lr.ObservedTimestamp(); ots != 0 {
					e.ObservedTimestamp = ots.AsTime()
				}
				e.Severity = entry.Severity(lr.SeverityNumber())
				e.SeverityText = lr.SeverityText()
				if lr.Body().Type() != pcommon.ValueTypeEmpty {
					e.Body = lr.Body().AsRaw()
				} else {
					e.Body = ""
				}
				if tid := lr.TraceID(); !tid.IsEmpty() {
					b := tid
					e.TraceID = b[:]
				}
				if sid := lr.SpanID(); !sid.IsEmpty() {
					b := sid
					e.SpanID = b[:]
				}
				if f := lr.Flags(); f != 0 {
					e.TraceFlags = []byte{byte(f)}
				}
				e.Attributes = lr.Attributes().AsRaw()
				if e.Attributes == nil {
					e.Attributes = map[string]any{}
				}
				e.Resource = make(map[string]any, len(resMap))
				for rk, rv := range resMap {
					e.Resource[rk] = rv
				}
				out = append(out, e)
			}
		}
	}
	return out
}

func entriesToPlogs(entries []*entry.Entry) plog.Logs {
	pl := plog.NewLogs()
	for _, e := range entries {
		rl := pl.ResourceLogs().AppendEmpty()
		if len(e.Resource) > 0 {
			_ = rl.Resource().Attributes().FromRaw(e.Resource)
		}
		sl := rl.ScopeLogs().AppendEmpty()
		if e.ScopeName != "" {
			sl.Scope().SetName(e.ScopeName)
		}
		lr := sl.LogRecords().AppendEmpty()
		if !e.Timestamp.IsZero() {
			lr.SetTimestamp(pcommon.NewTimestampFromTime(e.Timestamp))
		}
		if !e.ObservedTimestamp.IsZero() {
			lr.SetObservedTimestamp(pcommon.NewTimestampFromTime(e.ObservedTimestamp))
		}
		lr.SetSeverityNumber(plog.SeverityNumber(e.Severity))
		lr.SetSeverityText(e.SeverityText)
		if e.Body != nil {
			_ = lr.Body().FromRaw(e.Body)
		}
		if len(e.Attributes) > 0 {
			_ = lr.Attributes().FromRaw(e.Attributes)
		}
		if len(e.TraceID) == 16 {
			var tid [16]byte
			copy(tid[:], e.TraceID)
			lr.SetTraceID(tid)
		}
		if len(e.SpanID) == 8 {
			var sid [8]byte
			copy(sid[:], e.SpanID)
			lr.SetSpanID(sid)
		}
		if len(e.TraceFlags) > 0 {
			lr.SetFlags(plog.LogRecordFlags(e.TraceFlags[0]))
		}
	}
	return pl
}

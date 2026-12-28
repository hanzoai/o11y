// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
// SPDX-License-Identifier: BSD-3-Clause

package datastoretelemetrystore

import (
	std_driver "database/sql/driver"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	datastore "github.com/hanzo-ds/go"
	"github.com/hanzo-ds/go/lib/column"
	"github.com/hanzo-ds/go/lib/driver"
)

var (
	zapBindNumericRe = regexp.MustCompile(`\$[0-9]+`)
	zapBindNamedRe   = regexp.MustCompile(`@[a-zA-Z0-9_]+`)
	zapCodeRe        = regexp.MustCompile(`Code:\s*(\d+)\.\s*(?:DB::Exception:\s*)?(.*)`)
)

// bindZAPSQL binds positional (?), numeric ($1), or named (@name / datastore.Named /
// datastore.DateNamed) query arguments matching github.com/hanzo-ds/go semantics.
func bindZAPSQL(tz *time.Location, query string, args ...any) (string, error) {
	if len(args) == 0 {
		return query, nil
	}
	if tz == nil {
		tz = time.UTC
	}

	haveNamed := false
	haveAnon := false
	for _, a := range args {
		switch a.(type) {
		case driver.NamedValue, driver.NamedDateValue:
			haveNamed = true
		default:
			haveAnon = true
		}
		if haveNamed && haveAnon {
			return "", errors.New("datastore zap: cannot mix named and positional SQL arguments")
		}
	}
	if haveNamed {
		return bindZAPNamed(tz, query, args...)
	}

	hasNumeric := hasPlaceholderOutsideLiterals(query, '$')
	hasPositional := hasPlaceholderOutsideLiterals(query, '?')
	if hasNumeric && hasPositional {
		return "", errors.New("datastore zap: cannot mix numeric ($1) and positional (?) SQL arguments")
	}
	if hasNumeric {
		return bindZAPNumeric(tz, query, args...)
	}
	return bindZAPPositional(tz, query, args...)
}

func hasPlaceholderOutsideLiterals(query string, target byte) bool {
	inSingle := false
	inBacktick := false
	for i := 0; i < len(query); i++ {
		ch := query[i]
		if inSingle {
			if ch == '\\' && i+1 < len(query) {
				i++
			} else if ch == '\'' {
				inSingle = false
			}
			continue
		}
		if inBacktick {
			if ch == '`' {
				inBacktick = false
			}
			continue
		}
		switch ch {
		case '\'':
			inSingle = true
		case '`':
			inBacktick = true
		case target:
			if target == '?' && i > 0 && query[i-1] == '\\' {
				continue
			}
			if target == '$' {
				if i+1 < len(query) && query[i+1] >= '0' && query[i+1] <= '9' {
					return true
				}
				continue
			}
			return true
		}
	}
	return false
}

func bindZAPPositional(tz *time.Location, query string, args ...any) (string, error) {
	var b strings.Builder
	b.Grow(len(query) + len(args)*16)
	argIdx := 0
	inSingle := false
	inBacktick := false
	for i := 0; i < len(query); i++ {
		ch := query[i]
		if inSingle {
			b.WriteByte(ch)
			if ch == '\\' && i+1 < len(query) {
				i++
				b.WriteByte(query[i])
			} else if ch == '\'' {
				inSingle = false
			}
			continue
		}
		if inBacktick {
			b.WriteByte(ch)
			if ch == '`' {
				inBacktick = false
			}
			continue
		}
		switch ch {
		case '\'':
			inSingle = true
			b.WriteByte(ch)
		case '`':
			inBacktick = true
			b.WriteByte(ch)
		case '\\':
			if i+1 < len(query) && query[i+1] == '?' {
				b.WriteByte('?')
				i++
				continue
			}
			b.WriteByte(ch)
		case '?':
			if argIdx >= len(args) {
				return "", fmt.Errorf("datastore zap: missing argument for placeholder #%d", argIdx+1)
			}
			lit, err := formatZAPArg(tz, datastore.Seconds, args[argIdx])
			if err != nil {
				return "", err
			}
			b.WriteString(lit)
			argIdx++
		default:
			b.WriteByte(ch)
		}
	}
	return b.String(), nil
}

func bindZAPNumeric(tz *time.Location, query string, args ...any) (string, error) {
	params := make(map[string]string, len(args))
	for i, v := range args {
		lit, err := formatZAPArg(tz, datastore.Seconds, v)
		if err != nil {
			return "", err
		}
		params[fmt.Sprintf("$%d", i+1)] = lit
	}
	return replaceOutsideLiterals(query, zapBindNumericRe, params)
}

func bindZAPNamed(tz *time.Location, query string, args ...any) (string, error) {
	params := make(map[string]string, len(args))
	for _, a := range args {
		switch v := a.(type) {
		case driver.NamedValue:
			lit, err := formatZAPArg(tz, datastore.Seconds, v.Value)
			if err != nil {
				return "", err
			}
			params["@"+v.Name] = lit
		case driver.NamedDateValue:
			lit, err := formatZAPArg(tz, datastore.TimeUnit(v.Scale), v.Value)
			if err != nil {
				return "", err
			}
			params["@"+v.Name] = lit
		}
	}
	return replaceOutsideLiterals(query, zapBindNamedRe, params)
}

func replaceOutsideLiterals(query string, re *regexp.Regexp, params map[string]string) (string, error) {
	var b strings.Builder
	b.Grow(len(query) + len(params)*16)
	inSingle := false
	inBacktick := false
	segStart := 0

	flush := func(end int) error {
		if end <= segStart {
			return nil
		}
		seg := query[segStart:end]
		var missing string
		replaced := re.ReplaceAllStringFunc(seg, func(tok string) string {
			val, ok := params[tok]
			if !ok {
				if missing == "" {
					missing = tok
				}
				return tok
			}
			return val
		})
		if missing != "" {
			return fmt.Errorf("datastore zap: missing argument for parameter %q", missing)
		}
		b.WriteString(replaced)
		return nil
	}

	for i := 0; i < len(query); i++ {
		ch := query[i]
		if inSingle {
			b.WriteByte(ch)
			if ch == '\\' && i+1 < len(query) {
				i++
				b.WriteByte(query[i])
			} else if ch == '\'' {
				inSingle = false
				segStart = i + 1
			}
			continue
		}
		if inBacktick {
			b.WriteByte(ch)
			if ch == '`' {
				inBacktick = false
				segStart = i + 1
			}
			continue
		}
		if ch == '\'' || ch == '`' {
			if err := flush(i); err != nil {
				return "", err
			}
			b.WriteByte(ch)
			if ch == '\'' {
				inSingle = true
			} else {
				inBacktick = true
			}
		}
	}
	if !inSingle && !inBacktick {
		if err := flush(len(query)); err != nil {
			return "", err
		}
	}
	return b.String(), nil
}

func quoteSQLString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('\'')
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			b.WriteString(`\\`)
		case '\'':
			b.WriteString(`\'`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case 0:
			b.WriteString(`\0`)
		default:
			b.WriteByte(s[i])
		}
	}
	b.WriteByte('\'')
	return b.String()
}

func formatZAPTime(tz *time.Location, scale datastore.TimeUnit, value time.Time) (string, error) {
	locVal := value.Location().String()
	switch locVal {
	case "Local", "":
		if value.Unix() == 0 {
			return "toDateTime(0)", nil
		}
		switch scale {
		case datastore.Seconds:
			return fmt.Sprintf("toDateTime('%d')", value.Unix()), nil
		case datastore.MilliSeconds:
			return fmt.Sprintf("toDateTime64('%d', 3)", value.UnixMilli()), nil
		case datastore.MicroSeconds:
			return fmt.Sprintf("toDateTime64('%d', 6)", value.UnixMicro()), nil
		case datastore.NanoSeconds:
			return fmt.Sprintf("toDateTime64('%d', 9)", value.UnixNano()), nil
		}
	case tz.String():
		if scale == datastore.Seconds {
			return value.Format("toDateTime('2006-01-02 15:04:05')"), nil
		}
		digits := int(scale * 3)
		return fmt.Sprintf("toDateTime64('%s', %d)", value.Format("2006-01-02 15:04:05."+strings.Repeat("0", digits)), digits), nil
	}
	if strings.ContainsAny(locVal, `\'`) {
		return "", fmt.Errorf("datastore zap: invalid timezone %q", locVal)
	}
	if scale == datastore.Seconds {
		return fmt.Sprintf("toDateTime('%s', '%s')", value.Format("2006-01-02 15:04:05"), locVal), nil
	}
	digits := int(scale * 3)
	return fmt.Sprintf("toDateTime64('%s', %d, '%s')", value.Format("2006-01-02 15:04:05."+strings.Repeat("0", digits)), digits, locVal), nil
}

func formatZAPArg(tz *time.Location, scale datastore.TimeUnit, v any) (string, error) {
	if valuer, ok := v.(std_driver.Valuer); ok {
		rv := reflect.ValueOf(valuer)
		if rv.Kind() != reflect.Ptr || !rv.IsNil() {
			val, err := valuer.Value()
			if err != nil {
				return "", err
			}
			v = val
		}
	}
	switch x := v.(type) {
	case nil:
		return "NULL", nil
	case string:
		return quoteSQLString(x), nil
	case []byte:
		return quoteSQLString(string(x)), nil
	case bool:
		if x {
			return "1", nil
		}
		return "0", nil
	case int:
		return strconv.Itoa(x), nil
	case int8:
		return strconv.FormatInt(int64(x), 10), nil
	case int16:
		return strconv.FormatInt(int64(x), 10), nil
	case int32:
		return strconv.FormatInt(int64(x), 10), nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case uint:
		return strconv.FormatUint(uint64(x), 10), nil
	case uint8:
		return strconv.FormatUint(uint64(x), 10), nil
	case uint16:
		return strconv.FormatUint(uint64(x), 10), nil
	case uint32:
		return strconv.FormatUint(uint64(x), 10), nil
	case uint64:
		return strconv.FormatUint(x, 10), nil
	case float32:
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return "0", nil
		}
		return strconv.FormatFloat(float64(x), 'g', -1, 32), nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return "0", nil
		}
		return strconv.FormatFloat(x, 'g', -1, 64), nil
	case time.Time:
		return formatZAPTime(tz, scale, x)
	case *time.Time:
		if x == nil {
			return "NULL", nil
		}
		return formatZAPTime(tz, scale, *x)
	case datastore.GroupSet:
		parts := make([]string, len(x.Value))
		for i, elem := range x.Value {
			s, err := formatZAPArg(tz, scale, elem)
			if err != nil {
				return "", err
			}
			parts[i] = s
		}
		return "(" + strings.Join(parts, ", ") + ")", nil
	case []datastore.GroupSet:
		parts := make([]string, len(x))
		for i, elem := range x {
			s, err := formatZAPArg(tz, scale, elem)
			if err != nil {
				return "", err
			}
			parts[i] = s
		}
		return strings.Join(parts, ", "), nil
	case datastore.ArraySet:
		parts := make([]string, len(x))
		for i, elem := range x {
			s, err := formatZAPArg(tz, scale, elem)
			if err != nil {
				return "", err
			}
			parts[i] = s
		}
		return "[" + strings.Join(parts, ", ") + "]", nil
	case fmt.Stringer:
		rv := reflect.ValueOf(x)
		if rv.Kind() == reflect.Ptr && rv.IsNil() {
			return "NULL", nil
		}
		return quoteSQLString(x.String()), nil
	case column.OrderedMap:
		var pairs []string
		for k := range x.Keys() {
			ks, err := formatZAPArg(tz, scale, k)
			if err != nil {
				return "", err
			}
			val, _ := x.Get(k)
			vs, err := formatZAPArg(tz, scale, val)
			if err != nil {
				return "", err
			}
			pairs = append(pairs, ks+", "+vs)
		}
		return "map(" + strings.Join(pairs, ", ") + ")", nil
	case column.IterableOrderedMap:
		var pairs []string
		it := x.Iterator()
		for it.Next() {
			ks, err := formatZAPArg(tz, scale, it.Key())
			if err != nil {
				return "", err
			}
			vs, err := formatZAPArg(tz, scale, it.Value())
			if err != nil {
				return "", err
			}
			pairs = append(pairs, ks+", "+vs)
		}
		return "map(" + strings.Join(pairs, ", ") + ")", nil
	}

	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.String:
		return quoteSQLString(rv.String()), nil
	case reflect.Slice, reflect.Array:
		parts := make([]string, rv.Len())
		for i := range rv.Len() {
			s, err := formatZAPArg(tz, scale, rv.Index(i).Interface())
			if err != nil {
				return "", err
			}
			parts[i] = s
		}
		return "[" + strings.Join(parts, ", ") + "]", nil
	case reflect.Map:
		keys := rv.MapKeys()
		pairs := make([]string, 0, len(keys))
		for _, k := range keys {
			ks, err := formatZAPArg(tz, scale, k.Interface())
			if err != nil {
				return "", err
			}
			vs, err := formatZAPArg(tz, scale, rv.MapIndex(k).Interface())
			if err != nil {
				return "", err
			}
			pairs = append(pairs, ks+", "+vs)
		}
		return "map(" + strings.Join(pairs, ", ") + ")", nil
	case reflect.Ptr:
		if rv.IsNil() {
			return "NULL", nil
		}
		return formatZAPArg(tz, scale, rv.Elem().Interface())
	}
	return fmt.Sprint(v), nil
}

// parseInsertInto extracts database, table, and optional column names from
// INSERT INTO [db.]table [(col1, col2, ...)] [VALUES ... | FORMAT ...].
func parseInsertInto(query, defaultDB string) (db, table string, cols []string, err error) {
	q := strings.TrimSpace(query)
	upper := strings.ToUpper(q)
	idx := strings.Index(upper, "INSERT INTO")
	if idx < 0 {
		return "", "", nil, fmt.Errorf("datastore zap PrepareBatch: expected INSERT INTO, got %q", query)
	}
	rest := strings.TrimSpace(q[idx+len("INSERT INTO"):])
	if rest == "" {
		return "", "", nil, fmt.Errorf("datastore zap PrepareBatch: missing table in %q", query)
	}

	// Read [db.]table token (supporting optional backticks).
	tableToken, after := readQualifiedIdent(rest)
	if tableToken == "" {
		return "", "", nil, fmt.Errorf("datastore zap PrepareBatch: missing table name in %q", query)
	}
	db, table = splitTableRef(tableToken, defaultDB)

	after = strings.TrimSpace(after)
	if strings.HasPrefix(after, "(") {
		closeIdx := strings.IndexByte(after, ')')
		if closeIdx <= 0 {
			return "", "", nil, fmt.Errorf("datastore zap PrepareBatch: unclosed column list in %q", query)
		}
		for _, part := range strings.Split(after[1:closeIdx], ",") {
			col := strings.Trim(strings.TrimSpace(part), "`\" ")
			if col != "" {
				cols = append(cols, col)
			}
		}
		if len(cols) == 0 {
			return "", "", nil, fmt.Errorf("datastore zap PrepareBatch: empty column list in %q", query)
		}
	}
	return db, table, cols, nil
}

func readQualifiedIdent(s string) (ident, rest string) {
	var b strings.Builder
	inTick := false
	i := 0
	for i < len(s) {
		ch := s[i]
		if inTick {
			b.WriteByte(ch)
			if ch == '`' {
				inTick = false
			}
			i++
			continue
		}
		if ch == '`' {
			inTick = true
			b.WriteByte(ch)
			i++
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '(' {
			break
		}
		b.WriteByte(ch)
		i++
	}
	return b.String(), s[i:]
}

func splitTableRef(ref, defaultDB string) (db, table string) {
	// Split on '.' outside backticks.
	inTick := false
	for i := 0; i < len(ref); i++ {
		switch ref[i] {
		case '`':
			inTick = !inTick
		case '.':
			if !inTick {
				db = strings.Trim(ref[:i], "`\" ")
				table = strings.Trim(ref[i+1:], "`\" ")
				return db, table
			}
		}
	}
	return strings.Trim(defaultDB, "`\" "), strings.Trim(ref, "`\" ")
}

func formatQualifiedTable(db, table string) string {
	if db != "" {
		return "`" + db + "`.`" + table + "`"
	}
	return "`" + table + "`"
}

// parseDatastoreException converts ClickHouse "Code: <N>. DB::Exception: <msg>"
// strings returned over ZAP into *datastore.Exception so castError preserves
// all typed o11y error codes (ErrCodeSyntaxError, ErrCodeUnknownTable, etc.).
func parseDatastoreException(reason string) error {
	if m := zapCodeRe.FindStringSubmatch(reason); len(m) == 3 {
		if code, err := strconv.ParseInt(m[1], 10, 32); err == nil {
			return &datastore.Exception{
				Code:    int32(code),
				Message: strings.TrimSpace(m[2]),
			}
		}
	}
	return fmt.Errorf("datastore zap: %s", reason)
}

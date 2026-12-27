package querybuildertypesv5

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/swaggest/jsonschema-go"
	"hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/types/telemetrystoretypes"
	"hanzo.ai/o11y/pkg/types/telemetrytypes"
	"hanzo.ai/o11y/pkg/valuer"
)

type QBEvent struct {
	Version         string `json:"version"`
	LogsUsed        bool   `json:"logs_used,omitempty"`
	MetricsUsed     bool   `json:"metrics_used,omitempty"`
	TracesUsed      bool   `json:"traces_used,omitempty"`
	Source          string `json:"source,omitempty"`
	FilterApplied   bool   `json:"filter_applied,omitempty"`
	GroupByApplied  bool   `json:"group_by_applied,omitempty"`
	QueryType       string `json:"query_type,omitempty"`
	PanelType       string `json:"panel_type,omitempty"`
	NumberOfQueries int    `json:"number_of_queries,omitempty"`
	HasData         bool   `json:"-"`
}

type QueryWarnData struct {
	Message  string                    `json:"message"`
	Url      string                    `json:"url,omitempty"`
	Warnings []QueryWarnDataAdditional `json:"warnings,omitempty"`
}

type QueryWarnDataAdditional struct {
	Message string `json:"message"`
}

type QueryData struct {
	Results []any `json:"results"`
}

var _ jsonschema.OneOfExposer = QueryData{}

// JSONSchemaOneOf documents the polymorphic result types in QueryData.Results.
func (QueryData) JSONSchemaOneOf() []any {
	return []any{
		TimeSeriesData{},
		ScalarData{},
		RawData{},
	}
}

type QueryRangeResponse struct {
	Type RequestType `json:"type"`
	Data QueryData   `json:"data"`
	Meta ExecStats   `json:"meta"`

	Warning *QueryWarnData `json:"warning,omitempty"`

	QBEvent *QBEvent `json:"-"`
}

// QueryRangePreviewResponse is the dry-run output: one QueryPreview per query,
// keyed by the request's query names.
type QueryRangePreviewResponse struct {
	CompositeQuery map[string]QueryPreview `json:"compositeQuery" required:"true" nullable:"true"`
}

// QueryRangePreviewOptions carries per-call options for the dry-run endpoint.
type QueryRangePreviewOptions struct {
	Verbose bool
}

// QueryRangePreviewParams are the query-string parameters of the dry-run endpoint.
type QueryRangePreviewParams struct {
	Verbose string `query:"verbose"`
}

// PrepareJSONSchema adds description to the QueryRangePreviewResponse schema.
func (q *QueryRangePreviewResponse) PrepareJSONSchema(schema *jsonschema.Schema) error {
	schema.WithDescription("Response from the v5 query range preview (dry-run) endpoint. For each query in the composite query, returns the underlying Datastore statement(s) it renders to without executing them (one per PromQL metric selector; exactly one for builder/Datastore/trace-operator queries), with the optional EXPLAIN ESTIMATE and granule analysis attached per statement when requested.")
	return nil
}

// QueryPreview is the dry-run result for a single query.
type QueryPreview struct {
	Valid      bool               `json:"valid" required:"true" nullable:"false"`
	Error      error              `json:"error" required:"true"`
	Warnings   []string           `json:"warnings" required:"true" nullable:"false"`
	Statements []PreviewStatement `json:"statements" required:"true" nullable:"false"`
}

// PreviewStatement is one rendered Datastore statement with its args and, when
// requested, its EXPLAIN ESTIMATE and granule breakdown. The query/args JSON
// keys follow the OpenTelemetry db.statement.* convention.
type PreviewStatement struct {
	Query    string                              `json:"db.statement.query" required:"true" nullable:"false"`
	Args     []any                               `json:"db.statement.args" required:"true" nullable:"false"`
	Estimate []telemetrystoretypes.EstimateEntry `json:"estimate" required:"true" nullable:"false"`
	Granules *telemetrystoretypes.Granules       `json:"granules" required:"true" nullable:"true"`
}

// MarshalJSON renders Error in its structured form (code/message/suggestions)
// rather than the empty object a bare error produces. The nullable:"false"
// arrays are non-nil from the producer, so they marshal as [] rather than null.
func (p QueryPreview) MarshalJSON() ([]byte, error) {
	type alias QueryPreview
	out := struct {
		alias
		Error *errors.JSON `json:"error"`
	}{alias: alias(p)}
	out.alias.Error = nil
	// Derive the verdict so the two can't desync.
	out.Valid = p.Error == nil
	if p.Error != nil {
		out.Error = errors.AsJSON(p.Error)
	}
	return json.Marshal(out)
}

var _ jsonschema.Preparer = &QueryRangeResponse{}

// PrepareJSONSchema adds description to the QueryRangeResponse schema.
func (q *QueryRangeResponse) PrepareJSONSchema(schema *jsonschema.Schema) error {
	schema.WithDescription("Response from the v5 query range endpoint. The data.results array contains typed results depending on the requestType: TimeSeriesData for time_series, ScalarData for scalar, or RawData for raw requests.")
	return nil
}

type TimeSeriesData struct {
	QueryName    string               `json:"queryName"`
	Aggregations []*AggregationBucket `json:"aggregations"`
}

type AggregationBucket struct {
	Index int    `json:"index"` // or string Alias
	Alias string `json:"alias"`
	Meta  struct {
		Unit string `json:"unit,omitempty"`
	} `json:"meta,omitempty"`
	Series []*TimeSeries `json:"series"` // no extra nesting

	PredictedSeries  []*TimeSeries `json:"predictedSeries,omitempty"`
	UpperBoundSeries []*TimeSeries `json:"upperBoundSeries,omitempty"`
	LowerBoundSeries []*TimeSeries `json:"lowerBoundSeries,omitempty"`
	AnomalyScores    []*TimeSeries `json:"anomalyScores,omitempty"`
}

type TimeSeries struct {
	Labels []*Label           `json:"labels,omitempty"`
	Values []*TimeSeriesValue `json:"values"`
}

// EvaluableValues returns only the values where Partial is false and value is not NaN or +/- Inf.
// TODO(srikanthccv): should we skip them in the consume.go?
func (ts *TimeSeries) EvaluableValues() []*TimeSeriesValue {
	if ts == nil {
		return nil
	}
	result := make([]*TimeSeriesValue, 0, len(ts.Values))
	for _, v := range ts.Values {
		if !v.Partial && !math.IsNaN(v.Value) && !math.IsInf(v.Value, 0) {
			result = append(result, v)
		}
	}
	return result
}

type Label struct {
	Key   telemetrytypes.TelemetryFieldKey `json:"key"`
	Value any                              `json:"value"`
}

var _ jsonschema.Preparer = Label{}

// PrepareJSONSchema types `value` as a string/number/bool scalar instead of an
// untyped {}. The Go field stays `any`; this only shapes the generated schema.
func (Label) PrepareJSONSchema(s *jsonschema.Schema) error {
	if _, ok := s.Properties["value"]; !ok {
		return nil
	}

	value := jsonschema.Schema{}
	value.OneOf = []jsonschema.SchemaOrBool{
		jsonschema.String.ToSchemaOrBool(),
		jsonschema.Number.ToSchemaOrBool(),
		jsonschema.Boolean.ToSchemaOrBool(),
	}
	s.Properties["value"] = value.ToSchemaOrBool()

	return nil
}

type labelIdx struct {
	name string
	idx  int
}

func formatLabelValue(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case int:
		return strconv.Itoa(s)
	case int64:
		return strconv.FormatInt(s, 10)
	case uint64:
		return strconv.FormatUint(s, 10)
	case float64:
		return strconv.FormatFloat(s, 'g', -1, 64)
	case bool:
		return strconv.FormatBool(s)
	default:
		return fmt.Sprintf("%v", v)
	}
}

func GetUniqueSeriesKey(labels []*Label) string {
	n := len(labels)
	if n == 0 {
		return ""
	}
	if n == 1 {
		val := formatLabelValue(labels[0].Value)
		var key strings.Builder
		key.Grow(len(labels[0].Key.Name) + len(val) + 2)
		key.WriteString(labels[0].Key.Name)
		key.WriteByte('=')
		key.WriteString(val)
		key.WriteByte(',')
		return key.String()
	}

	var stack [16]labelIdx
	var items []labelIdx
	if n <= len(stack) {
		items = stack[:0]
	} else {
		items = make([]labelIdx, 0, n)
	}

	sorted := true
	for i, label := range labels {
		name := label.Key.Name
		if i > 0 && name < labels[i-1].Key.Name {
			sorted = false
		}
		items = append(items, labelIdx{name: name, idx: i})
	}

	if !sorted {
		// Sort by name (and original index so duplicate keys keep the last value,
		// matching map overwrite semantics).
		if n <= 20 {
			for i := 1; i < n; i++ {
				cur := items[i]
				j := i - 1
				for j >= 0 && (items[j].name > cur.name || (items[j].name == cur.name && items[j].idx > cur.idx)) {
					items[j+1] = items[j]
					j--
				}
				items[j+1] = cur
			}
		} else {
			slices.SortFunc(items, func(a, b labelIdx) int {
				if a.name < b.name {
					return -1
				}
				if a.name > b.name {
					return 1
				}
				if a.idx < b.idx {
					return -1
				}
				if a.idx > b.idx {
					return 1
				}
				return 0
			})
		}
	}

	estimatedSize := 0
	for i := 0; i < n; i++ {
		if i+1 < n && items[i].name == items[i+1].name {
			continue
		}
		estimatedSize += len(items[i].name) + 2
		if s, ok := labels[items[i].idx].Value.(string); ok {
			estimatedSize += len(s)
		} else {
			estimatedSize += 8
		}
	}

	var key strings.Builder
	key.Grow(estimatedSize)
	for i := 0; i < n; i++ {
		if i+1 < n && items[i].name == items[i+1].name {
			continue
		}
		key.WriteString(items[i].name)
		key.WriteByte('=')
		key.WriteString(formatLabelValue(labels[items[i].idx].Value))
		key.WriteByte(',')
	}

	return key.String()
}

type TimeSeriesValue struct {
	Timestamp int64   `json:"timestamp"`
	Value     float64 `json:"value"`

	// true if the value is "partial", i.e doesn't cover the complete interval.
	// for instance, if the query start time is 3:14:15 PM, and the step is 1 minute,
	// the ts is rounded to 3:14 but the value only covers 3:14:15 PM to 3:15:00 PM
	// this partial result cannot be cached and should be ignored.
	// on the client side, these partial values are rendered differently.
	Partial bool `json:"partial,omitempty"`

	// for the heatmap type chart
	Values []float64 `json:"values,omitempty"`
	Bucket *Bucket   `json:"bucket,omitempty"`
}

type Bucket struct {
	Step float64 `json:"step"`
}

type ColumnType struct {
	valuer.String
}

var (
	// for the group by part of the query.
	ColumnTypeGroup = ColumnType{valuer.NewString("group")}
	// for the aggregation part of the query.
	ColumnTypeAggregation = ColumnType{valuer.NewString("aggregation")}
)

// Enum returns the acceptable values for ColumnType.
func (ColumnType) Enum() []any {
	return []any{
		ColumnTypeGroup,
		ColumnTypeAggregation,
	}
}

type ColumnDescriptor struct {
	telemetrytypes.TelemetryFieldKey
	QueryName        string `json:"queryName"`
	AggregationIndex int64  `json:"aggregationIndex"`
	Meta             struct {
		Unit string `json:"unit,omitempty"`
	} `json:"meta,omitempty"`
	Type ColumnType `json:"columnType"`
}

type ScalarData struct {
	QueryName string              `json:"queryName"`
	Columns   []*ColumnDescriptor `json:"columns"`
	Data      [][]any             `json:"data"`
}

type RawData struct {
	QueryName  string    `json:"queryName"`
	NextCursor string    `json:"nextCursor"`
	Rows       []*RawRow `json:"rows"`
}

type RawRow struct {
	Timestamp time.Time      `json:"timestamp"`
	Data      map[string]any `json:"data"`
}

type RawStream struct {
	Name  string
	Logs  chan *RawRow
	Done  chan *bool
	Error chan error
}

func roundToNonZeroDecimals(val float64, n int) float64 {
	if val == 0 || math.IsNaN(val) || math.IsInf(val, 0) {
		return val
	}

	absVal := math.Abs(val)

	// For numbers >= 1, we want to round to n decimal places total
	if absVal >= 1 {
		// Exact integers (within safe float64 range) need no rounding.
		if val == math.Trunc(val) {
			return val
		}
		var multiplier float64
		if n == 3 {
			multiplier = 1000
		} else {
			multiplier = math.Pow(10, float64(n))
		}
		return math.Round(val*multiplier) / multiplier
	}

	// For numbers < 1, count n significant figures after first non-zero digit
	order := math.Floor(math.Log10(absVal))
	scale := math.Pow(10, -order+float64(n)-1)
	return math.Round(val*scale) / scale
}

func appendJSONFloat64(b []byte, f float64) []byte {
	abs := math.Abs(f)
	fmtByte := byte('f')
	if abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		fmtByte = 'e'
	}
	b = strconv.AppendFloat(b, f, fmtByte, -1, 64)
	if fmtByte == 'e' {
		n := len(b)
		if n >= 4 && b[n-4] == 'e' && (b[n-3] == '-' || b[n-3] == '+') && b[n-2] == '0' {
			b[n-2] = b[n-1]
			b = b[:n-1]
		}
	}
	return b
}

func appendSanitizedFloat64(b []byte, f float64) []byte {
	if math.IsNaN(f) {
		return append(b, `"NaN"`...)
	}
	if math.IsInf(f, 1) {
		return append(b, `"Inf"`...)
	}
	if math.IsInf(f, -1) {
		return append(b, `"-Inf"`...)
	}
	return appendJSONFloat64(b, roundToNonZeroDecimals(f, 3))
}

func sanitizeValue(v any) any {
	if v == nil {
		return nil
	}

	if f, ok := v.(float64); ok {
		if math.IsNaN(f) {
			return "NaN"
		} else if math.IsInf(f, 1) {
			return "Inf"
		} else if math.IsInf(f, -1) {
			return "-Inf"
		}
		return roundToNonZeroDecimals(f, 3)
	}

	if f, ok := v.(float32); ok {
		f64 := float64(f)
		if math.IsNaN(f64) {
			return "NaN"
		} else if math.IsInf(f64, 1) {
			return "Inf"
		} else if math.IsInf(f64, -1) {
			return "-Inf"
		}
		return float32(roundToNonZeroDecimals(f64, 3)) // ADD ROUNDING HERE
	}

	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice:
		result := make([]any, rv.Len())
		for i := 0; i < rv.Len(); i++ {
			result[i] = sanitizeValue(rv.Index(i).Interface())
		}
		return result
	case reflect.Map:
		result := make(map[string]any)
		for _, key := range rv.MapKeys() {
			keyStr := key.String()
			result[keyStr] = sanitizeValue(rv.MapIndex(key).Interface())
		}
		return result
	case reflect.Ptr:
		if rv.IsNil() {
			return nil
		}
		return sanitizeValue(rv.Elem().Interface())
	case reflect.Struct:
		return v
	default:
		return v
	}
}

func (q QueryRangeResponse) MarshalJSON() ([]byte, error) {
	type Alias QueryRangeResponse
	return json.Marshal(&struct {
		*Alias
		Data any `json:"data"`
	}{
		Alias: (*Alias)(&q),
		Data:  sanitizeValue(q.Data),
	})
}

func (s ScalarData) MarshalJSON() ([]byte, error) {
	type Alias ScalarData
	sanitizedData := make([][]any, len(s.Data))
	for i, row := range s.Data {
		sanitizedData[i] = make([]any, len(row))
		for j, val := range row {
			sanitizedData[i][j] = sanitizeValue(val)
		}
	}

	return json.Marshal(&struct {
		*Alias
		Data [][]any `json:"data"`
	}{
		Alias: (*Alias)(&s),
		Data:  sanitizedData,
	})
}

func (r RawRow) MarshalJSON() ([]byte, error) {
	type Alias RawRow
	sanitizedData := make(map[string]any)
	for k, v := range r.Data {
		sanitizedData[k] = sanitizeValue(v)
	}

	var timestamp *time.Time
	if !r.Timestamp.IsZero() {
		timestamp = &r.Timestamp
	}

	return json.Marshal(&struct {
		*Alias
		Data      map[string]any `json:"data"`
		Timestamp *time.Time     `json:"timestamp,omitempty"`
	}{
		Alias:     (*Alias)(&r),
		Data:      sanitizedData,
		Timestamp: timestamp,
	})
}

func (t TimeSeriesValue) MarshalJSON() ([]byte, error) {
	est := 48
	if len(t.Values) > 0 {
		est += len(t.Values)*12 + 16
	}
	if t.Bucket != nil {
		est += 32
	}
	b := make([]byte, 0, est)
	b = append(b, `{"timestamp":`...)
	b = strconv.AppendInt(b, t.Timestamp, 10)
	b = append(b, `,"value":`...)
	b = appendSanitizedFloat64(b, t.Value)
	if t.Partial {
		b = append(b, `,"partial":true`...)
	}
	if len(t.Values) > 0 {
		b = append(b, `,"values":[`...)
		for i, v := range t.Values {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendSanitizedFloat64(b, v)
		}
		b = append(b, ']')
	}
	if t.Bucket != nil {
		b = append(b, `,"bucket":{"step":`...)
		b = appendJSONFloat64(b, t.Bucket.Step)
		b = append(b, '}')
	}
	b = append(b, '}')
	return b, nil
}

func (r RawData) MarshalJSON() ([]byte, error) {
	type Alias RawData
	return json.Marshal((*Alias)(&r))
}

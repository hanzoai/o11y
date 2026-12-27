package querybuildertypesv5

import (
	"bytes"
	"cmp"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hanzoai/govaluate"
	"hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/http/binding"
)

type QueryBuilderFormula struct {
	// name of the formula
	Name string `json:"name"`
	// expression to apply to the query
	Expression string `json:"expression"`

	Disabled bool `json:"disabled,omitempty"`

	// order by keys and directions
	Order []OrderBy `json:"order,omitempty"`

	// limit the maximum number of rows to return
	Limit int `json:"limit,omitempty"`

	// having clause to apply to the formula result
	Having *Having `json:"having,omitempty"`

	// functions to apply to the formula result
	Functions []Function `json:"functions,omitempty"`

	Legend string `json:"legend,omitempty"`
}

// Copy creates a deep copy of the QueryBuilderFormula.
func (f QueryBuilderFormula) Copy() QueryBuilderFormula {
	c := f

	if f.Order != nil {
		c.Order = make([]OrderBy, len(f.Order))
		for i, o := range f.Order {
			c.Order[i] = o.Copy()
		}
	}

	if f.Functions != nil {
		c.Functions = make([]Function, len(f.Functions))
		for i, fn := range f.Functions {
			c.Functions[i] = fn.Copy()
		}
	}

	if f.Having != nil {
		c.Having = f.Having.Copy()
	}

	return c
}

// UnmarshalJSON implements custom JSON unmarshaling to disallow unknown fields.
func (f *QueryBuilderFormula) UnmarshalJSON(data []byte) error {
	type Alias QueryBuilderFormula
	var temp Alias
	if err := binding.JSON.BindBody(bytes.NewReader(data), &temp, binding.WithDisallowUnknownFields(true), binding.WithUnknownFieldContext("formula spec")); err != nil {
		return err
	}
	*f = QueryBuilderFormula(temp)
	return nil
}

// Validate checks if the QueryBuilderFormula fields are valid.
func (f QueryBuilderFormula) Validate() error {
	// Validate name is not blank
	if strings.TrimSpace(f.Name) == "" {
		return errors.NewInvalidInputf(
			errors.CodeInvalidInput,
			"formula name cannot be blank",
		)
	}

	// Validate expression is not blank
	if strings.TrimSpace(f.Expression) == "" {
		return errors.NewInvalidInputf(
			errors.CodeInvalidInput,
			"formula expression cannot be blank",
		)
	}

	// Validate expression is parseable
	if _, err := govaluate.NewEvaluableExpressionWithFunctions(f.Expression, defaultEvalFuncs); err != nil {
		return errors.NewInvalidInputf(
			errors.CodeInvalidInput,
			"failed to parse expression for formula query %q: %s",
			f.Name,
			err.Error(),
		)
	}

	// Validate functions if present
	for i, fn := range f.Functions {
		if err := fn.Validate(); err != nil {
			fnId := fmt.Sprintf("function #%d", i+1)
			if f.Name != "" {
				fnId = fmt.Sprintf("function #%d in formula '%s'", i+1, f.Name)
			}
			return errors.NewInvalidInputf(
				errors.CodeInvalidInput,
				"invalid %s: %s",
				fnId,
				err.Error(),
			)
		}
	}

	return nil
}

// small container to store the query name and index or alias reference
// for a variable in the formula expression
// read below for more details on aggregation references.
type aggregationRef struct {
	QueryName string
	Index     *int    // Index-based reference (e.g., A.0)
	Alias     *string // Alias-based reference (e.g., A.my_alias)
}

type seriesEntry struct {
	series     *TimeSeries
	values     []*TimeSeriesValue // strictly ascending unique timestamps
	key        string             // canonical label key from GetUniqueSeriesKey
	labelCount int
	order      int
}

type varSeriesIndex struct {
	entries     []*seriesEntry
	exact       map[string]*seriesEntry
	minLen      int
	maxLen      int
	uniformKeys bool
	commonKeys  []string // sorted unique label key names when uniformKeys is true
}

// seriesLookup provides lookup for series data.
type seriesLookup struct {
	varIndex   map[string]*varSeriesIndex
	allEntries []*seriesEntry
}

// FormulaEvaluator handles formula evaluation b/w time series from different aggregations
// Why do we evaluate the formula expression in query-service?
// In the initial iteration, we let the Datastore take care of the formula evaluation.
// Look at the query here https://github.com/hanzoai/o11y/blob/ad2d4ed56cf8457a0feee2b6947aed95c355c957/pkg/query-service/app/queryBuilder/query_builder_test.go#L459
// This was achieved using the INNER JOIN between the query results.
//
// What are the issues with this approach?
// The way Datastore handles the join evaluation is not the best suited for us in this scenario.
// It runs the right most side of the join before running anything else and progressively
// completes the join from right to left. This becomes inefficient for simple cases like apdex (A+B/2)/C.
// There is no need to wait for the right most side to complete before starting the evaluation for A and B.
// They could be run independently and results could be computed faster.
// To address this, we now evaluate the formula expression in query-service.
// The queries are run in parallel to fetch the results and then on the
// result series, we evaluate the formula expression.
// This also makes use of any application caching to avoid recomputing on same data.
type FormulaEvaluator struct {
	// expression to evaluate, prepared from the expression string with list of
	// supported functions https://github.com/hanzoai/govaluate?tab=readme-ov-file#what-operators-and-types-does-this-support
	expression *govaluate.EvaluableExpression
	// list of variables in the expression
	// For example, in sqrt(A*A + B*B), variables are A and B
	variables []string
	// canDefaultZero is a map of variables that can be defaulted to zero
	// when a value is not present for a variable at a timestamp
	canDefaultZero      map[string]bool
	canDefaultZeroSlice []bool

	// aggRefs maps variable name to parsed aggregation reference.
	aggRefs map[string]aggregationRef

	// fastProg is a zero-allocation compiled float64 RPN evaluator for standard
	// arithmetic + math-function expressions; nil falls back to expression.Evaluate.
	fastProg *fastFormulaProg

	valuesPool sync.Pool
}

// NewFormulaEvaluator creates a formula evaluator.
func NewFormulaEvaluator(expressionStr string, canDefaultZero map[string]bool) (*FormulaEvaluator, error) {
	expression, err := govaluate.NewEvaluableExpressionWithFunctions(expressionStr, defaultEvalFuncs)
	if err != nil {
		return nil, errors.NewInvalidInputf(errors.CodeInvalidInput, "failed to parse expression")
	}

	// Normalize canDefaultZero keys to match variable casing from expression
	// and deduplicate repeated variables (govaluate.Vars returns one entry per occurrence).
	rawVars := expression.Vars()
	vars := make([]string, 0, len(rawVars))
	seenVar := make(map[string]struct{}, len(rawVars))
	for _, variable := range rawVars {
		if _, dup := seenVar[variable]; dup {
			continue
		}
		seenVar[variable] = struct{}{}
		vars = append(vars, variable)
	}
	normalizedCanDefaultZero := make(map[string]bool, len(vars))
	canDefaultZeroSlice := make([]bool, len(vars))
	for i, variable := range vars {
		// If exact match exists, use it
		if val, ok := canDefaultZero[variable]; ok {
			normalizedCanDefaultZero[variable] = val
			canDefaultZeroSlice[i] = val
			continue
		}
		// Otherwise try case-insensitive lookup
		for k, v := range canDefaultZero {
			if strings.EqualFold(k, variable) {
				normalizedCanDefaultZero[variable] = v
				canDefaultZeroSlice[i] = v
				break
			}
		}
	}

	evaluator := &FormulaEvaluator{
		expression:          expression,
		variables:           vars,
		canDefaultZero:      normalizedCanDefaultZero,
		canDefaultZeroSlice: canDefaultZeroSlice,
		aggRefs:             make(map[string]aggregationRef, len(vars)),
		fastProg:            compileFastFormula(expressionStr, vars),
	}

	// Parse aggregation references from variables
	for _, variable := range evaluator.variables {
		aggRef, err := parseAggregationReference(variable)
		if err != nil {
			return nil, err
		}
		evaluator.aggRefs[variable] = aggRef
	}

	evaluator.valuesPool.New = func() any {
		return make(map[string]any, len(evaluator.variables))
	}

	return evaluator, nil
}

// parseAggregationReference parses variable names like "A", "A.0", "A.my_alias"
// into a aggregationRef container for later use.
func parseAggregationReference(variable string) (aggregationRef, error) {
	parts := strings.Split(variable, ".")

	if len(parts) == 1 {
		// Simple query reference like "A" - defaults to first aggregation (index 0)
		defaultIndex := 0
		return aggregationRef{
			QueryName: parts[0],
			Index:     &defaultIndex,
		}, nil
	}

	if len(parts) == 2 {
		queryName := parts[0]
		reference := parts[1]

		// Try to parse as index
		if index, err := strconv.Atoi(reference); err == nil {
			return aggregationRef{
				QueryName: queryName,
				Index:     &index,
			}, nil
		}

		// Otherwise treat as alias
		return aggregationRef{
			QueryName: queryName,
			Alias:     &reference,
		}, nil
	}

	return aggregationRef{}, errors.NewInvalidInputf(errors.CodeInvalidInput, "invalid aggregation reference %q", variable)
}

// EvaluateFormula processes multiple time series with proper aggregation handling.
func (fe *FormulaEvaluator) EvaluateFormula(timeSeriesData map[string]*TimeSeriesData) ([]*TimeSeries, error) {
	// Build lookup structures for all referenced aggregations
	lookup := fe.buildSeriesLookup(timeSeriesData)

	// Find all unique label combinations across referenced series
	uniqueLabelSets := fe.findUniqueLabelSets(lookup)
	nSets := len(uniqueLabelSets)
	if nSets == 0 {
		return make([]*TimeSeries, 0), nil
	}

	// Small inputs run inline to avoid goroutine/channel setup overhead.
	if nSets < 64 {
		resultSeries := make([]*TimeSeries, 0, nSets)
		for _, labels := range uniqueLabelSets {
			if series := fe.evaluateForLabelSet(labels, lookup); series != nil && len(series.Values) > 0 {
				resultSeries = append(resultSeries, series)
			}
		}
		return resultSeries, nil
	}

	// Static chunk partitioning across 4 workers avoids per-item channel lock traffic.
	const numWorkers = 4
	results := make([]*TimeSeries, nSets)
	chunk := (nSets + numWorkers - 1) / numWorkers

	var wg sync.WaitGroup
	wg.Add(numWorkers)
	for w := 0; w < numWorkers; w++ {
		start := w * chunk
		end := start + chunk
		if end > nSets {
			end = nSets
		}
		go func(lo, hi int) {
			defer wg.Done()
			for i := lo; i < hi; i++ {
				series := fe.evaluateForLabelSet(uniqueLabelSets[i], lookup)
				if series != nil && len(series.Values) > 0 {
					results[i] = series
				}
			}
		}(start, end)
	}
	wg.Wait()

	resultSeries := make([]*TimeSeries, 0, nSets)
	for _, series := range results {
		if series != nil {
			resultSeries = append(resultSeries, series)
		}
	}
	return resultSeries, nil
}

// normalizeSeriesValues returns a slice with strictly ascending unique timestamps
// (last value wins on duplicate timestamp, matching map overwrite semantics).
// When the input is already strictly ascending, it is returned directly with zero allocations.
func normalizeSeriesValues(vals []*TimeSeriesValue) []*TimeSeriesValue {
	n := len(vals)
	if n <= 1 {
		return vals
	}
	strictlyAsc := true
	for i := 1; i < n; i++ {
		if vals[i].Timestamp <= vals[i-1].Timestamp {
			strictlyAsc = false
			break
		}
	}
	if strictlyAsc {
		return vals
	}

	cp := make([]*TimeSeriesValue, n)
	copy(cp, vals)
	slices.SortStableFunc(cp, func(a, b *TimeSeriesValue) int {
		return cmp.Compare(a.Timestamp, b.Timestamp)
	})
	// Keep the last value for each duplicate timestamp.
	out := cp[:0]
	for i := 0; i < n; i++ {
		if i+1 < n && cp[i].Timestamp == cp[i+1].Timestamp {
			continue
		}
		out = append(out, cp[i])
	}
	return out
}

func sortedUniqueLabelNames(labels []*Label) []string {
	n := len(labels)
	if n == 0 {
		return nil
	}
	names := make([]string, n)
	for i, l := range labels {
		names[i] = l.Key.Name
	}
	slices.Sort(names)
	// Dedup in place.
	w := 1
	for i := 1; i < n; i++ {
		if names[i] != names[w-1] {
			names[w] = names[i]
			w++
		}
	}
	return names[:w]
}

func labelsMatchKeyNames(labels []*Label, sortedNames []string) bool {
	if len(labels) < len(sortedNames) {
		return false
	}
	// Fast path when counts match (no duplicate keys in labels).
	if len(labels) == len(sortedNames) {
		for _, l := range labels {
			if _, ok := slices.BinarySearch(sortedNames, l.Key.Name); !ok {
				return false
			}
		}
		// Ensure all distinct when len > 1.
		if len(labels) <= 1 {
			return true
		}
		if len(labels) == 2 {
			return labels[0].Key.Name != labels[1].Key.Name
		}
		names := sortedUniqueLabelNames(labels)
		return len(names) == len(sortedNames)
	}
	names := sortedUniqueLabelNames(labels)
	return slices.Equal(names, sortedNames)
}

// buildSeriesLookup creates lookup structure for all referenced aggregations.
func (fe *FormulaEvaluator) buildSeriesLookup(timeSeriesData map[string]*TimeSeriesData) *seriesLookup {
	lookup := &seriesLookup{
		varIndex: make(map[string]*varSeriesIndex, len(fe.aggRefs)),
	}

	totalSeries := 0
	for variable, aggRef := range fe.aggRefs {
		data, exists := timeSeriesData[aggRef.QueryName]
		if !exists {
			for k, v := range timeSeriesData {
				if strings.EqualFold(k, aggRef.QueryName) {
					data = v
					exists = true
					break
				}
			}
		}
		if !exists || data == nil {
			continue
		}

		var targetBucket *AggregationBucket
		for _, bucket := range data.Aggregations {
			if aggRef.Index != nil && bucket.Index == *aggRef.Index {
				targetBucket = bucket
				break
			}
			if aggRef.Alias != nil && bucket.Alias == *aggRef.Alias {
				targetBucket = bucket
				break
			}
		}
		if targetBucket == nil {
			continue
		}

		n := len(targetBucket.Series)
		totalSeries += n
		vi := &varSeriesIndex{
			entries:     make([]*seriesEntry, 0, n),
			exact:       make(map[string]*seriesEntry, n),
			minLen:      math.MaxInt,
			maxLen:      -1,
			uniformKeys: true,
		}
		backing := make([]seriesEntry, n)

		for idx, series := range targetBucket.Series {
			key := GetUniqueSeriesKey(series.Labels)
			lCount := len(series.Labels)
			e := &backing[idx]
			e.series = series
			e.values = normalizeSeriesValues(series.Values)
			e.key = key
			e.labelCount = lCount
			e.order = idx

			vi.entries = append(vi.entries, e)
			if _, ok := vi.exact[key]; !ok {
				vi.exact[key] = e
			}
			if lCount < vi.minLen {
				vi.minLen = lCount
			}
			if lCount > vi.maxLen {
				vi.maxLen = lCount
			}
			if vi.uniformKeys {
				if idx == 0 {
					vi.commonKeys = sortedUniqueLabelNames(series.Labels)
				} else if !labelsMatchKeyNames(series.Labels, vi.commonKeys) {
					vi.uniformKeys = false
					vi.commonKeys = nil
				}
			}
		}
		if n == 0 {
			vi.minLen = 0
			vi.maxLen = 0
		}
		lookup.varIndex[variable] = vi
	}

	lookup.allEntries = make([]*seriesEntry, 0, totalSeries)
	for _, vi := range lookup.varIndex {
		lookup.allEntries = append(lookup.allEntries, vi.entries...)
	}
	return lookup
}

// findUniqueLabelSets finds all unique maximal label sets from the series metadata.
func (fe *FormulaEvaluator) findUniqueLabelSets(lookup *seriesLookup) [][]*Label {
	if len(lookup.allEntries) == 0 {
		return nil
	}

	// Step 1: O(S) exact deduplication by canonical label key.
	seenExact := make(map[string]struct{}, len(lookup.allEntries))
	deduped := make([]*seriesEntry, 0, len(lookup.allEntries))
	minLen := math.MaxInt
	maxLen := -1
	for _, e := range lookup.allEntries {
		if _, dup := seenExact[e.key]; dup {
			continue
		}
		seenExact[e.key] = struct{}{}
		deduped = append(deduped, e)
		if e.labelCount < minLen {
			minLen = e.labelCount
		}
		if e.labelCount > maxLen {
			maxLen = e.labelCount
		}
	}

	// Fast path: when all series share the same label count (the common SQL GROUP BY case),
	// distinct canonical keys cannot be proper subsets of one another.
	if minLen == maxLen {
		uniqueSets := make([][]*Label, len(deduped))
		for i, e := range deduped {
			uniqueSets[i] = e.series.Labels
		}
		return uniqueSets
	}

	// Mixed cardinalities: sort descending by label count so supersets come first.
	slices.SortFunc(deduped, func(a, b *seriesEntry) int {
		return cmp.Compare(b.labelCount, a.labelCount)
	})

	type labelPair struct {
		name string
		val  any
	}
	isComparable := func(v any) bool {
		if v == nil {
			return true
		}
		return reflect.TypeOf(v).Comparable()
	}

	uniqueSets := make([][]*Label, 0, len(deduped))
	uniqueMaps := make([]map[string]any, 0, len(deduped))
	byLabel := make(map[labelPair][]int, len(deduped))
	var unindexedSupersets []int

	for _, e := range deduped {
		labelSet := e.series.Labels
		if len(labelSet) == 0 {
			if len(uniqueSets) == 0 {
				uniqueSets = append(uniqueSets, labelSet)
				uniqueMaps = append(uniqueMaps, labelsToMap(labelSet))
			}
			continue
		}

		isUnique := true
		if len(uniqueSets) > 0 && len(uniqueSets[0]) > len(labelSet) {
			// Check candidate supersets sharing the first label via inverted index.
			first := labelSet[0]
			if isComparable(first.Value) {
				for _, idx := range byLabel[labelPair{name: first.Key.Name, val: first.Value}] {
					if len(uniqueMaps[idx]) > len(labelSet) && isSubset(uniqueMaps[idx], labelSet) {
						isUnique = false
						break
					}
				}
				if isUnique {
					for _, idx := range unindexedSupersets {
						if len(uniqueMaps[idx]) > len(labelSet) && isSubset(uniqueMaps[idx], labelSet) {
							isUnique = false
							break
						}
					}
				}
			} else {
				for _, um := range uniqueMaps {
					if len(um) > len(labelSet) && isSubset(um, labelSet) {
						isUnique = false
						break
					}
				}
			}
		}

		if isUnique {
			idx := len(uniqueSets)
			uniqueSets = append(uniqueSets, labelSet)
			uniqueMaps = append(uniqueMaps, labelsToMap(labelSet))
			indexedAll := true
			for _, l := range labelSet {
				if isComparable(l.Value) {
					lp := labelPair{name: l.Key.Name, val: l.Value}
					byLabel[lp] = append(byLabel[lp], idx)
				} else {
					indexedAll = false
				}
			}
			if !indexedAll {
				unindexedSupersets = append(unindexedSupersets, idx)
			}
		}
	}

	return uniqueSets
}

func labelsToMap(labels []*Label) map[string]any {
	m := make(map[string]any, len(labels))
	for _, label := range labels {
		m[label.Key.Name] = label.Value
	}
	return m
}

// isSubset reports whether every label in subset is present with the same value in
// supersetMap (i.e. subset ⊆ superset).
func isSubset(supersetMap map[string]any, subset []*Label) bool {
	for _, label := range subset {
		if val, ok := supersetMap[label.Key.Name]; !ok || val != label.Value {
			return false
		}
	}
	return true
}

// projectKey builds the canonical GetUniqueSeriesKey for targetLabels projected
// onto sortedKeys, returning ("", false) if any required key is absent.
func projectKey(targetLabels []*Label, sortedKeys []string) (string, bool) {
	if len(sortedKeys) == 0 {
		return "", true
	}
	var b strings.Builder
	for _, k := range sortedKeys {
		found := false
		var val any
		for _, l := range targetLabels {
			if l.Key.Name == k {
				val = l.Value
				found = true
			}
		}
		if !found {
			return "", false
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(formatLabelValue(val))
		b.WriteByte(',')
	}
	return b.String(), true
}

func matchVariableSeries(vi *varSeriesIndex, targetLabels []*Label, targetKey string, targetMap *map[string]any) *seriesEntry {
	if vi == nil || len(vi.entries) == 0 {
		return nil
	}
	tLen := len(targetLabels)
	if vi.minLen > tLen {
		return nil
	}
	// Fast path 1: all series in this variable have the same label count as target.
	if vi.minLen == tLen && vi.maxLen == tLen {
		return vi.exact[targetKey]
	}
	// Fast path 2: broadcast scalar series (0 labels).
	if vi.minLen == 0 && vi.maxLen == 0 {
		return vi.entries[0]
	}
	// Fast path 3: all series in this variable share the exact same sorted label key set
	// (e.g. GROUP BY service_name joined against GROUP BY service_name, operation).
	if vi.uniformKeys && len(vi.commonKeys) <= tLen {
		if proj, ok := projectKey(targetLabels, vi.commonKeys); ok {
			return vi.exact[proj]
		}
		return nil
	}
	// General fallback: scan entries preserving original bucket order.
	if *targetMap == nil {
		*targetMap = labelsToMap(targetLabels)
	}
	tm := *targetMap
	for _, e := range vi.entries {
		if e.labelCount <= tLen && isSubset(tm, e.series.Labels) {
			return e
		}
	}
	return nil
}

// evaluateForLabelSet performs formula evaluation for a specific label set.
func (fe *FormulaEvaluator) evaluateForLabelSet(targetLabels []*Label, lookup *seriesLookup) *TimeSeries {
	numVars := len(fe.variables)
	if numVars == 0 {
		return nil
	}

	targetKey := GetUniqueSeriesKey(targetLabels)
	var targetMap map[string]any

	var seriesStack [8][]*TimeSeriesValue
	var varSeries [][]*TimeSeriesValue
	if numVars <= len(seriesStack) {
		varSeries = seriesStack[:numVars]
	} else {
		varSeries = make([][]*TimeSeriesValue, numVars)
	}

	allMatched := true
	totalPoints := 0
	for i, variable := range fe.variables {
		if e := matchVariableSeries(lookup.varIndex[variable], targetLabels, targetKey, &targetMap); e != nil {
			varSeries[i] = e.values
			totalPoints += len(e.values)
		} else {
			allMatched = false
			if !fe.canDefaultZeroSlice[i] {
				return nil
			}
		}
	}
	if totalPoints == 0 {
		return nil
	}

	var valsStack [8]float64
	var varVals []float64
	if numVars <= len(valsStack) {
		varVals = valsStack[:numVars]
	} else {
		varVals = make([]float64, numVars)
	}

	var evalMap map[string]any
	if fe.fastProg == nil {
		evalMap = fe.valuesPool.Get().(map[string]any)
		defer fe.valuesPool.Put(evalMap)
	}

	evalPoint := func() (float64, bool) {
		if fe.fastProg != nil {
			v := fe.fastProg.eval(varVals)
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return 0, false
			}
			return v, true
		}
		for i, variable := range fe.variables {
			evalMap[variable] = varVals[i]
		}
		result, err := fe.expression.Evaluate(evalMap)
		if err != nil {
			return 0, false
		}
		v, ok := result.(float64)
		if !ok || math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		return v, true
	}

	// Fast path: all variables matched and share identical length & timestamps
	// (standard aligned time-series evaluation). Zero merge overhead, exact backing size.
	aligned := allMatched
	if aligned {
		n0 := len(varSeries[0])
		for i := 1; i < numVars; i++ {
			if len(varSeries[i]) != n0 {
				aligned = false
				break
			}
		}
		if aligned {
			s0 := varSeries[0]
			for idx := 0; idx < n0; idx++ {
				ts := s0[idx].Timestamp
				for v := 1; v < numVars; v++ {
					if varSeries[v][idx].Timestamp != ts {
						aligned = false
						break
					}
				}
				if !aligned {
					break
				}
			}
			if aligned {
				backing := make([]TimeSeriesValue, n0)
				resultValues := make([]*TimeSeriesValue, 0, n0)
				n := 0
				for idx := 0; idx < n0; idx++ {
					for v := 0; v < numVars; v++ {
						varVals[v] = varSeries[v][idx].Value
					}
					val, ok := evalPoint()
					if !ok {
						continue
					}
					backing[n] = TimeSeriesValue{
						Timestamp: s0[idx].Timestamp,
						Value:     val,
					}
					resultValues = append(resultValues, &backing[n])
					n++
				}
				if len(resultValues) == 0 {
					return nil
				}
				resultLabels := make([]*Label, len(targetLabels))
				copy(resultLabels, targetLabels)
				return &TimeSeries{
					Labels: resultLabels,
					Values: resultValues,
				}
			}
		}
	}

	// General K-way merge over sorted per-variable slices: zero timestamp map, zero sort.
	var posStack [8]int
	var pos []int
	if numVars <= len(posStack) {
		pos = posStack[:numVars]
	} else {
		pos = make([]int, numVars)
	}

	backing := make([]TimeSeriesValue, totalPoints)
	resultValues := make([]*TimeSeriesValue, 0, totalPoints)
	n := 0

	for {
		var minTS int64
		hasMin := false
		for i := 0; i < numVars; i++ {
			if pos[i] < len(varSeries[i]) {
				ts := varSeries[i][pos[i]].Timestamp
				if !hasMin || ts < minTS {
					minTS = ts
					hasMin = true
				}
			}
		}
		if !hasMin {
			break
		}

		validCount := 0
		for i := 0; i < numVars; i++ {
			if pos[i] < len(varSeries[i]) && varSeries[i][pos[i]].Timestamp == minTS {
				varVals[i] = varSeries[i][pos[i]].Value
				pos[i]++
				validCount++
			} else if fe.canDefaultZeroSlice[i] {
				varVals[i] = 0.0
				validCount++
			}
		}
		if validCount != numVars {
			continue
		}

		val, ok := evalPoint()
		if !ok {
			continue
		}
		backing[n] = TimeSeriesValue{
			Timestamp: minTS,
			Value:     val,
		}
		resultValues = append(resultValues, &backing[n])
		n++
	}

	if len(resultValues) == 0 {
		return nil
	}

	resultLabels := make([]*Label, len(targetLabels))
	copy(resultLabels, targetLabels)

	return &TimeSeries{
		Labels: resultLabels,
		Values: resultValues,
	}
}

// fastFormulaProg is a stack-based float64 RPN program compiled from pure numeric
// formula expressions. Any unsupported syntax returns nil and falls back to govaluate.
type formulaOpKind uint8

const (
	opPushConst formulaOpKind = iota
	opPushVar
	opAdd
	opSub
	opMul
	opDiv
	opMod
	opPow
	opNeg
	opFnAbs
	opFnExp
	opFnLog
	opFnExp2
	opFnLog2
	opFnExp10
	opFnLog10
	opFnSqrt
	opFnCbrt
	opFnErf
	opFnErfc
	opFnLgamma
	opFnTgamma
	opFnSin
	opFnCos
	opFnTan
	opFnAsin
	opFnAcos
	opFnAtan
	opFnDegrees
	opFnRadians
	opFnNow
)

type formulaOp struct {
	kind   formulaOpKind
	varIdx int
	val    float64
}

type fastFormulaProg struct {
	ops []formulaOp
}

const (
	degToRad = math.Pi / 180
	radToDeg = 180 / math.Pi
)

func (p *fastFormulaProg) eval(vars []float64) float64 {
	var stack [32]float64
	sp := 0
	for i := range p.ops {
		op := &p.ops[i]
		switch op.kind {
		case opPushConst:
			stack[sp] = op.val
			sp++
		case opPushVar:
			stack[sp] = vars[op.varIdx]
			sp++
		case opAdd:
			sp--
			stack[sp-1] += stack[sp]
		case opSub:
			sp--
			stack[sp-1] -= stack[sp]
		case opMul:
			sp--
			stack[sp-1] *= stack[sp]
		case opDiv:
			sp--
			stack[sp-1] /= stack[sp]
		case opMod:
			sp--
			stack[sp-1] = math.Mod(stack[sp-1], stack[sp])
		case opPow:
			sp--
			stack[sp-1] = math.Pow(stack[sp-1], stack[sp])
		case opNeg:
			stack[sp-1] = -stack[sp-1]
		case opFnAbs:
			stack[sp-1] = math.Abs(stack[sp-1])
		case opFnExp:
			stack[sp-1] = math.Exp(stack[sp-1])
		case opFnLog:
			stack[sp-1] = math.Log(stack[sp-1])
		case opFnExp2:
			stack[sp-1] = math.Exp2(stack[sp-1])
		case opFnLog2:
			stack[sp-1] = math.Log2(stack[sp-1])
		case opFnExp10:
			stack[sp-1] = math.Pow10(int(stack[sp-1]))
		case opFnLog10:
			stack[sp-1] = math.Log10(stack[sp-1])
		case opFnSqrt:
			stack[sp-1] = math.Sqrt(stack[sp-1])
		case opFnCbrt:
			stack[sp-1] = math.Cbrt(stack[sp-1])
		case opFnErf:
			stack[sp-1] = math.Erf(stack[sp-1])
		case opFnErfc:
			stack[sp-1] = math.Erfc(stack[sp-1])
		case opFnLgamma:
			v, _ := math.Lgamma(stack[sp-1])
			stack[sp-1] = v
		case opFnTgamma:
			stack[sp-1] = math.Gamma(stack[sp-1])
		case opFnSin:
			stack[sp-1] = math.Sin(stack[sp-1])
		case opFnCos:
			stack[sp-1] = math.Cos(stack[sp-1])
		case opFnTan:
			stack[sp-1] = math.Tan(stack[sp-1])
		case opFnAsin:
			stack[sp-1] = math.Asin(stack[sp-1])
		case opFnAcos:
			stack[sp-1] = math.Acos(stack[sp-1])
		case opFnAtan:
			stack[sp-1] = math.Atan(stack[sp-1])
		case opFnDegrees:
			stack[sp-1] = stack[sp-1] * radToDeg
		case opFnRadians:
			stack[sp-1] = stack[sp-1] * degToRad
		case opFnNow:
			stack[sp] = float64(time.Now().Unix())
			sp++
		}
	}
	return stack[0]
}

var fastFuncOps = map[string]formulaOpKind{
	"abs":     opFnAbs,
	"exp":     opFnExp,
	"log":     opFnLog,
	"ln":      opFnLog,
	"exp2":    opFnExp2,
	"log2":    opFnLog2,
	"exp10":   opFnExp10,
	"log10":   opFnLog10,
	"sqrt":    opFnSqrt,
	"cbrt":    opFnCbrt,
	"erf":     opFnErf,
	"erfc":    opFnErfc,
	"lgamma":  opFnLgamma,
	"tgamma":  opFnTgamma,
	"sin":     opFnSin,
	"cos":     opFnCos,
	"tan":     opFnTan,
	"asin":    opFnAsin,
	"acos":    opFnAcos,
	"atan":    opFnAtan,
	"degrees": opFnDegrees,
	"radians": opFnRadians,
}

type fastCompiler struct {
	src    string
	pos    int
	varIdx map[string]int
	ops    []formulaOp
	depth  int
	maxDep int
	ok     bool
}

func compileFastFormula(expr string, vars []string) *fastFormulaProg {
	varIdx := make(map[string]int, len(vars))
	for i, v := range vars {
		varIdx[v] = i
	}
	c := &fastCompiler{
		src:    expr,
		varIdx: varIdx,
		ok:     true,
	}
	c.parseAdd()
	c.skipSpace()
	if !c.ok || c.pos != len(c.src) || c.depth != 1 || c.maxDep > 32 || len(c.ops) == 0 {
		return nil
	}
	return &fastFormulaProg{ops: c.ops}
}

func (c *fastCompiler) skipSpace() {
	for c.pos < len(c.src) {
		switch c.src[c.pos] {
		case ' ', '\t', '\n', '\r':
			c.pos++
		default:
			return
		}
	}
}

func (c *fastCompiler) emit(op formulaOp, delta int) {
	c.ops = append(c.ops, op)
	c.depth += delta
	if c.depth > c.maxDep {
		c.maxDep = c.depth
	}
	if c.depth < 1 {
		c.ok = false
	}
}

func (c *fastCompiler) parseAdd() {
	c.parseMul()
	for c.ok {
		c.skipSpace()
		if c.pos >= len(c.src) {
			return
		}
		ch := c.src[c.pos]
		if ch != '+' && ch != '-' {
			return
		}
		c.pos++
		c.parseMul()
		if ch == '+' {
			c.emit(formulaOp{kind: opAdd}, -1)
		} else {
			c.emit(formulaOp{kind: opSub}, -1)
		}
	}
}

func (c *fastCompiler) parseMul() {
	c.parseExp()
	for c.ok {
		c.skipSpace()
		if c.pos >= len(c.src) {
			return
		}
		ch := c.src[c.pos]
		if ch == '*' && c.pos+1 < len(c.src) && c.src[c.pos+1] == '*' {
			return
		}
		if ch != '*' && ch != '/' && ch != '%' {
			return
		}
		c.pos++
		c.parseExp()
		switch ch {
		case '*':
			c.emit(formulaOp{kind: opMul}, -1)
		case '/':
			c.emit(formulaOp{kind: opDiv}, -1)
		case '%':
			c.emit(formulaOp{kind: opMod}, -1)
		}
	}
}

func (c *fastCompiler) parseExp() {
	c.parseUnary()
	for c.ok {
		c.skipSpace()
		if c.pos+1 >= len(c.src) || c.src[c.pos] != '*' || c.src[c.pos+1] != '*' {
			return
		}
		c.pos += 2
		c.parseUnary()
		c.emit(formulaOp{kind: opPow}, -1)
	}
}

func (c *fastCompiler) parseUnary() {
	c.skipSpace()
	if !c.ok || c.pos >= len(c.src) {
		c.ok = false
		return
	}
	if c.src[c.pos] == '-' {
		c.pos++
		c.parseUnary()
		c.emit(formulaOp{kind: opNeg}, 0)
		return
	}
	if c.src[c.pos] == '+' {
		c.pos++
		c.parseUnary()
		return
	}
	c.parsePrimary()
}

func (c *fastCompiler) parsePrimary() {
	c.skipSpace()
	if !c.ok || c.pos >= len(c.src) {
		c.ok = false
		return
	}
	ch := c.src[c.pos]
	if ch == '[' {
		c.pos++
		start := c.pos
		for c.pos < len(c.src) && c.src[c.pos] != ']' {
			c.pos++
		}
		if c.pos >= len(c.src) {
			c.ok = false
			return
		}
		ident := c.src[start:c.pos]
		c.pos++
		if idx, exists := c.varIdx[ident]; exists {
			c.emit(formulaOp{kind: opPushVar, varIdx: idx}, 1)
			return
		}
		c.ok = false
		return
	}
	if ch == '(' {
		c.pos++
		c.parseAdd()
		c.skipSpace()
		if c.pos >= len(c.src) || c.src[c.pos] != ')' {
			c.ok = false
			return
		}
		c.pos++
		return
	}
	if (ch >= '0' && ch <= '9') || ch == '.' {
		start := c.pos
		for c.pos < len(c.src) {
			b := c.src[c.pos]
			if (b >= '0' && b <= '9') || b == '.' {
				c.pos++
				continue
			}
			if (b == 'e' || b == 'E') && c.pos > start {
				c.pos++
				if c.pos < len(c.src) && (c.src[c.pos] == '+' || c.src[c.pos] == '-') {
					c.pos++
				}
				continue
			}
			break
		}
		v, err := strconv.ParseFloat(c.src[start:c.pos], 64)
		if err != nil {
			c.ok = false
			return
		}
		c.emit(formulaOp{kind: opPushConst, val: v}, 1)
		return
	}
	if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_' {
		start := c.pos
		for c.pos < len(c.src) {
			b := c.src[c.pos]
			if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '.' {
				c.pos++
				continue
			}
			break
		}
		ident := c.src[start:c.pos]
		c.skipSpace()
		if c.pos < len(c.src) && c.src[c.pos] == '(' {
			c.pos++
			c.skipSpace()
			if ident == "now" {
				if c.pos >= len(c.src) || c.src[c.pos] != ')' {
					c.ok = false
					return
				}
				c.pos++
				c.emit(formulaOp{kind: opFnNow}, 1)
				return
			}
			opKind, exists := fastFuncOps[ident]
			if !exists {
				c.ok = false
				return
			}
			c.parseAdd()
			c.skipSpace()
			if c.pos >= len(c.src) || c.src[c.pos] != ')' {
				c.ok = false
				return
			}
			c.pos++
			c.emit(formulaOp{kind: opKind}, 0)
			return
		}
		if idx, exists := c.varIdx[ident]; exists {
			c.emit(formulaOp{kind: opPushVar, varIdx: idx}, 1)
			return
		}
		c.ok = false
		return
	}
	c.ok = false
}

var defaultEvalFuncs = buildEvalFuncs()

func buildEvalFuncs() map[string]govaluate.ExpressionFunction {
	funcs := make(map[string]govaluate.ExpressionFunction, 23)

	pi180 := math.Pi / 180
	rad180 := 180 / math.Pi

	// Mathematical functions
	funcs["abs"] = func(args ...any) (any, error) {
		return math.Abs(args[0].(float64)), nil
	}
	funcs["exp"] = func(args ...any) (any, error) {
		return math.Exp(args[0].(float64)), nil
	}
	funcs["log"] = func(args ...any) (any, error) {
		return math.Log(args[0].(float64)), nil
	}
	funcs["ln"] = func(args ...any) (any, error) {
		return math.Log(args[0].(float64)), nil
	}
	funcs["exp2"] = func(args ...any) (any, error) {
		return math.Exp2(args[0].(float64)), nil
	}
	funcs["log2"] = func(args ...any) (any, error) {
		return math.Log2(args[0].(float64)), nil
	}
	funcs["exp10"] = func(args ...any) (any, error) {
		return math.Pow10(int(args[0].(float64))), nil
	}
	funcs["log10"] = func(args ...any) (any, error) {
		return math.Log10(args[0].(float64)), nil
	}
	funcs["sqrt"] = func(args ...any) (any, error) {
		return math.Sqrt(args[0].(float64)), nil
	}
	funcs["cbrt"] = func(args ...any) (any, error) {
		return math.Cbrt(args[0].(float64)), nil
	}
	funcs["erf"] = func(args ...any) (any, error) {
		return math.Erf(args[0].(float64)), nil
	}
	funcs["erfc"] = func(args ...any) (any, error) {
		return math.Erfc(args[0].(float64)), nil
	}
	funcs["lgamma"] = func(args ...any) (any, error) {
		v, _ := math.Lgamma(args[0].(float64))
		return v, nil
	}
	funcs["tgamma"] = func(args ...any) (any, error) {
		return math.Gamma(args[0].(float64)), nil
	}

	// Trigonometric functions
	funcs["sin"] = func(args ...any) (any, error) {
		return math.Sin(args[0].(float64)), nil
	}
	funcs["cos"] = func(args ...any) (any, error) {
		return math.Cos(args[0].(float64)), nil
	}
	funcs["tan"] = func(args ...any) (any, error) {
		return math.Tan(args[0].(float64)), nil
	}
	funcs["asin"] = func(args ...any) (any, error) {
		return math.Asin(args[0].(float64)), nil
	}
	funcs["acos"] = func(args ...any) (any, error) {
		return math.Acos(args[0].(float64)), nil
	}
	funcs["atan"] = func(args ...any) (any, error) {
		return math.Atan(args[0].(float64)), nil
	}

	// Utility functions (optimized with pre-computed constants)
	funcs["degrees"] = func(args ...any) (any, error) {
		return args[0].(float64) * rad180, nil
	}
	funcs["radians"] = func(args ...any) (any, error) {
		return args[0].(float64) * pi180, nil
	}
	funcs["now"] = func(args ...any) (any, error) {
		return float64(time.Now().Unix()), nil
	}

	return funcs
}

// EvalFuncs returns mathematical functions.
func EvalFuncs() map[string]govaluate.ExpressionFunction {
	return maps.Clone(defaultEvalFuncs)
}

// GetSupportedFunctions returns the list of supported function names.
func GetSupportedFunctions() []string {
	return []string{
		"abs", "exp", "log", "ln", "exp2", "log2", "exp10", "log10",
		"sqrt", "cbrt", "erf", "erfc", "lgamma", "tgamma",
		"sin", "cos", "tan", "asin", "acos", "atan",
		"degrees", "radians", "now",
	}
}

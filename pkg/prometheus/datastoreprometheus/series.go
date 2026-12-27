package datastoreprometheus

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/util/annotations"
)

type query struct {
	StartTimestampMs int64
	EndTimestampMs   int64
	Matchers         []*labels.Matcher
}

type floatSample struct {
	Timestamp int64
	Value     float64
}

func (s floatSample) T() int64                           { return s.Timestamp }
func (s floatSample) ST() int64                          { return 0 }
func (s floatSample) F() float64                         { return s.Value }
func (s floatSample) H() *histogram.Histogram            { return nil }
func (s floatSample) FH() *histogram.FloatHistogram      { return nil }
func (s floatSample) Type() chunkenc.ValueType           { return chunkenc.ValFloat }
func (s floatSample) Copy() chunks.Sample                { return s }

type floatSamples []floatSample

func (s floatSamples) Get(i int) chunks.Sample { return s[i] }
func (s floatSamples) Len() int                { return len(s) }

type timeSeries struct {
	Labels  []labels.Label
	Samples []floatSample
}

type seriesReader interface {
	Read(ctx context.Context, q *query, sortSeries bool) (storage.SeriesSet, error)
}

type queryable struct {
	reader seriesReader
}

func (q *queryable) Querier(mint, maxt int64) (storage.Querier, error) {
	latest := int64(model.Latest)
	if mint > latest {
		return storage.NoopQuerier(), nil
	}
	if maxt > latest {
		maxt = latest
	}
	return &querier{
		mint:   mint,
		maxt:   maxt,
		reader: q.reader,
	}, nil
}

type querier struct {
	mint, maxt int64
	reader     seriesReader
}

func (q *querier) Select(ctx context.Context, sortSeries bool, _ *storage.SelectHints, matchers ...*labels.Matcher) storage.SeriesSet {
	ss, err := q.reader.Read(ctx, &query{
		StartTimestampMs: q.mint,
		EndTimestampMs:   q.maxt,
		Matchers:         matchers,
	}, sortSeries)
	if err != nil {
		return storage.ErrSeriesSet(fmt.Errorf("datastore_read: %w", err))
	}
	return ss
}

func (*querier) LabelValues(context.Context, string, *storage.LabelHints, ...*labels.Matcher) ([]string, annotations.Annotations, error) {
	return nil, nil, errors.New("not implemented")
}

func (*querier) LabelNames(context.Context, *storage.LabelHints, ...*labels.Matcher) ([]string, annotations.Annotations, error) {
	return nil, nil, errors.New("not implemented")
}

func (*querier) Close() error { return nil }

func toSeriesSet(sortSeries bool, series []*timeSeries) storage.SeriesSet {
	if len(series) == 0 {
		return storage.EmptySeriesSet()
	}

	out := make([]storage.Series, 0, len(series))
	for _, ts := range series {
		lset := labels.New(ts.Labels...)
		samples := floatSamples(ts.Samples)
		out = append(out, &storage.SeriesEntry{
			Lset: lset,
			SampleIteratorFn: func(_ chunkenc.Iterator) chunkenc.Iterator {
				return storage.NewListSeriesIterator(samples)
			},
		})
	}

	if sortSeries {
		slices.SortFunc(out, func(a, b storage.Series) int {
			return labels.Compare(a.Labels(), b.Labels())
		})
	}

	return &listSeriesSet{series: out, idx: -1}
}

type listSeriesSet struct {
	series []storage.Series
	idx    int
}

func (s *listSeriesSet) Next() bool {
	s.idx++
	return s.idx < len(s.series)
}

func (s *listSeriesSet) At() storage.Series {
	return s.series[s.idx]
}

func (*listSeriesSet) Err() error { return nil }

func (*listSeriesSet) Warnings() annotations.Annotations { return nil }

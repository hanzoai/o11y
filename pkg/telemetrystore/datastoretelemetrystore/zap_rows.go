// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
// SPDX-License-Identifier: BSD-3-Clause

package datastoretelemetrystore

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/hanzo-ds/go/lib/column"
	"github.com/hanzo-ds/go/lib/driver"
	"github.com/hanzo-ds/go/lib/proto"
	chproto "github.com/hanzo-ds/native/proto"
)

// ---------------------------------------------------------------------------
// Streaming ClickHouse Native binary block reader backed by QueryResultStream
// ---------------------------------------------------------------------------

type zapStreamReader struct {
	ctx    context.Context
	stream *zapQueryStream
	buf    []byte
	eof    bool
}

func (r *zapStreamReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		if r.eof {
			return 0, io.EOF
		}
		chunk, done, _, err := r.stream.NextChunk(r.ctx, defaultQueryChunkBytes)
		if err != nil {
			return 0, err
		}
		if len(chunk) > 0 {
			r.buf = chunk
			if done {
				r.eof = true
			}
			break
		}
		if done {
			r.eof = true
			return 0, io.EOF
		}
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

// ---------------------------------------------------------------------------
// driver.Rows / driver.Row / Select over binary ClickHouse Native blocks
// ---------------------------------------------------------------------------

type zapColumnType struct {
	name     string
	chType   string
	nullable bool
	scanType reflect.Type
}

func (c *zapColumnType) Name() string             { return c.name }
func (c *zapColumnType) Nullable() bool           { return c.nullable }
func (c *zapColumnType) ScanType() reflect.Type   { return c.scanType }
func (c *zapColumnType) DatabaseTypeName() string { return c.chType }

type zapRows struct {
	ctx       context.Context
	stream    *zapQueryStream
	reader    *chproto.Reader
	tz        *time.Location
	block     *proto.Block
	row       int
	columns   []string
	structMap *zapStructMap
	err       error
	eof       bool
	closed    bool
}

var _ driver.Rows = (*zapRows)(nil)

func newZAPRows(ctx context.Context, stream *zapQueryStream, tz *time.Location) (*zapRows, error) {
	if tz == nil {
		tz = time.UTC
	}
	sr := &zapStreamReader{ctx: ctx, stream: stream}
	chReader := chproto.NewReader(bufio.NewReaderSize(sr, 64<<10))
	r := &zapRows{
		ctx:       ctx,
		stream:    stream,
		reader:    chReader,
		tz:        tz,
		structMap: &zapStructMap{},
	}
	block, err := r.readNextBlock()
	if err != nil {
		_ = stream.Close()
		return nil, err
	}
	if block == nil {
		block = proto.NewBlock()
		r.eof = true
		_ = stream.Close()
	}
	r.block = block
	r.columns = block.ColumnsNames()
	return r, nil
}

func (r *zapRows) readNextBlock() (*proto.Block, error) {
	if r.eof {
		return nil, nil
	}
	block := &proto.Block{
		ServerContext: &column.ServerContext{
			Timezone: r.tz,
		},
	}
	// ClickHouse FORMAT Native uses protocol revision 0 (no BlockInfo header).
	if err := block.Decode(r.reader, 0); err != nil {
		if errors.Is(err, io.EOF) {
			r.eof = true
			return nil, nil
		}
		return nil, err
	}
	return block, nil
}

func (r *zapRows) Next() bool {
	if r.closed || r.err != nil {
		return false
	}
	for {
		if r.block != nil && r.row < r.block.Rows() {
			r.row++
			return true
		}
		if r.eof {
			_ = r.Close()
			return false
		}
		block, err := r.readNextBlock()
		if err != nil {
			r.err = err
			_ = r.Close()
			return false
		}
		if block == nil {
			_ = r.Close()
			return false
		}
		r.block = block
		r.row = 0
		if len(r.columns) == 0 {
			r.columns = block.ColumnsNames()
		}
	}
}

func (r *zapRows) Scan(dest ...any) error {
	if r.block == nil || r.row == 0 || r.row > r.block.Rows() {
		return io.EOF
	}
	cols := r.block.Columns
	if len(cols) != len(dest) {
		return fmt.Errorf("datastore zap Scan: expected %d destinations, got %d", len(cols), len(dest))
	}
	for i, d := range dest {
		if err := cols[i].ScanRow(d, r.row-1); err != nil {
			return fmt.Errorf("datastore zap Scan column %s: %w", r.block.ColumnsNames()[i], err)
		}
	}
	return nil
}

func (r *zapRows) ScanStruct(dest any) error {
	vals, err := r.structMap.Map("ScanStruct", r.columns, dest, true)
	if err != nil {
		return err
	}
	return r.Scan(vals...)
}

func (r *zapRows) ColumnTypes() []driver.ColumnType {
	if r.block == nil {
		return nil
	}
	types := make([]driver.ColumnType, 0, len(r.block.Columns))
	for i, c := range r.block.Columns {
		_, nullable := c.(*column.Nullable)
		types = append(types, &zapColumnType{
			name:     r.columns[i],
			chType:   string(c.Type()),
			nullable: nullable,
			scanType: c.ScanType(),
		})
	}
	return types
}

func (r *zapRows) Totals(...any) error { return sql.ErrNoRows }
func (r *zapRows) Columns() []string   { return r.columns }
func (r *zapRows) Err() error          { return r.err }

func (r *zapRows) HasData() bool {
	if r.closed || r.err != nil {
		return false
	}
	for {
		if r.block != nil && r.row < r.block.Rows() {
			return true
		}
		if r.eof {
			return false
		}
		block, err := r.readNextBlock()
		if err != nil {
			r.err = err
			return false
		}
		if block == nil {
			return false
		}
		r.block = block
		r.row = 0
		if len(r.columns) == 0 {
			r.columns = block.ColumnsNames()
		}
	}
}

func (r *zapRows) Close() error {
	if r.closed {
		return r.err
	}
	r.closed = true
	if r.stream != nil {
		if !r.eof {
			cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = r.stream.Cancel(cctx)
			cancel()
		}
		_ = r.stream.Close()
	}
	return r.err
}

type zapRow struct {
	err  error
	rows *zapRows
}

var _ driver.Row = (*zapRow)(nil)

func (r *zapRow) Err() error { return r.err }

func (r *zapRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if !r.rows.Next() {
		_ = r.rows.Close()
		if err := r.rows.Err(); err != nil {
			return err
		}
		return sql.ErrNoRows
	}
	if err := r.rows.Scan(dest...); err != nil {
		_ = r.rows.Close()
		return err
	}
	return r.rows.Close()
}

func (r *zapRow) ScanStruct(dest any) error {
	if r.err != nil {
		return r.err
	}
	vals, err := r.rows.structMap.Map("ScanStruct", r.rows.columns, dest, true)
	if err != nil {
		_ = r.rows.Close()
		return err
	}
	return r.Scan(vals...)
}

func zapScanSelect(
	queryFn func(ctx context.Context, query string, args ...any) (driver.Rows, error),
	ctx context.Context,
	dest any,
	query string,
	args ...any,
) error {
	val := reflect.ValueOf(dest)
	if val.Kind() != reflect.Ptr {
		return errors.New("datastore zap Select: destination must be a pointer to a slice")
	}
	if val.IsNil() {
		return errors.New("datastore zap Select: nil pointer passed to destination")
	}
	direct := reflect.Indirect(val)
	if direct.Kind() != reflect.Slice {
		return errors.New("datastore zap Select: destination must be a slice")
	}
	if direct.Len() != 0 {
		direct.Set(reflect.MakeSlice(direct.Type(), 0, direct.Cap()))
	}
	elemType := direct.Type().Elem()
	rows, err := queryFn(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		elem := reflect.New(elemType)
		if err := rows.ScanStruct(elem.Interface()); err != nil {
			return err
		}
		direct.Set(reflect.Append(direct, elem.Elem()))
	}
	if err := rows.Close(); err != nil {
		return err
	}
	return rows.Err()
}

// ---------------------------------------------------------------------------
// Struct field mapper (matches github.com/hanzo-ds/go `ch` tag semantics)
// ---------------------------------------------------------------------------

type zapStructMap struct {
	cache sync.Map
}

func (m *zapStructMap) Map(op string, columns []string, s any, ptr bool) ([]any, error) {
	v := reflect.ValueOf(s)
	if v.Kind() != reflect.Ptr {
		return nil, fmt.Errorf("datastore zap %s: must pass a pointer, got %T", op, s)
	}
	if v.IsNil() {
		return nil, fmt.Errorf("datastore zap %s: nil pointer destination", op)
	}
	t := reflect.TypeOf(s)
	if v = reflect.Indirect(v); t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if v.Kind() != reflect.Struct {
		return nil, fmt.Errorf("datastore zap %s: expects a struct, got %T", op, s)
	}

	var index map[string][]int
	if cached, ok := m.cache.Load(t); ok {
		index = cached.(map[string][]int)
	} else {
		index = buildStructIndex(t)
		m.cache.Store(t, index)
	}

	values := make([]any, 0, len(columns))
	for _, name := range columns {
		idx, ok := index[name]
		if !ok {
			return nil, fmt.Errorf("datastore zap %s: missing destination field %q in %T", op, name, s)
		}
		field := v.FieldByIndex(idx)
		if ptr {
			values = append(values, field.Addr().Interface())
		} else {
			values = append(values, field.Interface())
		}
	}
	return values, nil
}

func buildStructIndex(t reflect.Type) map[string][]int {
	fields := make(map[string][]int)
	for i := range t.NumField() {
		f := t.Field(i)
		name := f.Name
		if tn := f.Tag.Get("ch"); tn != "" {
			name = tn
		}
		if name == "-" || (len(f.PkgPath) != 0 && !f.Anonymous) {
			continue
		}
		if f.Anonymous {
			if f.Type.Kind() != reflect.Ptr {
				for k, idx := range buildStructIndex(f.Type) {
					fields[k] = append(slices.Clone(f.Index), idx...)
				}
			}
			continue
		}
		fields[name] = f.Index
	}
	return fields
}

// ---------------------------------------------------------------------------
// Binary ClickHouse Native driver.Batch over ZAP insertColumnarBatch
// ---------------------------------------------------------------------------

type zapColMeta struct {
	name string
	typ  string
}

type zapBatch struct {
	ctx       context.Context
	conn      *zapConn
	database  string
	table     string
	block     *proto.Block
	structMap *zapStructMap
	sent      bool
	aborted   bool
	err       error
}

var _ driver.Batch = (*zapBatch)(nil)

func (b *zapBatch) Abort() error {
	if b.sent {
		return errors.New("datastore zap batch: already sent")
	}
	b.aborted = true
	b.block.Reset()
	return nil
}

func (b *zapBatch) Append(v ...any) error {
	if b.sent || b.aborted {
		return errors.New("datastore zap batch: already closed")
	}
	if b.err != nil {
		return b.err
	}
	if err := b.block.Append(v...); err != nil {
		b.err = err
		return err
	}
	return nil
}

func (b *zapBatch) AppendStruct(v any) error {
	if b.err != nil {
		return b.err
	}
	vals, err := b.structMap.Map("AppendStruct", b.block.ColumnsNames(), v, false)
	if err != nil {
		return err
	}
	return b.Append(vals...)
}

func (b *zapBatch) Column(idx int) driver.BatchColumn {
	if idx < 0 || idx >= len(b.block.Columns) {
		return &zapBatchColumn{err: fmt.Errorf("datastore zap batch: invalid column index %d", idx)}
	}
	return &zapBatchColumn{batch: b, col: b.block.Columns[idx]}
}

func (b *zapBatch) Columns() []column.Interface {
	return slices.Clone(b.block.Columns)
}

func (b *zapBatch) Rows() int    { return b.block.Rows() }
func (b *zapBatch) IsSent() bool { return b.sent }

func (b *zapBatch) Flush() error {
	if b.sent || b.aborted {
		return errors.New("datastore zap batch: already closed")
	}
	if b.err != nil {
		return b.err
	}
	if b.block.Rows() == 0 {
		return nil
	}
	if err := b.sendCurrentBlock(); err != nil {
		b.err = err
		return err
	}
	b.block.Reset()
	return nil
}

func (b *zapBatch) Send() error {
	if b.sent {
		return errors.New("datastore zap batch: already sent")
	}
	if b.aborted {
		return nil
	}
	b.sent = true
	if b.err != nil {
		return b.err
	}
	if b.block.Rows() == 0 {
		return nil
	}
	err := b.sendCurrentBlock()
	b.block.Reset()
	return err
}

func (b *zapBatch) Close() error {
	b.aborted = true
	return nil
}

func (b *zapBatch) sendCurrentBlock() error {
	rows := b.block.Rows()
	buf := new(chproto.Buffer)
	// ClickHouse FORMAT Native input expects revision 0 (no BlockInfo header).
	if err := b.block.Encode(buf, 0); err != nil {
		return fmt.Errorf("datastore zap batch encode Native block: %w", err)
	}
	cols := make([]zapColumnChunk, len(b.block.Columns))
	for i, c := range b.block.Columns {
		cols[i] = zapColumnChunk{
			Name: c.Name(),
			Type: string(c.Type()),
		}
	}
	_, err := b.conn.insertColumnarBatch(b.ctx, zapColumnarBatch{
		Database: b.database,
		Table:    b.table,
		Format:   "Native",
		RowCount: uint64(rows),
		Columns:  cols,
		Payload:  buf.Buf,
	})
	if err != nil {
		// Invalidate cached schema on error so schema alterations are picked up.
		b.conn.invalidateTableSchema(b.database, b.table)
		return err
	}
	return nil
}

type zapBatchColumn struct {
	batch *zapBatch
	col   column.Interface
	err   error
}

var _ driver.BatchColumn = (*zapBatchColumn)(nil)

func (c *zapBatchColumn) Append(v any) error {
	if c.err != nil {
		return c.err
	}
	if _, err := c.col.Append(v); err != nil {
		c.batch.err = err
		return err
	}
	return nil
}

func (c *zapBatchColumn) AppendRow(v any) error {
	if c.err != nil {
		return c.err
	}
	if err := c.col.AppendRow(v); err != nil {
		c.batch.err = err
		return err
	}
	return nil
}

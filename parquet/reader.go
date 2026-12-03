package parquet

import (
	"fmt"
	"io"
	"time"

	"github.com/davidkleiven/colio/colio"
	parquetgo "github.com/parquet-go/parquet-go"
)

type ColumnDecoder interface {
	Read(n int) (int, error)
}

type columnBinding struct {
	parquetIndex int
	maxRepeated  int
	name         string
	decoder      ColumnDecoder
}

// isColumnPath reports whether path is the leaf path of the flat column name.
// Lists encoded with the standard three level layout have the leaf path
// ["name", "list", "element"], lists encoded as a plain repeated field keep the
// flat path.
func isColumnPath(path []string, name string) bool {
	if path[0] != name {
		return false
	}
	return len(path) == 1 ||
		(len(path) == 3 && path[1] == "list" && path[2] == "element")
}

func NewReader(r io.ReaderAt, size int64) *Reader {
	reader := &Reader{}

	file, err := parquetgo.OpenFile(r, size)
	if err != nil {
		reader.Err = fmt.Errorf("open parquet: %w", err)
		return reader
	}

	reader.file = file
	reader.schema = file.Schema()

	return reader
}

type Reader struct {
	file       *parquetgo.File
	schema     *parquetgo.Schema
	batch      colio.Columnar
	columns    []columnBinding
	predicates []predicate
	Err        error
}

func (r *Reader) Bind(dst colio.Columnar) *Reader {
	if r.Err != nil {
		return r
	}
	r.batch = dst
	rowGroups := r.file.RowGroups()
	if len(rowGroups) == 0 {
		r.Err = fmt.Errorf("parquet file has no row groups")
		return r
	}

	for _, col := range dst.Columns() {
		name := col.ParquetName()
		found := false
		for i, path := range r.schema.Columns() {
			if !isColumnPath(path, name) {
				continue
			}

			leaf, ok := r.schema.Lookup(path...)
			if !ok {
				r.Err = fmt.Errorf("parquet column %q not found in schema", name)
				return r
			}

			r.columns = append(r.columns, columnBinding{
				parquetIndex: i,
				name:         name,
				maxRepeated:  leaf.MaxRepetitionLevel,
			})
			found = true
			break
		}

		if !found {
			r.Err = fmt.Errorf("parquet column %q not found", name)
			return r
		}
	}

	if len(r.predicates) > 0 {
		// Resolve each predicate to the bound column it filters on.
		type predicateBinding struct {
			binding int
			pred    predicate
		}
		pbindings := make([]predicateBinding, 0, len(r.predicates))
		for _, pred := range r.predicates {
			bound := -1
			for i, b := range r.columns {
				if b.name == pred.name {
					bound = i
					break
				}
			}
			if bound < 0 {
				r.Err = fmt.Errorf("predicate references column %q which is not bound", pred.name)
				return r
			}
			pbindings = append(pbindings, predicateBinding{binding: bound, pred: pred})
		}

		kept := make([]parquetgo.RowGroup, 0, len(rowGroups))
		for _, rg := range rowGroups {
			chunks := rg.ColumnChunks()
			keep := true
			for _, pb := range pbindings {
				b := r.columns[pb.binding]
				good, err := pb.pred.match(chunks[b.parquetIndex])
				if err != nil {
					r.Err = fmt.Errorf("prune %q: %w", b.name, err)
					return r
				}
				if !good {
					keep = false
					break
				}
			}
			if keep {
				kept = append(kept, rg)
			}
		}
		rowGroups = kept
	}

	if len(rowGroups) > 0 {
		chunks := parquetgo.MultiRowGroup(rowGroups...).ColumnChunks()
		for i, b := range r.columns {
			decoder, err := newDecoder(chunks[b.parquetIndex], dst.Columns()[i].Ptr, b.maxRepeated > 0)
			if err != nil {
				r.Err = err
				return r
			}
			r.columns[i].decoder = decoder
		}
	}
	return r
}

// Filter registers a row-group pruning predicate: row groups are read only
// when match is true for the footer statistics of the bound column name.
// Statistics are missing in some files, so groups without them are always
// kept. Must be called before Bind, and the column must be bound.
func (r *Reader) Filter[T any](name string, match func(Stats[T]) bool) *Reader {
	if r.Err != nil {
		return r
	}
	if r.batch != nil {
		r.Err = fmt.Errorf("filter: call Filter before Bind")
		return r
	}
	r.predicates = append(r.predicates, predicate{
		name: name,
		match: func(chunk parquetgo.ColumnChunk) (bool, error) {
			stats, ok := chunk.(statsChunk)
			if !ok {
				return true, nil // ponytail: no footer statistics, keep the group
			}
			conv, err := statsConverter[T](chunk)
			if err != nil {
				return false, err
			}
			minVal, maxVal, ok := stats.Bounds()
			if !ok {
				return true, nil // missing or NaN statistics, keep the group
			}
			return match(Stats[T]{Min: conv(minVal), Max: conv(maxVal), Nulls: stats.NullCount()}), nil
		},
	})
	return r
}

func (r *Reader) Read[T colio.Columnar](process func(T, int) error) error {
	if r.Err != nil {
		return r.Err
	}

	typedBatch, ok := r.batch.(T)
	if !ok {
		var zero T
		return fmt.Errorf("Incompatible types: %T", zero)
	}

	if len(r.columns) > 0 && r.columns[0].decoder == nil {
		return io.EOF // every row group was pruned
	}

	batchSize := r.batch.Cap()
	for {
		n := batchSize
		for _, col := range r.columns {
			read, err := col.decoder.Read(n)
			if err != nil && err != io.EOF {
				return err
			}
			if read != n {
				n = read
			}
		}
		if n == 0 {
			return io.EOF
		}
		if process != nil {
			if err := process(typedBatch, n); err != nil {
				return fmt.Errorf("process: %w", err)
			}
		}
	}
}

// Stats carries the row-group statistics of a column as read from the file
// footer. Min and Max exclude null values; a predicate that should match rows
// where the column is null must not return false (there is no way to tell
// from the statistics alone whether the group contains nulls).
type Stats[T any] struct {
	Min, Max T
	Nulls    int64
}

// predicate is the type-erased form of a Filter predicate.
type predicate struct {
	name  string
	match func(chunk parquetgo.ColumnChunk) (keep bool, err error)
}

// statsChunk is implemented by column chunks that expose footer statistics.
type statsChunk interface {
	Bounds() (minVal, maxVal parquetgo.Value, ok bool)
	NullCount() int64
}

// statsConverter converts the footer statistic values of chunk into the Go
// type the predicate is written against. The parquet physical type must match
// the Go type, mirroring the decoder type requirements.
func statsConverter[T any](chunk parquetgo.ColumnChunk) (func(parquetgo.Value) T, error) {
	mismatch := func() error {
		return fmt.Errorf("cannot read %s statistics into %T", chunk.Type(), (*T)(nil))
	}
	kind := chunk.Type().Kind()

	var zero *T
	switch any(zero).(type) {
	case *int64:
		if kind != parquetgo.Int64 {
			return nil, mismatch()
		}
		return func(v parquetgo.Value) T { return any(v.Int64()).(T) }, nil
	case *int:
		if kind != parquetgo.Int64 {
			return nil, mismatch()
		}
		return func(v parquetgo.Value) T { return any(int(v.Int64())).(T) }, nil
	case *int32:
		if kind != parquetgo.Int32 {
			return nil, mismatch()
		}
		return func(v parquetgo.Value) T { return any(v.Int32()).(T) }, nil
	case *float32:
		if kind != parquetgo.Float {
			return nil, mismatch()
		}
		return func(v parquetgo.Value) T { return any(v.Float()).(T) }, nil
	case *float64:
		if kind != parquetgo.Double {
			return nil, mismatch()
		}
		return func(v parquetgo.Value) T { return any(v.Double()).(T) }, nil
	case *string:
		if kind != parquetgo.ByteArray {
			return nil, mismatch()
		}
		return func(v parquetgo.Value) T { return any(string(v.ByteArray())).(T) }, nil
	case *time.Time:
		if kind != parquetgo.Int64 {
			return nil, mismatch()
		}
		convert := timeConverter(chunk.Type())
		return func(v parquetgo.Value) T { return any(convert(v.Int64())).(T) }, nil
	default:
		return nil, fmt.Errorf("unsupported type %T for statistics predicate", (*T)(nil))
	}
}

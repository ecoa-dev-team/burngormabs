package listquery

import (
	"database/sql"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// Defaults is what SpecFrom cannot work out from the model and DTO.
type Defaults struct {
	// DefaultSort, DefaultSize and MaxSize are as in Spec.
	DefaultSort []Sort
	DefaultSize int
	MaxSize     int
	// Only, when set, limits the spec to these columns.
	Only []string
	// Exclude leaves these columns out.
	Exclude []string
	// Ops narrows the operations allowed on a column to some of those its type allows. An empty list
	// makes it sortable only.
	Ops map[string][]Op
}

// SpecFrom builds a Spec from the model a list reads and the DTO it answers with: every model column
// that the DTO also shows becomes a filter and a sort, with the operations its type allows. A caller
// can therefore filter on what it can already see, and nothing else: a column the response leaves
// out (credentials, internal state) is never filterable, and a new column becomes filterable only
// once it is added to the DTO.
//
// A DTO field matches a model column by its `listquery:"column"` tag, else its json name, else its Go
// name; `listquery:"-"` leaves it out. Parameter names are the column names. Operations by type:
//   - text: eq, neq, in, nin, like, ilike
//   - numbers: eq, neq, in, nin, gt, gte, lt, lte, btwn
//   - dates and times: eq, gt, gte, lt, lte, btwn
//   - booleans: eq
//   - JSON, arrays, maps and other structs: none (not filterable or sortable)
//
// The result is checked with Validate. Use it for tables that stay small; for large ones write the
// Spec by hand and check it with ValidateIndexes.
func SpecFrom(db *gorm.DB, model, dto any, d Defaults) (Spec, error) {
	sch, err := parseSchema(db, model)
	if err != nil {
		return Spec{}, err
	}
	dtoType := reflect.TypeOf(dto)
	for dtoType != nil && (dtoType.Kind() == reflect.Pointer || dtoType.Kind() == reflect.Slice) {
		dtoType = dtoType.Elem()
	}
	if dtoType == nil || dtoType.Kind() != reflect.Struct {
		return Spec{}, fmt.Errorf("listquery: SpecFrom needs a struct DTO, got %T", dto)
	}
	visible := map[string]*schema.Field{}
	collectVisible(sch, dtoType, visible)

	for _, column := range append(append(append([]string{}, d.Only...), d.Exclude...), keys(d.Ops)...) {
		if visible[column] == nil {
			return Spec{}, fmt.Errorf("listquery: %q in Defaults is not a column of %s shown by %s",
				column, sch.Name, dtoType.Name())
		}
	}
	for _, column := range keys(d.Ops) {
		allowed := opsFor(visible[column])
		for _, op := range d.Ops[column] {
			if !contains(opNames(allowed), string(op)) {
				return Spec{}, fmt.Errorf("listquery: Defaults.Ops gives %q %s, which its type does not allow", column, op)
			}
		}
	}
	keep := func(column string) bool {
		return (len(d.Only) == 0 || contains(d.Only, column)) && !contains(d.Exclude, column)
	}

	spec := Spec{Filters: map[string]Filter{}, Sorts: map[string]string{},
		DefaultSort: d.DefaultSort, DefaultSize: d.DefaultSize, MaxSize: d.MaxSize}
	for column, field := range visible {
		if !keep(column) {
			continue
		}
		ops, overridden := d.Ops[column]
		if !overridden {
			ops = opsFor(field)
			if ops == nil {
				continue // JSON and the like: neither filterable nor sortable
			}
		}
		if len(ops) > 0 {
			spec.Filters[column] = Filter{Column: column, Ops: ops}
		}
		spec.Sorts[column] = column
	}
	if err := spec.validate(sch); err != nil {
		return Spec{}, err
	}
	return spec, nil
}

// collectVisible maps each DTO field (embedded structs included) to the model column it shows.
func collectVisible(sch *schema.Schema, t reflect.Type, visible map[string]*schema.Field) {
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Anonymous && f.Type.Kind() == reflect.Struct {
			collectVisible(sch, f.Type, visible)
			continue
		}
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("listquery")
		jsonName, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if tag == "-" || (tag == "" && jsonName == "-") {
			continue
		}
		for _, name := range []string{tag, jsonName, f.Name} {
			if name == "" {
				continue
			}
			if field := sch.LookUpField(name); field != nil && field.DBName != "" {
				visible[field.DBName] = field
				break
			}
		}
	}
}

var nullTimeType = reflect.TypeOf(sql.NullTime{})

// opsFor is the operations a column's type allows; nil for JSON, arrays, maps and other structs.
func opsFor(field *schema.Field) []Op {
	t := field.FieldType
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	dataType := strings.ToLower(string(field.DataType))
	if strings.Contains(dataType, "json") {
		return nil
	}
	switch {
	case t == timeType || t == nullTimeType:
		return []Op{Eq, Gt, Gte, Lt, Lte, Btwn}
	case t.Kind() == reflect.String || t == nullStringType:
		return []Op{Eq, Neq, In, Nin, Like, Ilike}
	case t.Kind() == reflect.Bool:
		return []Op{Eq}
	}
	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return []Op{Eq, Neq, In, Nin, Gt, Gte, Lt, Lte, Btwn}
	default:
		return nil
	}
}

func opNames(ops []Op) []string {
	out := make([]string, len(ops))
	for i, op := range ops {
		out[i] = string(op)
	}
	return out
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// keys returns m's keys sorted, so errors name the same key on every run.
func keys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

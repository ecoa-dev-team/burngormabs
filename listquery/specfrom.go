package listquery

import (
	"database/sql/driver"
	"encoding"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"unicode"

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

// SpecFrom builds a Spec for List from the model a list reads and the DTO it answers with: every model
// column that the DTO's JSON response shows becomes a filter and a sort, with the operations its type
// allows. A caller can therefore filter on what it can already see, and nothing else: a column the
// response leaves out (credentials, internal state) is never filterable, and a new column becomes
// filterable only once the response shows it.
//
// The response's keys are worked out with encoding/json's rules (json tags, embedded structs, the
// shallowest field of a name winning, ambiguous names dropped). A key matches a model column only by
// being exactly its column name, or through a `listquery:"column"` tag naming one; `listquery:"-"`
// leaves a field out. A DTO with its own MarshalJSON or MarshalText is refused: its output cannot be
// known. Parameter names are the column names. Operations follow the column's type, and its declared
// database type when the model gives one (`gorm:"type:..."`):
//   - text: eq, neq, in, nin, like, ilike
//   - numbers: eq, neq, in, nin, gt, gte, lt, lte, btwn
//   - dates and times: eq, gt, gte, lt, lte, btwn
//   - booleans: eq
//   - anything else (JSON, arrays, maps, structs, uuid, enums, types with their own driver.Valuer):
//     none, neither filterable nor sortable
//
// The result is checked with Validate. It is for List on tables that stay small: its sorts are not
// checked as NOT NULL, so ListKeyset refuses it; for large tables write the Spec by hand and check it
// with ValidateIndexes.
func SpecFrom(db *gorm.DB, model, dto any, d Defaults) (Spec, error) {
	sch, err := parseSchema(db, model)
	if err != nil {
		return Spec{}, err
	}
	dtoType := reflect.TypeOf(dto)
	for dtoType != nil {
		if marshalsItself(dtoType) {
			return Spec{}, fmt.Errorf("listquery: %s has its own MarshalJSON or MarshalText (perhaps from an "+
				"embedded type), so the columns its response shows cannot be known; write the Spec by hand",
				dtoType)
		}
		if dtoType.Kind() != reflect.Pointer && dtoType.Kind() != reflect.Slice {
			break
		}
		dtoType = dtoType.Elem()
	}
	if dtoType == nil || dtoType.Kind() != reflect.Struct {
		return Spec{}, fmt.Errorf("listquery: SpecFrom needs a struct DTO, got %T", dto)
	}
	visible, err := responseColumns(sch, dtoType)
	if err != nil {
		return Spec{}, err
	}

	for _, column := range append(append(append([]string{}, d.Only...), d.Exclude...), keys(d.Ops)...) {
		if visible[column] == nil {
			return Spec{}, fmt.Errorf("listquery: %q in Defaults is not a column of %s shown by %s",
				column, sch.Name, dtoType.Name())
		}
	}
	keep := func(column string) bool {
		return (len(d.Only) == 0 || contains(d.Only, column)) && !contains(d.Exclude, column)
	}
	for _, column := range keys(d.Ops) {
		if !keep(column) {
			return Spec{}, fmt.Errorf("listquery: Defaults.Ops names %q, which Only or Exclude leaves out", column)
		}
		allowed := opsFor(visible[column])
		if allowed == nil {
			return Spec{}, fmt.Errorf("listquery: Defaults.Ops names %q, which its type makes neither filterable "+
				"nor sortable", column)
		}
		for _, op := range d.Ops[column] {
			if !slices.Contains(allowed, op) {
				return Spec{}, fmt.Errorf("listquery: Defaults.Ops gives %q %s, which its type does not allow", column, op)
			}
		}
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
	// The default order is part of the response too: it may only use columns the spec can sort by.
	for _, s := range d.DefaultSort {
		if _, ok := spec.Sorts[s.Column]; !ok {
			return Spec{}, fmt.Errorf("listquery: DefaultSort column %q is not a sortable column of %s shown by %s",
				s.Column, sch.Name, dtoType.Name())
		}
	}
	if err := spec.validate(sch); err != nil {
		return Spec{}, err
	}
	return spec, nil
}

var (
	jsonMarshalerType = reflect.TypeOf((*json.Marshaler)(nil)).Elem()
	textMarshalerType = reflect.TypeOf((*encoding.TextMarshaler)(nil)).Elem()
	valuerType        = reflect.TypeOf((*driver.Valuer)(nil)).Elem()
)

func marshalsItself(t reflect.Type) bool {
	for _, m := range []reflect.Type{jsonMarshalerType, textMarshalerType} {
		if t.Implements(m) || reflect.PointerTo(t).Implements(m) {
			return true
		}
	}
	return false
}

// responseColumns maps each key of the DTO's JSON response that shows a model column to that column.
func responseColumns(sch *schema.Schema, dtoType reflect.Type) (map[string]*schema.Field, error) {
	visible := map[string]*schema.Field{}
	for _, f := range jsonFields(dtoType) {
		if f.listquery == "-" {
			continue // in the response (so it still hides deeper fields of its name), but opted out
		}
		column := f.name
		if f.listquery != "" {
			column = f.listquery
		}
		field := sch.FieldsByDBName[column]
		if field != nil && !field.Readable {
			field = nil // GORM never reads it (gorm:"-", "-:all", "<-"): not a column the list shows
		}
		if field == nil {
			if f.listquery != "" {
				return nil, fmt.Errorf("listquery: %s.%s has listquery:%q, which is not a column of %s",
					dtoType.Name(), f.goName, f.listquery, sch.Name)
			}
			continue // computed, or shown under its own name: not a column
		}
		visible[field.DBName] = field
	}
	return visible, nil
}

// jsonField is one key of a struct's JSON encoding.
type jsonField struct {
	name      string // the key in the JSON response
	goName    string
	listquery string // the listquery tag
	depth     int    // how deep in embedded structs
	tagged    bool   // the key comes from a json tag
}

// jsonFields returns the keys encoding/json writes for t, following its rules (typeFields in
// encoding/json): exported fields; json:"-" leaves a field out (json:"-," names it "-"); an embedded
// struct, or pointer to one, without a json name has its fields promoted; of the fields that share a
// key, the shallowest wins, then the one named by a tag, and if that leaves several, none is written.
func jsonFields(t reflect.Type) []jsonField {
	type level struct {
		typ   reflect.Type
		depth int
	}
	var all []jsonField
	visited := map[reflect.Type]bool{}
	next := []level{{t, 0}}
	// count is how often each type was embedded at the level being walked: a type embedded twice at
	// one depth has its fields written twice there, so they cancel out (as in encoding/json).
	var count map[reflect.Type]int
	nextCount := map[reflect.Type]int{t: 1}
	for len(next) > 0 {
		current := next
		next = nil
		count, nextCount = nextCount, map[reflect.Type]int{}
		for _, l := range current {
			if visited[l.typ] {
				continue // a type embedded in itself, directly or not, is walked once
			}
			visited[l.typ] = true
			for i := range l.typ.NumField() {
				sf := l.typ.Field(i)
				ft := sf.Type
				if ft.Name() == "" && ft.Kind() == reflect.Pointer {
					ft = ft.Elem()
				}
				if sf.Anonymous {
					if !sf.IsExported() && ft.Kind() != reflect.Struct {
						continue
					}
				} else if !sf.IsExported() {
					continue
				}
				tag := sf.Tag.Get("json")
				if tag == "-" {
					continue
				}
				name, _, _ := strings.Cut(tag, ",")
				if !validJSONName(name) {
					name = "" // encoding/json ignores an invalid name and uses the Go name, untagged
				}
				if name == "" && sf.Anonymous && ft.Kind() == reflect.Struct {
					nextCount[ft]++
					if nextCount[ft] == 1 {
						next = append(next, level{ft, l.depth + 1})
					}
					continue
				}
				f := jsonField{name: name, goName: sf.Name, listquery: sf.Tag.Get("listquery"),
					depth: l.depth, tagged: name != ""}
				if f.name == "" {
					f.name = sf.Name
				}
				all = append(all, f)
				if count[l.typ] > 1 {
					all = append(all, f) // embedded more than once here: the copies cancel out
				}
			}
		}
	}

	byName := map[string][]jsonField{}
	for _, f := range all {
		byName[f.name] = append(byName[f.name], f)
	}
	out := make([]jsonField, 0, len(byName))
	for _, name := range keys(byName) {
		if f, ok := dominant(byName[name]); ok {
			out = append(out, f)
		}
	}
	return out
}

// validJSONName is encoding/json's isValidTag: the names it accepts from a json tag.
func validJSONName(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		switch {
		case strings.ContainsRune("!#$%&()*+-./:;<=>?@[]^_{|}~ ", c):
		case !unicode.IsLetter(c) && !unicode.IsDigit(c):
			return false
		}
	}
	return true
}

// dominant is encoding/json's choice among fields sharing a key: the shallowest; at the same depth the
// only tagged one; otherwise none.
func dominant(fields []jsonField) (jsonField, bool) {
	depth := fields[0].depth
	for _, f := range fields {
		depth = min(depth, f.depth)
	}
	var shallow, tagged []jsonField
	for _, f := range fields {
		if f.depth == depth {
			shallow = append(shallow, f)
			if f.tagged {
				tagged = append(tagged, f)
			}
		}
	}
	switch {
	case len(shallow) == 1:
		return shallow[0], true
	case len(tagged) == 1:
		return tagged[0], true
	default:
		return jsonField{}, false
	}
}

// Declared database types (`gorm:"type:..."`), by their first word, that each kind of operation suits.
var (
	textColumnTypes   = setOf("varchar", "character", "char", "text", "citext", "nvarchar", "nchar", "string", "tinytext", "mediumtext", "longtext", "clob")
	numberColumnTypes = setOf("int", "integer", "smallint", "bigint", "tinyint", "mediumint", "int2", "int4", "int8", "serial", "smallserial", "bigserial", "numeric", "decimal", "real", "double", "float", "float4", "float8", "uint")
	timeColumnTypes   = setOf("time", "timestamp", "timestamptz", "date", "datetime")
	boolColumnTypes   = setOf("bool", "boolean")
)

func setOf(names ...string) map[string]bool {
	out := make(map[string]bool, len(names))
	for _, n := range names {
		out[n] = true
	}
	return out
}

// declaredAs reports whether the column's database type, as the model gives it, is one of names. A
// type GORM chose from the Go type alone is accepted; one written in a type tag must be listed, and an
// array type ("text[]") never is.
func declaredAs(field *schema.Field, names map[string]bool) bool {
	dataType := declaredDBType(field)
	if dataType == "" {
		return true
	}
	if strings.Contains(dataType, "[") {
		return false
	}
	return names[declaredBase(dataType)]
}

// declaredBase is a declared database type's first word: "varchar" for "varchar(32)", "double" for
// "double precision".
func declaredBase(dataType string) string {
	base := strings.FieldsFunc(strings.ToLower(dataType), func(r rune) bool { return r == '(' || r == ' ' })
	if len(base) == 0 {
		return ""
	}
	return base[0]
}

// gormDBDataTyper is a type that tells GORM its database type per dialect (an enum, say): what its
// column really holds is not known here.
type gormDBDataTyper interface {
	GormDBDataType(*gorm.DB, *schema.Field) string
}

// opsFor is the operations a column's type allows; nil when it is neither filterable nor sortable.
func opsFor(field *schema.Field) []Op {
	t := field.FieldType
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if strings.Contains(strings.ToLower(string(field.DataType)), "json") || field.Serializer != nil {
		return nil // the column holds the encoded value, not what a filter value would be compared as
	}
	dbTyper := reflect.TypeOf((*gormDBDataTyper)(nil)).Elem()
	if t.Implements(dbTyper) || reflect.PointerTo(t).Implements(dbTyper) {
		return nil
	}
	switch {
	case t == timeType || t == nullTimeType:
		if declaredAs(field, timeColumnTypes) {
			return []Op{Eq, Gt, Gte, Lt, Lte, Btwn}
		}
		return nil
	case t == nullStringType:
		if declaredAs(field, textColumnTypes) {
			return []Op{Eq, Neq, In, Nin, Like, Ilike}
		}
		return nil
	case t.Implements(valuerType) || reflect.PointerTo(t).Implements(valuerType):
		return nil // converts itself for the database: its Go kind says nothing about the column
	}
	switch t.Kind() {
	case reflect.String:
		if declaredAs(field, textColumnTypes) {
			return []Op{Eq, Neq, In, Nin, Like, Ilike}
		}
	case reflect.Bool:
		if declaredAs(field, boolColumnTypes) {
			return []Op{Eq}
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		if declaredAs(field, numberColumnTypes) {
			return []Op{Eq, Neq, In, Nin, Gt, Gte, Lt, Lte, Btwn}
		}
	}
	return nil
}

func contains(list []string, s string) bool {
	return slices.Contains(list, s)
}

// keys returns m's keys sorted, so errors name the same key on every run.
func keys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

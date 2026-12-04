package listquery

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

// likeEscaper escapes LIKE wildcards in a value, so a filter value is matched literally.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// modelOf is what the query reads from: the caller's Model when the base query set one (so out can
// be a DTO or projection), otherwise out itself.
func modelOf(db *gorm.DB, out any) any {
	if db.Statement != nil && db.Statement.Model != nil {
		return db.Statement.Model
	}
	return out
}

// schemaOf parses the schema of the model the query reads from.
func schemaOf(db *gorm.DB, out any) (*schema.Schema, error) {
	return parseSchema(db, modelOf(db, out))
}

func parseSchema(db *gorm.DB, value any) (*schema.Schema, error) {
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(value); err != nil {
		return nil, fmt.Errorf("listquery: %w", err)
	}
	return stmt.Schema, nil
}

// typeValues converts each filter value to the Go type of its model field (time, number, bool), so it
// compares with the column the same way on every database and a malformed value is a 400, not a
// database error. Columns that are not fields of the model keep their text value.
func (q *Query) typeValues(sch *schema.Schema) error {
	for i, c := range q.filter {
		field := sch.LookUpField(c.column)
		if field == nil || c.op == Like || c.op == Ilike {
			continue
		}
		typed := make([]any, len(c.values))
		for j, raw := range c.values {
			v, err := typedValue(field, raw)
			if err != nil {
				return invalid(string(c.op)+"__"+c.param, "%q is not a valid %s", raw, friendlyType(field.FieldType))
			}
			typed[j] = v
		}
		q.filter[i].typed = typed
	}
	return nil
}

var timeLayouts = []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02"}

var (
	timeType     = reflect.TypeOf(time.Time{})
	nullTimeType = reflect.TypeOf(sql.NullTime{})
)

// typedValue converts raw to the field's Go type, refusing a value its column cannot hold: numbers
// are bounded by the Go type and by the declared column type (a Go int stored as integer holds 32 bits;
// a uint stops at the signed maximum unless the column is declared unsigned, as only MySQL allows;
// numeric(p,s) holds p-s digits before the point), and NaN and infinities are refused.
func typedValue(field *schema.Field, raw string) (any, error) {
	t := field.FieldType
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == timeType || t == nullTimeType {
		for _, layout := range timeLayouts {
			if v, err := time.Parse(layout, raw); err == nil {
				// UTC, so it compares the same way whatever offset the caller wrote, on every database.
				return v.UTC(), nil
			}
		}
		return nil, errBadValue
	}
	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v, err := strconv.ParseInt(raw, 10, min(t.Bits(), declaredIntBits(field)))
		if err != nil {
			return nil, err
		}
		return v, withinDecimalInt(field, magnitude(v))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		bits := declaredIntBits(field)
		if !strings.Contains(declaredDBType(field), "unsigned") {
			bits-- // a signed column (Postgres has no unsigned ones) holds one bit less
		}
		v, err := strconv.ParseUint(raw, 10, min(t.Bits(), bits))
		if err != nil {
			return nil, err
		}
		return v, withinDecimalInt(field, v)
	case reflect.Float32, reflect.Float64:
		v, err := strconv.ParseFloat(raw, t.Bits())
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, errBadValue
		}
		return v, withinDecimal(field, v)
	case reflect.Bool:
		return strconv.ParseBool(raw)
	default:
		return raw, nil
	}
}

// declaredIntBits is the size of a declared integer column type; 64 when none is declared.
func declaredIntBits(field *schema.Field) int {
	switch declaredBase(declaredDBType(field)) {
	case "tinyint":
		return 8
	case "smallint", "int2", "smallserial":
		return 16
	case "int", "integer", "int4", "serial", "mediumint":
		return 32
	default:
		return 64
	}
}

// withinDecimal refuses a value too large for a declared numeric(p,s) or decimal(p,s) column.
// declaredDBType is the database type the model declares for a column, lower-cased: its type tag, or
// a type GORM took from the field's type (GormDataType). It is "" when GORM chose the type from the Go
// kind alone; GORM then reports a generic name ("int", "string") that must not be read as a declared
// type ("int" is 32 bits in SQL, but an untagged Go int is a 64-bit column).
func declaredDBType(field *schema.Field) string {
	dataType := strings.ToLower(strings.TrimSpace(string(field.DataType)))
	if field.TagSettings["TYPE"] == "" {
		switch schema.DataType(dataType) {
		case "", schema.String, schema.Int, schema.Uint, schema.Float, schema.Bool, schema.Time, schema.Bytes:
			return ""
		}
	}
	return dataType
}

// decimalDigits is how many digits a declared numeric(p,s) or decimal(p,s) column holds before the
// point (p-s); ok is false when the column has no such bound.
func decimalDigits(field *schema.Field) (digits int, ok bool) {
	dataType := declaredDBType(field)
	base := declaredBase(dataType)
	if base != "numeric" && base != "decimal" {
		return 0, false
	}
	open := strings.Index(dataType, "(")
	end := strings.Index(dataType, ")")
	if open < 0 || end < open {
		return 0, false // no precision: unbounded
	}
	precision, scale, _ := strings.Cut(dataType[open+1:end], ",")
	p, err := strconv.Atoi(strings.TrimSpace(precision))
	if err != nil {
		return 0, false
	}
	s, _ := strconv.Atoi(strings.TrimSpace(scale))
	return p - s, true
}

// withinDecimal refuses a float too large for a declared numeric(p,s) or decimal(p,s) column.
func withinDecimal(field *schema.Field, v float64) error {
	if digits, ok := decimalDigits(field); ok && math.Abs(v) >= math.Pow10(digits) {
		return errBadValue
	}
	return nil
}

// withinDecimalInt is withinDecimal for whole numbers, compared exactly (a float64 cannot hold every
// 64-bit integer). magnitude is the value without its sign.
func withinDecimalInt(field *schema.Field, magnitude uint64) error {
	digits, ok := decimalDigits(field)
	if !ok || digits >= 20 { // 10^20 is above every uint64
		return nil
	}
	limit := uint64(1)
	for range max(digits, 0) {
		limit *= 10
	}
	if digits < 0 || magnitude >= limit {
		return errBadValue
	}
	return nil
}

// magnitude is |v| as a uint64, exact for math.MinInt64 too.
func magnitude(v int64) uint64 {
	if v < 0 {
		return uint64(^v) + 1
	}
	return uint64(v)
}

// friendlyType names a field type for API clients.
func friendlyType(t reflect.Type) string {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == timeType || t == nullTimeType {
		return "date/time (RFC 3339 or YYYY-MM-DD)"
	}
	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "whole number in range"
	case reflect.Float32, reflect.Float64:
		return "number in range"
	case reflect.Bool:
		return "true/false"
	default:
		return "value"
	}
}

var errBadValue = errors.New("bad value")

// Where applies the query's filters to db. Columns come from the Spec; values are bound.
func (q *Query) Where(db *gorm.DB) *gorm.DB {
	for _, c := range q.filter {
		db = db.Where(c.expression())
	}
	return db
}

func (c condition) expression() clause.Expression {
	col := clause.Column{Name: c.column}
	values := c.typed
	if values == nil {
		values = toAny(c.values)
	}
	switch c.op {
	case Neq:
		return clause.Neq{Column: col, Value: values[0]}
	case In:
		return clause.IN{Column: col, Values: values}
	case Nin:
		return clause.Not(clause.IN{Column: col, Values: values})
	case Gt:
		return clause.Gt{Column: col, Value: values[0]}
	case Gte:
		return clause.Gte{Column: col, Value: values[0]}
	case Lt:
		return clause.Lt{Column: col, Value: values[0]}
	case Lte:
		return clause.Lte{Column: col, Value: values[0]}
	case Like:
		return clause.Expr{SQL: `? LIKE ? ESCAPE '\'`, Vars: []any{col, "%" + likeEscaper.Replace(c.values[0]) + "%"}}
	case Ilike:
		return clause.Expr{SQL: `LOWER(?) LIKE LOWER(?) ESCAPE '\'`,
			Vars: []any{col, "%" + likeEscaper.Replace(c.values[0]) + "%"}}
	case Btwn:
		return clause.And(clause.Gte{Column: col, Value: values[0]}, clause.Lt{Column: col, Value: values[1]})
	default: // Eq
		return clause.Eq{Column: col, Value: values[0]}
	}
}

func toAny(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

func (q *Query) orderBy() clause.OrderBy {
	columns := make([]clause.OrderByColumn, len(q.Sorts))
	for i, s := range q.Sorts {
		columns[i] = clause.OrderByColumn{Column: clause.Column{Name: s.Column}, Desc: s.Desc}
	}
	return clause.OrderBy{Columns: columns}
}

// List runs an offset-paged list: it fills out (a pointer to a slice of models) with one page and
// returns the total count of rows matching the filters. db is the caller's base query, already
// scoped (e.g. to a country) and with a context.
func List(ctx context.Context, db *gorm.DB, spec Spec, params url.Values, out any) (int64, error) {
	q, err := Parse(spec, params)
	if err != nil {
		return 0, err
	}
	if q.After != "" {
		return 0, invalid(ParamAfter, "this list pages by page and size")
	}
	sch, err := schemaOf(db, out)
	if err != nil {
		return 0, err
	}
	if err := spec.validate(sch); err != nil {
		return 0, err
	}
	if err := q.typeValues(sch); err != nil {
		return 0, err
	}
	base := q.Where(db.WithContext(ctx).Model(modelOf(db, out)))
	var count int64
	if err := base.Session(&gorm.Session{}).Count(&count).Error; err != nil {
		return 0, err
	}
	err = base.Session(&gorm.Session{}).Clauses(q.orderBy()).
		Offset((q.Page - 1) * q.Size).Limit(q.Size).Find(out).Error
	return count, err
}

// ListKeyset runs a cursor-paged list: it fills out with up to size rows after the cursor in the
// after parameter and returns the cursor of the next page ("" when there is none). There is no
// count, so each page costs the same however deep it is. Use an index on the sort columns.
func ListKeyset(ctx context.Context, db *gorm.DB, spec Spec, params url.Values, out any) (string, error) {
	q, err := Parse(spec, params)
	if err != nil {
		return "", err
	}
	if params.Get(ParamPage) != "" {
		return "", invalid(ParamPage, "this list pages by cursor (after)")
	}
	if _, ordered := db.Statement.Clauses["ORDER BY"]; ordered {
		// The cursor condition assumes the rows come in exactly the spec's order.
		return "", errors.New("listquery: ListKeyset needs a base query without ORDER BY")
	}
	sch, err := schemaOf(db, out)
	if err != nil {
		return "", err
	}
	// The model decides nullability and uniqueness; the rows read into out (possibly a DTO) carry
	// the cursor values.
	if err := spec.validateKeyset(sch); err != nil {
		return "", err
	}
	if err := q.typeValues(sch); err != nil {
		return "", err
	}
	outSch, err := parseSchema(db, out)
	if err != nil {
		return "", err
	}
	fields, err := sortFields(outSch, q.Sorts)
	if err != nil {
		return "", err
	}
	fingerprint := q.fingerprint()
	query := q.Where(db.WithContext(ctx).Model(modelOf(db, out)))
	if q.After != "" {
		after, err := decodeCursor(q.After, fingerprint, fields)
		if err != nil {
			return "", err
		}
		query = query.Where(afterCondition(q.Sorts, after))
	}
	if err := query.Clauses(q.orderBy()).Limit(q.Size + 1).Find(out).Error; err != nil {
		return "", err
	}
	rows := reflect.ValueOf(out).Elem()
	if rows.Len() <= q.Size {
		return "", nil
	}
	rows.Set(rows.Slice(0, q.Size))
	return encodeCursor(ctx, rows.Index(q.Size-1), fingerprint, fields)
}

// sortFields finds the field behind each sort column in out's schema, to read cursor values from rows.
func sortFields(sch *schema.Schema, sorts []Sort) ([]*schema.Field, error) {
	fields := make([]*schema.Field, len(sorts))
	for i, s := range sorts {
		field := sch.LookUpField(s.Column)
		if field == nil {
			return nil, fmt.Errorf("listquery: sort column %q is not a field of %s", s.Column, sch.Name)
		}
		fields[i] = field
	}
	return fields, nil
}

// nullable reports a Go type that can hold NULL: a pointer, or sql.NullTime and the like.
func nullable(field *schema.Field) bool {
	t := field.FieldType
	if t.Kind() == reflect.Pointer {
		return true
	}
	_, isValuer := reflect.New(t).Interface().(interface{ Value() (driver.Value, error) })
	return isValuer && strings.HasPrefix(t.Name(), "Null") // sql.NullTime, sql.NullInt64, ...
}

// afterCondition is "the row comes after the cursor" for any mix of directions:
// (c1 > v1) OR (c1 = v1 AND c2 > v2) OR ..., with < for descending columns. The OR alone gives the
// database no range to scan, so it is led by c1 >= v1 (<= when descending), which it implies and
// which an index on the sort columns can seek to.
func afterCondition(sorts []Sort, values []any) clause.Expression {
	ors := make([]clause.Expression, 0, len(sorts))
	for i, s := range sorts {
		ands := make([]clause.Expression, 0, i+1)
		for j := 0; j < i; j++ {
			ands = append(ands, clause.Eq{Column: clause.Column{Name: sorts[j].Column}, Value: values[j]})
		}
		col := clause.Column{Name: s.Column}
		if s.Desc {
			ands = append(ands, clause.Lt{Column: col, Value: values[i]})
		} else {
			ands = append(ands, clause.Gt{Column: col, Value: values[i]})
		}
		ors = append(ors, clause.And(ands...))
	}
	if len(sorts) == 1 {
		return ors[0]
	}
	lead := clause.Column{Name: sorts[0].Column}
	var bound clause.Expression = clause.Gte{Column: lead, Value: values[0]}
	if sorts[0].Desc {
		bound = clause.Lte{Column: lead, Value: values[0]}
	}
	return clause.And(bound, clause.Or(ors...))
}

var errBadCursor = errors.New("not a cursor from this list")

// fingerprint ties a cursor to the sort and filters it was made with: a cursor sent with another
// orderby or other filters is refused instead of returning a page that is not a continuation.
func (q *Query) fingerprint() string {
	h := sha256.New()
	for _, s := range q.Sorts {
		_, _ = fmt.Fprintf(h, "s|%s|%t;", s.Column, s.Desc)
	}
	conds := make([]string, 0, len(q.filter))
	for _, c := range q.filter {
		conds = append(conds, fmt.Sprintf("f|%s|%s|%s", c.column, c.op, strings.Join(c.values, ",")))
	}
	sort.Strings(conds)
	_, _ = h.Write([]byte(strings.Join(conds, ";")))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil)[:16])
}

type cursorBody struct {
	Fingerprint string            `json:"f"`
	Values      []json.RawMessage `json:"v"`
}

func encodeCursor(ctx context.Context, row reflect.Value, fingerprint string, fields []*schema.Field) (string, error) {
	body := cursorBody{Fingerprint: fingerprint, Values: make([]json.RawMessage, len(fields))}
	for i, f := range fields {
		v, _ := f.ValueOf(ctx, row)
		raw, err := json.Marshal(v)
		if err != nil {
			return "", fmt.Errorf("listquery: cursor: %w", err)
		}
		body.Values[i] = raw
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("listquery: cursor: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// decodeCursor reads a cursor back into typed values (a time stays a time, in UTC), so they compare
// with the column the same way on every database.
func decodeCursor(cursor, fingerprint string, fields []*schema.Field) ([]any, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return nil, invalid(ParamAfter, "%v", errBadCursor)
	}
	var body cursorBody
	if err := json.Unmarshal(raw, &body); err != nil || body.Fingerprint != fingerprint ||
		len(body.Values) != len(fields) {
		return nil, invalid(ParamAfter, "%v (sort and filters must match the page it came from)", errBadCursor)
	}
	values := make([]any, len(fields))
	for i, f := range fields {
		typed := reflect.New(f.FieldType)
		if err := json.Unmarshal(body.Values[i], typed.Interface()); err != nil {
			return nil, invalid(ParamAfter, "%v", errBadCursor)
		}
		value := typed.Elem().Interface()
		switch tm := value.(type) {
		case time.Time:
			value = tm.UTC()
		case *time.Time:
			if tm == nil {
				return nil, invalid(ParamAfter, "%v", errBadCursor)
			}
			value = tm.UTC()
		}
		values[i] = value
	}
	return values, nil
}

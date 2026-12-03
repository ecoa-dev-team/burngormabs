// Package listquery builds list queries from request parameters safely.
//
// It keeps the op__column filters, page/size paging and {count, data} responses of burngormabs, but
// every column comes from a Spec the endpoint declares, never from the request: filters and sorts
// outside the Spec are refused, values are always bound parameters, and paging is validated instead
// of silently replaced. Two modes:
//
//   - List: offset paging with a total count, for tables that stay small (configs, audits, uploads).
//   - ListKeyset: cursor paging without a count, for tables that grow without limit; each page costs
//     the same however deep it is.
package listquery

import (
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// Op is a filter operation, used in parameters as op__name (e.g. eq__status).
type Op string

// Supported operations.
const (
	Eq    Op = "eq"
	Neq   Op = "neq"
	In    Op = "in"  // comma-separated values
	Nin   Op = "nin" // comma-separated values
	Gt    Op = "gt"
	Gte   Op = "gte"
	Lt    Op = "lt"
	Lte   Op = "lte"
	Like  Op = "like"  // contains, case-sensitive on Postgres
	Ilike Op = "ilike" // contains, case-insensitive everywhere
	Btwn  Op = "btwn"  // "from,to": from inclusive, to exclusive
)

// Reserved query parameters.
const (
	ParamPage    = "page"
	ParamSize    = "size"
	ParamOrderBy = "orderby"
	ParamAfter   = "after"
)

// Limits shared by every endpoint.
const (
	// MaxOffset caps (page-1)*size: deeper pages should use ListKeyset.
	MaxOffset = 1_000_000
	// MaxListValues caps the values of an in/nin filter.
	MaxListValues = 200
	// MaxValueLength caps one filter value.
	MaxValueLength = 256
)

// Filter is one filterable parameter: the column it reads and the operations allowed on it.
type Filter struct {
	Column string
	Ops    []Op
}

// Sort is one sort column and its direction.
type Sort struct {
	Column string
	Desc   bool
}

// Spec is what an endpoint allows. Parameter names (keys) are what callers send; columns are what
// the query uses, so an endpoint can expose a column under a friendlier name or not at all.
type Spec struct {
	// Filters by parameter name, e.g. "status" allows eq__status / in__status.
	Filters map[string]Filter
	// Sorts by parameter name, usable in orderby=name or orderby=-name (descending).
	Sorts map[string]string
	// DefaultSort applies when orderby is absent. Its last column must be unique (usually the
	// primary key): it is always appended as a tie-breaker so pages never overlap or skip rows.
	DefaultSort []Sort
	// DefaultSize and MaxSize bound the page size.
	DefaultSize int
	MaxSize     int
}

// ValidationError is a refused parameter. Callers answer 400 with it.
type ValidationError struct {
	Param   string
	Message string
}

func (e *ValidationError) Error() string { return e.Param + ": " + e.Message }

func invalid(param, format string, args ...any) error {
	return &ValidationError{Param: param, Message: fmt.Sprintf(format, args...)}
}

// IsValidationError reports whether err is a refused parameter.
func IsValidationError(err error) bool {
	var v *ValidationError
	return errors.As(err, &v)
}

// condition is one validated filter.
type condition struct {
	param  string // the parameter name after op__
	column string
	op     Op
	values []string
	typed  []any // values converted to the model field's type, when known
}

// Query is a request validated against a Spec.
type Query struct {
	Page   int
	Size   int
	Sorts  []Sort
	After  string
	filter []condition
}

// Parse validates request parameters against spec. Parameters without "__" that are not reserved are
// left to the endpoint (e.g. a path-like country_iso it applies itself); any op__name parameter must
// be allowed by spec.
func Parse(spec Spec, params url.Values) (*Query, error) {
	if err := spec.check(); err != nil {
		return nil, err
	}
	for _, name := range []string{ParamPage, ParamSize, ParamOrderBy, ParamAfter} {
		if len(params[name]) > 1 {
			return nil, invalid(name, "give it once")
		}
	}
	q := &Query{Page: 1, Size: spec.DefaultSize}
	var err error
	if q.Page, err = intParam(params, ParamPage, 1); err != nil {
		return nil, err
	}
	if q.Page < 1 {
		return nil, invalid(ParamPage, "must be 1 or more")
	}
	if q.Size, err = intParam(params, ParamSize, spec.DefaultSize); err != nil {
		return nil, err
	}
	if q.Size < 1 || q.Size > spec.MaxSize {
		return nil, invalid(ParamSize, "must be 1-%d", spec.MaxSize)
	}
	if (q.Page - 1) > MaxOffset/q.Size {
		return nil, invalid(ParamPage, "too deep (offset above %d); use the cursor instead", MaxOffset)
	}
	if q.Sorts, err = parseSorts(spec, params.Get(ParamOrderBy)); err != nil {
		return nil, err
	}
	q.After = strings.TrimSpace(params.Get(ParamAfter))
	// In name order, so the SQL and the first error reported are the same on every run.
	names := make([]string, 0, len(params))
	for name := range params {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		op, key, ok := strings.Cut(name, "__")
		if !ok {
			continue
		}
		cond, err := parseCondition(spec, name, Op(op), key, params[name])
		if err != nil {
			return nil, err
		}
		q.filter = append(q.filter, cond)
	}
	return q, nil
}

func (s Spec) check() error {
	if s.DefaultSize < 1 || s.MaxSize < s.DefaultSize {
		return errors.New("listquery: spec needs 1 <= DefaultSize <= MaxSize")
	}
	if len(s.DefaultSort) == 0 {
		return errors.New("listquery: spec needs a DefaultSort ending in a unique column")
	}
	return nil
}

func intParam(params url.Values, name string, fallback int) (int, error) {
	raw := strings.TrimSpace(params.Get(name))
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, invalid(name, "must be a whole number")
	}
	return n, nil
}

func parseSorts(spec Spec, raw string) ([]Sort, error) {
	sorts := []Sort{}
	if strings.TrimSpace(raw) != "" {
		for _, part := range strings.Split(raw, ",") {
			part = strings.TrimSpace(part)
			desc := strings.HasPrefix(part, "-")
			column, ok := spec.Sorts[strings.TrimPrefix(part, "-")]
			if !ok {
				return nil, invalid(ParamOrderBy, "cannot sort by %q", part)
			}
			sorts = append(sorts, Sort{Column: column, Desc: desc})
		}
	} else {
		sorts = append(sorts, spec.DefaultSort...)
	}
	// The default sort's last column is unique: always end on it so the order is total.
	tie := spec.DefaultSort[len(spec.DefaultSort)-1]
	for _, s := range sorts {
		if s.Column == tie.Column {
			return sorts, nil
		}
	}
	return append(sorts, tie), nil
}

func parseCondition(spec Spec, param string, op Op, key string, values []string) (condition, error) {
	filter, ok := spec.Filters[key]
	if !ok {
		return condition{}, invalid(param, "cannot filter by %q", key)
	}
	allowed := false
	for _, o := range filter.Ops {
		allowed = allowed || o == op
	}
	if !allowed {
		return condition{}, invalid(param, "%q is not allowed on %q", op, key)
	}
	if len(values) != 1 {
		return condition{}, invalid(param, "give it once")
	}
	value := strings.TrimSpace(values[0])
	cond := condition{param: key, column: filter.Column, op: op, values: []string{value}}
	switch op {
	case In, Nin:
		cond.values = splitTrimmed(value)
		if len(cond.values) > MaxListValues {
			return condition{}, invalid(param, "at most %d values", MaxListValues)
		}
	case Btwn:
		cond.values = splitTrimmed(value)
		if len(cond.values) != 2 {
			return condition{}, invalid(param, "needs two values: from,to")
		}
	}
	for _, v := range cond.values {
		if v == "" && op != Eq && op != Neq {
			return condition{}, invalid(param, "values cannot be empty")
		}
		if len(v) > MaxValueLength {
			return condition{}, invalid(param, "values are at most %d characters", MaxValueLength)
		}
	}
	return cond, nil
}

// splitTrimmed splits comma-separated values, trimming each the same way single values are.
func splitTrimmed(value string) []string {
	parts := strings.Split(value, ",")
	for i, p := range parts {
		parts[i] = strings.TrimSpace(p)
	}
	return parts
}

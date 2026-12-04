package listquery

import (
	"errors"
	"fmt"
	"sort"

	"gorm.io/gorm"
)

// ValidateIndexes checks, on Postgres, that every column the spec filters or sorts by can be served
// by an index of table, so no request can make the database read the whole table. Use it at startup
// for large tables (payouts, transactions, outbox), whose specs should be written by hand.
//
// A column counts as indexed when it is the first column of a valid, non-partial index, or follows
// only scope columns in one: scope are the columns the endpoint's base query always fixes with
// equality (e.g. "country"), so an index on (country, created_at) serves a sort by created_at. Sorts
// and range filters need a btree; equality filters may use a hash index. like, ilike, neq and nin
// filters are refused: they match most of a table, so no index narrows them.
//
// table is read as Postgres reads a name (to_regclass): it may be schema-qualified, and a mixed-case
// name must be given in double quotes. On other databases (SQLite in tests) it checks nothing and
// returns nil.
func (s Spec) ValidateIndexes(db *gorm.DB, table string, scope ...string) error {
	if db.Name() != "postgres" {
		return nil
	}
	var exists bool
	if err := db.Raw("SELECT to_regclass(?) IS NOT NULL", table).Scan(&exists).Error; err != nil {
		return fmt.Errorf("listquery: %w", err)
	}
	if !exists {
		return fmt.Errorf("listquery: table %q not found", table)
	}
	indexes, err := indexColumns(db, table)
	if err != nil {
		return err
	}
	scoped := map[string]bool{}
	for _, c := range scope {
		scoped[c] = true
	}
	// covered: an index (a btree, when ordered is needed) has column first, or after scope columns.
	covered := func(column string, ordered bool) bool {
		for _, idx := range indexes {
			if ordered && !idx.ordered {
				continue
			}
			cols := idx.columns
			j := 0
			for j < len(cols) && scoped[cols[j]] && cols[j] != column {
				j++
			}
			if j < len(cols) && cols[j] == column {
				return true
			}
		}
		return false
	}

	type requirement struct {
		what    string
		ordered bool // sorted or compared by range: needs a btree
	}
	var problems []string
	need := map[string]requirement{} // column -> its strictest use, the first in name order
	use := func(column, what string, ordered bool) {
		if r, seen := need[column]; !seen || (ordered && !r.ordered) {
			need[column] = requirement{what: what, ordered: ordered}
		}
	}
	if len(s.DefaultSort) > 0 {
		use(s.DefaultSort[0].Column, "the default sort", true)
	}
	for _, name := range keys(s.Filters) {
		f := s.Filters[name]
		unindexableOnly, reported, ranged := len(f.Ops) > 0, false, false
		for _, op := range f.Ops {
			if !unindexable(op) {
				unindexableOnly = false
				ranged = ranged || op == Gt || op == Gte || op == Lt || op == Lte || op == Btwn
				continue
			}
			if !reported {
				problems = append(problems, fmt.Sprintf("filter %q allows %s, which cannot use an index", name, op))
				reported = true
			}
		}
		if !unindexableOnly { // a filter with only such operations is already refused above
			use(f.Column, "filter "+name, ranged)
		}
	}
	for _, name := range keys(s.Sorts) {
		use(s.Sorts[name], "sort "+name, true)
	}
	for column, r := range need {
		if covered(column, r.ordered) {
			continue
		}
		kind := "index"
		if r.ordered {
			kind = "btree index" // the only kind that can return rows in order or by range
		}
		problems = append(problems, fmt.Sprintf("%s: no %s of %s starts with %q", r.what, kind, table, column))
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	errs := make([]error, len(problems))
	for i, p := range problems {
		errs[i] = errors.New("listquery: " + p)
	}
	return errors.Join(errs...)
}

// unindexable reports operations an index cannot narrow: "contains" (like, ilike) and "not" (neq,
// nin), which match most of a table and so read all of it.
func unindexable(op Op) bool {
	return op == Like || op == Ilike || op == Neq || op == Nin
}

// tableIndex is one index usable for lookups: its key columns in order, and whether it can also serve
// ORDER BY and range comparisons.
type tableIndex struct {
	columns []string
	ordered bool
}

// indexColumns returns the btree and hash indexes of table that are valid and not partial, with their
// key columns in index order. Btree is the only kind that serves ORDER BY and ranges; hash serves
// equality only; GIN, GiST, BRIN and others are left out (they do not serve these plain comparisons
// on a scalar column). INCLUDE columns are left out (they cannot be searched or sorted by). An
// expression column, or a column indexed with a non-default operator class (text_pattern_ops) or a
// collation other than the column's (COLLATE "C"), ends an index's list: plain comparisons and
// ORDER BY on the column cannot use it, so nothing from it on counts.
func indexColumns(db *gorm.DB, table string) ([]tableIndex, error) {
	type row struct {
		Index  int64
		Method string
		Column *string
	}
	var rows []row
	err := db.Raw(`SELECT i.indexrelid::bigint AS index, am.amname AS method,
			CASE WHEN oc.opcdefault AND i.indcollation[(k.ord - 1)::int] = a.attcollation
				THEN a.attname END AS column
		FROM pg_index i
		JOIN pg_class c ON c.oid = i.indexrelid
		JOIN pg_am am ON am.oid = c.relam
		CROSS JOIN LATERAL unnest(i.indkey::int2[]) WITH ORDINALITY AS k(attnum, ord)
		LEFT JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum AND k.attnum > 0
		LEFT JOIN pg_opclass oc ON oc.oid = i.indclass[(k.ord - 1)::int]
		WHERE i.indrelid = to_regclass(?) AND i.indisvalid AND i.indpred IS NULL
			AND k.ord <= i.indnkeyatts AND am.amname IN ('btree', 'hash')
		ORDER BY i.indexrelid, k.ord`, table).Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("listquery: reading indexes of %s: %w", table, err)
	}
	var out []tableIndex
	var current int64 = -1
	stopped := false
	for _, r := range rows {
		if r.Index != current {
			out = append(out, tableIndex{ordered: r.Method == "btree"})
			current, stopped = r.Index, false
		}
		if stopped || r.Column == nil {
			stopped = true
			continue
		}
		out[len(out)-1].columns = append(out[len(out)-1].columns, *r.Column)
	}
	return out, nil
}

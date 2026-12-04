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
// equality (e.g. "country"), so an index on (country, created_at) serves a sort by created_at.
// like and ilike filters are refused: "contains" cannot use a btree index.
//
// On other databases (SQLite in tests) it checks nothing and returns nil.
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
	covered := func(column string) bool {
		for _, cols := range indexes {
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

	var problems []string
	need := map[string]string{} // column -> the first thing (in name order) that uses it
	use := func(column, what string) {
		if _, seen := need[column]; !seen {
			need[column] = what
		}
	}
	if len(s.DefaultSort) > 0 {
		use(s.DefaultSort[0].Column, "the default sort")
	}
	for _, name := range keys(s.Filters) {
		f := s.Filters[name]
		textOnly, reported := len(f.Ops) > 0, false
		for _, op := range f.Ops {
			if op != Like && op != Ilike {
				textOnly = false
				continue
			}
			if !reported {
				problems = append(problems, fmt.Sprintf("filter %q allows %s, which cannot use an index", name, op))
				reported = true
			}
		}
		if !textOnly { // a like/ilike-only filter is already refused above
			use(f.Column, "filter "+name)
		}
	}
	for _, name := range keys(s.Sorts) {
		use(s.Sorts[name], "sort "+name)
	}
	for column, what := range need {
		if !covered(column) {
			problems = append(problems, fmt.Sprintf("%s: no index of %s starts with %q", what, table, column))
		}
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

// indexColumns returns the key columns of each valid, non-partial index of table, in index order.
// INCLUDE columns are left out (they cannot be searched or sorted by), and an expression column ends
// an index's list: nothing after it can be used by position.
func indexColumns(db *gorm.DB, table string) ([][]string, error) {
	type row struct {
		Index  int64
		Column *string
	}
	var rows []row
	err := db.Raw(`SELECT i.indexrelid::bigint AS index, a.attname AS column
		FROM pg_index i
		CROSS JOIN LATERAL unnest(i.indkey::int2[]) WITH ORDINALITY AS k(attnum, ord)
		LEFT JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum AND k.attnum > 0
		WHERE i.indrelid = to_regclass(?) AND i.indisvalid AND i.indpred IS NULL
			AND k.ord <= i.indnkeyatts
		ORDER BY i.indexrelid, k.ord`, table).Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("listquery: reading indexes of %s: %w", table, err)
	}
	var out [][]string
	var current int64 = -1
	stopped := false
	for _, r := range rows {
		if r.Index != current {
			out = append(out, nil)
			current, stopped = r.Index, false
		}
		if stopped || r.Column == nil {
			stopped = true
			continue
		}
		out[len(out)-1] = append(out[len(out)-1], *r.Column)
	}
	return out, nil
}

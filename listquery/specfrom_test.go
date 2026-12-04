package listquery_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ecoa-dev-team/burngormabs/listquery"
	"gorm.io/gorm"
)

// itemView is what an endpoint answers for an item: no Secret, plus a computed Label.
type itemView struct {
	ID        uint      `json:"id"`
	Status    string    `json:"status"`
	Name      string    `json:"name"`
	Amount    int       `json:"amount"`
	CreatedAt time.Time `json:"created_at"`
	Label     string    `json:"label"` // computed, not a column
}

var itemDefaults = listquery.Defaults{
	DefaultSort: []listquery.Sort{{Column: "created_at", Desc: true}, {Column: "id", Desc: true}},
	DefaultSize: 3,
	MaxSize:     50,
}

func TestSpecFromFiltersOnlyWhatTheResponseShows(t *testing.T) {
	eachDB(t, 6, func(t *testing.T, db *gorm.DB) {
		s, err := listquery.SpecFrom(db, &item{}, itemView{}, itemDefaults)
		if err != nil {
			t.Fatal(err)
		}
		var open []item
		count, err := listquery.List(context.Background(), db, s, params("eq__status=OPEN&orderby=amount"), &open)
		if err != nil || count != 3 {
			t.Fatalf("eq__status: count=%d err=%v", count, err)
		}
		for _, hidden := range []string{"eq__secret=s3cret", "eq__label=x", "orderby=secret", "eq__qty=1"} {
			_, err := listquery.List(context.Background(), db, s, params(hidden), &[]item{})
			if !listquery.IsValidationError(err) {
				t.Errorf("%s must be refused: a column the response does not show, got %v", hidden, err)
			}
		}
	})
}

// widget has a column of every kind, to check the operations each type gets.
type widget struct {
	ID      uint           `gorm:"primaryKey"`
	Name    string         `gorm:"not null"`
	Price   int            `gorm:"not null"`
	Open    bool           `gorm:"not null"`
	SeenAt  time.Time      `gorm:"not null"`
	Meta    map[string]any `gorm:"serializer:json"`
	Country string         `gorm:"size:3"`
	Hidden  string
}

type widgetView struct {
	ID         uint           `json:"id"`
	Name       string         `json:"name"`
	Price      int            `json:"price"`
	Open       bool           `json:"open"`
	SeenAt     time.Time      `json:"seen_at"`
	Meta       map[string]any `json:"meta"`
	CountryISO string         `json:"country_iso" listquery:"country"` // a different name in the response
	Internal   string         `json:"-"`
}

var widgetDefaults = listquery.Defaults{
	DefaultSort: []listquery.Sort{{Column: "id"}}, DefaultSize: 10, MaxSize: 100,
}

func TestSpecFromOperationsFollowTheColumnType(t *testing.T) {
	db := databases(t)["sqlite"]
	s, err := listquery.SpecFrom(db, &widget{}, widgetView{}, widgetDefaults)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]listquery.Op{
		"id":      {listquery.Eq, listquery.Neq, listquery.In, listquery.Nin, listquery.Gt, listquery.Gte, listquery.Lt, listquery.Lte, listquery.Btwn},
		"name":    {listquery.Eq, listquery.Neq, listquery.In, listquery.Nin, listquery.Like, listquery.Ilike},
		"price":   {listquery.Eq, listquery.Neq, listquery.In, listquery.Nin, listquery.Gt, listquery.Gte, listquery.Lt, listquery.Lte, listquery.Btwn},
		"open":    {listquery.Eq},
		"seen_at": {listquery.Eq, listquery.Gt, listquery.Gte, listquery.Lt, listquery.Lte, listquery.Btwn},
		"country": {listquery.Eq, listquery.Neq, listquery.In, listquery.Nin, listquery.Like, listquery.Ilike},
	}
	for column, ops := range want {
		if got := s.Filters[column].Ops; !slices.Equal(got, ops) {
			t.Errorf("%s: ops %v, want %v", column, got, ops)
		}
		if s.Sorts[column] != column {
			t.Errorf("%s should be sortable", column)
		}
	}
	for _, column := range []string{"meta", "hidden"} {
		if _, ok := s.Filters[column]; ok {
			t.Errorf("%s must not be filterable (JSON, or not in the response)", column)
		}
		if _, ok := s.Sorts[column]; ok {
			t.Errorf("%s must not be sortable", column)
		}
	}
	if len(s.Filters) != len(want) {
		t.Errorf("filters %v, want exactly %v", keysOf(s.Filters), keysOf(want))
	}
}

func TestSpecFromOverrides(t *testing.T) {
	db := databases(t)["sqlite"]
	d := widgetDefaults
	d.Only = []string{"id", "name", "price"}
	d.Exclude = []string{"price"}
	d.Ops = map[string][]listquery.Op{"name": {listquery.Eq}}
	s, err := listquery.SpecFrom(db, &widget{}, widgetView{}, d)
	if err != nil {
		t.Fatal(err)
	}
	if got := keysOf(s.Filters); !slices.Equal(got, []string{"id", "name"}) {
		t.Fatalf("Only and Exclude: filters %v", got)
	}
	if got := s.Filters["name"].Ops; !slices.Equal(got, []listquery.Op{listquery.Eq}) {
		t.Fatalf("Ops override: %v", got)
	}

	d = widgetDefaults
	d.Ops = map[string][]listquery.Op{"name": {}}
	s, err = listquery.SpecFrom(db, &widget{}, widgetView{}, d)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Filters["name"]; ok || s.Sorts["name"] != "name" {
		t.Fatal("an empty Ops list makes a column sortable only")
	}

	for _, bad := range []listquery.Defaults{
		{DefaultSort: widgetDefaults.DefaultSort, DefaultSize: 10, MaxSize: 100, Only: []string{"hidden"}},
		{DefaultSort: widgetDefaults.DefaultSort, DefaultSize: 10, MaxSize: 100, Exclude: []string{"nope"}},
		{DefaultSort: widgetDefaults.DefaultSort, DefaultSize: 10, MaxSize: 100,
			Ops: map[string][]listquery.Op{"meta": {listquery.Eq}}},
		{DefaultSort: widgetDefaults.DefaultSort, DefaultSize: 10, MaxSize: 100,
			Ops: map[string][]listquery.Op{"price": {listquery.Ilike}}},
	} {
		if _, err := listquery.SpecFrom(db, &widget{}, widgetView{}, bad); err == nil {
			t.Errorf("must be refused (column outside the response, or an operation its type does not allow): %+v", bad)
		}
	}
}

func TestSpecFromIsCheckedLikeAHandWrittenSpec(t *testing.T) {
	db := databases(t)["sqlite"]
	for _, d := range []listquery.Defaults{
		{DefaultSize: 10, MaxSize: 100}, // no DefaultSort
		{DefaultSort: []listquery.Sort{{Column: "name"}}, DefaultSize: 10, MaxSize: 100}, // not unique
	} {
		if _, err := listquery.SpecFrom(db, &widget{}, widgetView{}, d); err == nil {
			t.Errorf("must be refused: %+v", d)
		}
	}
	if _, err := listquery.SpecFrom(db, &widget{}, "not a struct", widgetDefaults); err == nil {
		t.Error("a non-struct DTO must be refused")
	}
	if _, err := listquery.SpecFrom(db, &widget{}, []*widgetView{}, widgetDefaults); err != nil {
		t.Errorf("a slice of DTO pointers is accepted: %v", err)
	}
}

// ledger is a large table: indexed on (account, created_at) and on reference only.
type ledger struct {
	ID        uint      `gorm:"primaryKey"`
	Account   string    `gorm:"not null;index:idx_ledger_account_created,priority:1"`
	CreatedAt time.Time `gorm:"not null;index:idx_ledger_account_created,priority:2"`
	Reference string    `gorm:"not null;index"`
	Status    string    `gorm:"not null"`
	Note      string
}

func ledgerSpec(filters map[string]listquery.Filter, sorts map[string]string) listquery.Spec {
	return listquery.Spec{Filters: filters, Sorts: sorts,
		DefaultSort: []listquery.Sort{{Column: "id", Desc: true}}, DefaultSize: 10, MaxSize: 100}
}

func TestValidateIndexes(t *testing.T) {
	for name, db := range databases(t) {
		t.Run(name, func(t *testing.T) {
			if err := db.AutoMigrate(&ledger{}); err != nil {
				t.Fatal(err)
			}
			eq := []listquery.Op{listquery.Eq}
			good := ledgerSpec(map[string]listquery.Filter{
				"reference": {Column: "reference", Ops: eq},
				"account":   {Column: "account", Ops: eq},
			}, map[string]string{"created_at": "created_at"})
			if err := good.ValidateIndexes(db, "ledgers", "account"); err != nil {
				t.Fatalf("indexed and scoped columns: %v", err)
			}
			if name == "sqlite" {
				bad := ledgerSpec(map[string]listquery.Filter{"status": {Column: "status", Ops: eq}}, nil)
				if err := bad.ValidateIndexes(db, "ledgers"); err != nil {
					t.Fatalf("outside Postgres nothing is checked: %v", err)
				}
				return
			}
			for _, c := range []struct {
				spec  listquery.Spec
				scope []string
				want  string
			}{
				{ledgerSpec(nil, map[string]string{"created_at": "created_at"}), nil, `sort created_at: no index of ledgers starts with "created_at"`},
				{ledgerSpec(map[string]listquery.Filter{"status": {Column: "status", Ops: eq}}, nil), nil, `filter status: no index of ledgers starts with "status"`},
				{ledgerSpec(map[string]listquery.Filter{"reference": {Column: "reference", Ops: []listquery.Op{listquery.Ilike}}}, nil), nil, `allows ilike, which cannot use an index`},
			} {
				err := c.spec.ValidateIndexes(db, "ledgers", c.scope...)
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Errorf("want %q, got %v", c.want, err)
				}
			}
			// An INCLUDE column is stored in the index but cannot be searched or sorted by.
			if err := db.Exec("CREATE INDEX idx_ledger_reference_incl ON ledgers (reference) INCLUDE (status)").Error; err != nil {
				t.Fatal(err)
			}
			included := ledgerSpec(map[string]listquery.Filter{"status": {Column: "status", Ops: eq}}, nil)
			if err := included.ValidateIndexes(db, "ledgers", "reference"); err == nil || !strings.Contains(err.Error(), `"status"`) {
				t.Errorf("an INCLUDE column must not count as indexed, got %v", err)
			}
			if err := good.ValidateIndexes(db, "no_such_table"); err == nil {
				t.Error("an unknown table must be refused")
			}
		})
	}
}

func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

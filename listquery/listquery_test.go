package listquery_test

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ecoa-dev-team/burngormabs/listquery"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type item struct {
	ID        uint      `gorm:"primaryKey"`
	Status    string    `gorm:"size:20"`
	Name      string    `gorm:"size:50"`
	Secret    string    `gorm:"size:50"`
	Amount    int       `gorm:"not null"`
	CreatedAt time.Time `gorm:"not null"`
	ClosedAt  *time.Time
	Qty       int32
}

var spec = listquery.Spec{
	Filters: map[string]listquery.Filter{
		"status":     {Column: "status", Ops: []listquery.Op{listquery.Eq, listquery.In, listquery.Nin, listquery.Neq}},
		"name":       {Column: "name", Ops: []listquery.Op{listquery.Ilike, listquery.Like}},
		"amount":     {Column: "amount", Ops: []listquery.Op{listquery.Gte, listquery.Lt, listquery.Btwn}},
		"created_at": {Column: "created_at", Ops: []listquery.Op{listquery.Gte}},
		"qty":        {Column: "qty", Ops: []listquery.Op{listquery.Gte}},
	},
	Sorts:       map[string]string{"amount": "amount", "created_at": "created_at"},
	DefaultSort: []listquery.Sort{{Column: "created_at", Desc: true}, {Column: "id", Desc: true}},
	DefaultSize: 3,
	MaxSize:     50,
}

// databases returns SQLite always, and Postgres when LISTQUERY_POSTGRES_DSN is set.
func databases(t *testing.T) map[string]*gorm.DB {
	t.Helper()
	dbs := map[string]*gorm.DB{}
	lite, err := gorm.Open(sqlite.Open("file::memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	dbs["sqlite"] = lite
	if dsn := os.Getenv("LISTQUERY_POSTGRES_DSN"); dsn != "" {
		schemaName := fmt.Sprintf("listquery_%d", time.Now().UnixNano())
		admin, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		if err := admin.Exec("CREATE SCHEMA " + schemaName).Error; err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { admin.Exec("DROP SCHEMA " + schemaName + " CASCADE") })
		pg, err := gorm.Open(postgres.Open(dsn+" search_path="+schemaName), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		dbs["postgres"] = pg
	}
	for name, db := range dbs {
		if err := db.AutoMigrate(&item{}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	return dbs
}

// seed inserts n items: amounts 1..n, statuses alternating, created at one-minute steps, with two
// items sharing a timestamp so the id tie-breaker matters.
func seed(t *testing.T, db *gorm.DB, n int) {
	t.Helper()
	start := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	for i := 1; i <= n; i++ {
		status := "OPEN"
		if i%2 == 0 {
			status = "CLOSED"
		}
		created := start.Add(time.Duration(i) * time.Minute)
		if i == 4 {
			created = start.Add(3 * time.Minute) // same as item 3
		}
		row := item{Status: status, Name: fmt.Sprintf("Item_%02d", i), Secret: "s3cret", Amount: i, CreatedAt: created}
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func params(raw string) url.Values {
	v, _ := url.ParseQuery(raw)
	return v
}

func ids(items []item) []uint {
	out := make([]uint, len(items))
	for i, it := range items {
		out[i] = it.ID
	}
	return out
}

func eachDB(t *testing.T, n int, run func(t *testing.T, db *gorm.DB)) {
	for name, db := range databases(t) {
		t.Run(name, func(t *testing.T) {
			seed(t, db, n)
			run(t, db)
		})
	}
}

func TestListFiltersSortsAndCounts(t *testing.T) {
	eachDB(t, 10, func(t *testing.T, db *gorm.DB) {
		var rows []item
		count, err := listquery.List(context.Background(), db, spec,
			params("eq__status=OPEN&orderby=amount&size=2&page=2"), &rows)
		if err != nil {
			t.Fatal(err)
		}
		if count != 5 {
			t.Fatalf("count = %d, want 5 OPEN items", count)
		}
		if got := fmt.Sprint(ids(rows)); got != "[5 7]" {
			t.Fatalf("page 2 of OPEN by amount = %s, want [5 7]", got)
		}
	})
}

func TestListOperations(t *testing.T) {
	cases := map[string]string{
		"in__status=OPEN,CLOSED&amount=x":             "[10 9 8 7 6 5 4 3 2 1]",
		"nin__status=OPEN":                            "[10 8 6 4 2]",
		"neq__status=CLOSED":                          "[9 7 5 3 1]",
		"gte__amount=8":                               "[10 9 8]",
		"lt__amount=3":                                "[2 1]",
		"btwn__amount=3,5":                            "[4 3]",
		"ilike__name=item_1":                          "[10]",
		"ilike__name=ITEM_0":                          "[9 8 7 6 5 4 3 2 1]",
		"ilike__name=%25":                             "[]", // a % in the value is literal, not a wildcard
		"like__name=Item_0":                           "[9 8 7 6 5 4 3 2 1]",
		"gte__created_at=2026-12-01T08:09:00Z":        "[10 9]",
		"gte__created_at=2026-12-01T11:09:00%2B03:00": "[10 9]", // same instant, written with an offset
		"in__status=+OPEN+,+CLOSED+":                  "[10 9 8 7 6 5 4 3 2 1]",
		"ilike__name=+ITEM_1+":                        "[10]",
	}
	eachDB(t, 10, func(t *testing.T, db *gorm.DB) {
		for raw, want := range cases {
			var rows []item
			if _, err := listquery.List(context.Background(), db, spec, params(raw+"&size=50"), &rows); err != nil {
				t.Fatalf("%s: %v", raw, err)
			}
			if got := fmt.Sprint(ids(rows)); got != want {
				t.Errorf("%s = %s, want %s", raw, got, want)
			}
		}
	})
}

func TestListDefaultSortEndsOnTheUniqueColumn(t *testing.T) {
	eachDB(t, 5, func(t *testing.T, db *gorm.DB) {
		var rows []item
		if _, err := listquery.List(context.Background(), db, spec, params("size=50"), &rows); err != nil {
			t.Fatal(err)
		}
		// Items 3 and 4 share created_at; id DESC breaks the tie.
		if got := fmt.Sprint(ids(rows)); got != "[5 4 3 2 1]" {
			t.Fatalf("default order = %s, want [5 4 3 2 1]", got)
		}
	})
}

func TestListRefusesWhatTheSpecDoesNotAllow(t *testing.T) {
	refused := map[string]string{
		"eq__secret=s3cret":                 "eq__secret",
		"gte__status=A":                     "gte__status",
		"eq__id%29+OR+%281%3D1=x":           "eq__id) OR (1=1",
		"orderby=secret":                    "orderby",
		"orderby=amount%3BDROP+TABLE+x":     "orderby",
		"gte__amount=ten":                   "gte__amount",
		"gte__created_at=yesterday":         "gte__created_at",
		"size=0":                            "size",
		"size=51":                           "size",
		"size=-1":                           "size",
		"page=0":                            "page",
		"page=abc":                          "page",
		"page=99999999":                     "page",
		"btwn__amount=1":                    "btwn__amount",
		"eq__status=a&eq__status=b":         "eq__status",
		"after=xyz":                         "after",
		"gte__amount=99999999999999999999":  "gte__amount",
		"gte__qty=3000000000":               "gte__qty", // fits an int64, not the int32 column
		"size=3&size=4":                     "size",
		"page=1&page=2":                     "page",
		"orderby=amount&orderby=created_at": "orderby",
		"in__status=OPEN,":                  "in__status",
	}
	db := databases(t)["sqlite"]
	for raw, param := range refused {
		var rows []item
		_, err := listquery.List(context.Background(), db, spec, params(raw), &rows)
		var verr *listquery.ValidationError
		if !listquery.IsValidationError(err) {
			t.Errorf("%s: err = %v, want a validation error", raw, err)
			continue
		}
		if ok := asValidation(err, &verr); ok && verr.Param != param {
			t.Errorf("%s: param = %q, want %q", raw, verr.Param, param)
		}
	}
	long := strings.Repeat("x", listquery.MaxValueLength+1)
	if _, err := listquery.List(context.Background(), db, spec, params("eq__status="+long), &[]item{}); !listquery.IsValidationError(err) {
		t.Errorf("an over-long value must be refused, got %v", err)
	}
	many := strings.TrimSuffix(strings.Repeat("a,", listquery.MaxListValues+1), ",")
	if _, err := listquery.List(context.Background(), db, spec, params("in__status="+many), &[]item{}); !listquery.IsValidationError(err) {
		t.Errorf("too many in values must be refused, got %v", err)
	}
}

func asValidation(err error, target **listquery.ValidationError) bool {
	v, ok := err.(*listquery.ValidationError)
	if ok {
		*target = v
	}
	return ok
}

func TestListPlainParametersAreLeftToTheEndpoint(t *testing.T) {
	db := databases(t)["sqlite"]
	if _, err := listquery.List(context.Background(), db, spec, params("country_iso=KE"), &[]item{}); err != nil {
		t.Fatalf("a parameter without __ is the endpoint's own: %v", err)
	}
}

func TestListKeysetPagesWithoutGapsOrRepeats(t *testing.T) {
	eachDB(t, 10, func(t *testing.T, db *gorm.DB) {
		seen := []uint{}
		cursor := ""
		for page := 0; page < 10; page++ {
			raw := "size=3"
			if cursor != "" {
				raw += "&after=" + cursor
			}
			var rows []item
			next, err := listquery.ListKeyset(context.Background(), db, spec, params(raw), &rows)
			if err != nil {
				t.Fatal(err)
			}
			seen = append(seen, ids(rows)...)
			if page == 0 {
				// A row inserted ahead of the cursor must not shift later pages.
				if err := db.Create(&item{Status: "OPEN", Name: "late", Amount: 99,
					CreatedAt: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)}).Error; err != nil {
					t.Fatal(err)
				}
			}
			if next == "" {
				break
			}
			cursor = next
		}
		if got := fmt.Sprint(seen); got != "[10 9 8 7 6 5 4 3 2 1]" {
			t.Fatalf("keyset pages = %s, want every original item once, newest first", got)
		}
	})
}

func TestListKeysetWithFiltersAndAscendingSort(t *testing.T) {
	eachDB(t, 10, func(t *testing.T, db *gorm.DB) {
		var first, second []item
		next, err := listquery.ListKeyset(context.Background(), db, spec, params("eq__status=CLOSED&orderby=amount&size=3"), &first)
		if err != nil || next == "" {
			t.Fatalf("first page: next=%q err=%v", next, err)
		}
		last, err := listquery.ListKeyset(context.Background(), db, spec,
			params("eq__status=CLOSED&orderby=amount&size=3&after="+next), &second)
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(ids(first), ids(second)) != "[2 4 6] [8 10]" || last != "" {
			t.Fatalf("pages = %v %v (next %q), want [2 4 6] [8 10] and no further page", ids(first), ids(second), last)
		}
	})
}

func TestListKeysetRefusesPageAndListRefusesCursor(t *testing.T) {
	db := databases(t)["sqlite"]
	if _, err := listquery.ListKeyset(context.Background(), db, spec, params("page=2"), &[]item{}); !listquery.IsValidationError(err) {
		t.Errorf("keyset with page: err = %v, want a validation error", err)
	}
	if _, err := listquery.List(context.Background(), db, spec, params("after=abc"), &[]item{}); !listquery.IsValidationError(err) {
		t.Errorf("offset list with after: err = %v, want a validation error", err)
	}
}

func TestBadSpecIsAProgrammingError(t *testing.T) {
	db := databases(t)["sqlite"]
	_, err := listquery.List(context.Background(), db, listquery.Spec{DefaultSize: 10, MaxSize: 5}, params(""), &[]item{})
	if err == nil || listquery.IsValidationError(err) {
		t.Fatalf("a bad spec must fail as a programming error, got %v", err)
	}
}

type itemName struct {
	ID        uint
	Name      string
	CreatedAt time.Time
}

func TestListReadsIntoADTOFromTheCallersModel(t *testing.T) {
	eachDB(t, 6, func(t *testing.T, db *gorm.DB) {
		var rows []itemName
		count, err := listquery.List(context.Background(), db.Model(&item{}), spec,
			params("eq__status=OPEN&gte__amount=2"), &rows)
		if err != nil {
			t.Fatal(err)
		}
		if count != 2 || len(rows) != 2 || rows[0].ID != 5 || rows[0].Name != "Item_05" {
			t.Fatalf("count=%d rows=%+v, want items 5 and 3 as DTOs", count, rows)
		}
		var page []itemName
		next, err := listquery.ListKeyset(context.Background(), db.Model(&item{}), spec, params("size=2"), &page)
		if err != nil || next == "" {
			t.Fatalf("keyset into a DTO: next=%q err=%v", next, err)
		}
		var rest []itemName
		if _, err := listquery.ListKeyset(context.Background(), db.Model(&item{}), spec,
			params("size=2&after="+next), &rest); err != nil || len(rest) != 2 || rest[0].ID != 4 {
			t.Fatalf("second DTO page = %+v, err %v; want items 4 and 3", rest, err)
		}
	})
}

func TestListKeysetRefusesANullableSortColumn(t *testing.T) {
	db := databases(t)["sqlite"]
	nullable := spec
	nullable.Sorts = map[string]string{"closed_at": "closed_at"}
	_, err := listquery.ListKeyset(context.Background(), db, nullable, params("orderby=closed_at"), &[]item{})
	if err == nil || listquery.IsValidationError(err) {
		t.Fatalf("a nullable keyset sort must fail as a programming error, got %v", err)
	}
}

func TestListKeysetRefusesABaseQueryWithItsOwnOrder(t *testing.T) {
	db := databases(t)["sqlite"]
	_, err := listquery.ListKeyset(context.Background(), db.Order("name"), spec, params(""), &[]item{})
	if err == nil || listquery.IsValidationError(err) {
		t.Fatalf("a base ORDER BY must fail as a programming error, got %v", err)
	}
}

func TestListKeysetRefusesACursorFromAnotherSortOrFilter(t *testing.T) {
	eachDB(t, 10, func(t *testing.T, db *gorm.DB) {
		next, err := listquery.ListKeyset(context.Background(), db, spec, params("eq__status=OPEN&size=2"), &[]item{})
		if err != nil || next == "" {
			t.Fatalf("first page: next=%q err=%v", next, err)
		}
		for _, other := range []string{"eq__status=CLOSED", "orderby=amount&eq__status=OPEN", ""} {
			_, err := listquery.ListKeyset(context.Background(), db, spec,
				params(other+"&size=2&after="+next), &[]item{})
			if !listquery.IsValidationError(err) {
				t.Errorf("%q with a cursor from eq__status=OPEN: err = %v, want a validation error", other, err)
			}
		}
		if _, err := listquery.ListKeyset(context.Background(), db, spec,
			params("size=5&eq__status=OPEN&after="+next), &[]item{}); err != nil {
			t.Errorf("the same filter with another page size must keep working: %v", err)
		}
	})
}

type itemOptionalTime struct {
	ID        uint
	CreatedAt *time.Time // a pointer in the DTO, NOT NULL in the model
}

func TestListKeysetAcceptsAPointerDTOFieldForANotNullColumn(t *testing.T) {
	eachDB(t, 5, func(t *testing.T, db *gorm.DB) {
		var first, rest []itemOptionalTime
		next, err := listquery.ListKeyset(context.Background(), db.Model(&item{}), spec, params("size=3"), &first)
		if err != nil || next == "" {
			t.Fatalf("first page: next=%q err=%v", next, err)
		}
		if _, err := listquery.ListKeyset(context.Background(), db.Model(&item{}), spec,
			params("size=3&after="+next), &rest); err != nil || len(rest) != 2 || rest[0].ID != 2 {
			t.Fatalf("second page = %+v, err %v; want items 2 and 1", rest, err)
		}
	})
}

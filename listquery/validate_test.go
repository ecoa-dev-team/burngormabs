package listquery_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/ecoa-dev-team/burngormabs/listquery"
	"gorm.io/gorm"
)

// purpose has a composite key and an id, like payout_purposes.
type purpose struct {
	ID        uint   `gorm:"primaryKey"`
	Code      string `gorm:"size:32;not null;uniqueIndex:purpose_code_country"`
	Country   string `gorm:"size:8;not null;uniqueIndex:purpose_code_country"`
	Reference string `gorm:"size:32;not null;uniqueIndex"`
	Slug      string `gorm:"size:32;not null;unique"`
	UpdatedAt time.Time
}

// keyed has only a composite primary key.
type keyed struct {
	Code    string `gorm:"primaryKey"`
	Country string `gorm:"primaryKey"`
}

func endingOn(column string) listquery.Spec {
	s := spec
	s.Filters = nil
	s.Sorts = map[string]string{"code": "code"}
	s.DefaultSort = []listquery.Sort{{Column: "code"}, {Column: column}}
	return s
}

func TestValidateDefaultSortMustEndOnAColumnUniqueOnItsOwn(t *testing.T) {
	db := databases(t)["sqlite"]
	for _, column := range []string{"id", "reference", "slug"} {
		if err := endingOn(column).Validate(db, &purpose{}); err != nil {
			t.Errorf("%s is unique on its own: %v", column, err)
		}
	}
	for _, column := range []string{"country", "updated_at", "missing"} {
		if err := endingOn(column).Validate(db, &purpose{}); err == nil || !strings.Contains(err.Error(), "unique on its own") {
			t.Errorf("%s is not unique on its own, but was accepted", column)
		}
	}
	if err := endingOn("country").Validate(db, &keyed{}); err == nil || !strings.Contains(err.Error(), "unique on its own") {
		t.Error("one column of a composite primary key was accepted")
	}
	if err := spec.Validate(db, &item{}); err != nil {
		t.Errorf("the test spec is valid: %v", err)
	}
}

func TestListRefusesASpecEndingOnANonUniqueColumn(t *testing.T) {
	eachDB(t, 3, func(t *testing.T, db *gorm.DB) {
		bad := spec
		bad.DefaultSort = []listquery.Sort{{Column: "created_at", Desc: true}, {Column: "status"}}
		_, err := listquery.List(context.Background(), db, bad, params(""), &[]item{})
		if err == nil || listquery.IsValidationError(err) {
			t.Fatalf("a non-unique tie-break must fail as a programming error, got %v", err)
		}
	})
}

func TestValidateRefusesTextSearchOnANonTextColumn(t *testing.T) {
	eachDB(t, 3, func(t *testing.T, db *gorm.DB) {
		bad := spec
		bad.Filters = map[string]listquery.Filter{"amount": {Column: "amount", Ops: []listquery.Op{listquery.Ilike}}}
		if err := bad.Validate(db, &item{}); err == nil || !strings.Contains(err.Error(), "not a text field") {
			t.Fatalf("ilike on a number must be refused at setup, got %v", err)
		}
		_, err := listquery.List(context.Background(), db, bad, params("ilike__amount=1"), &[]item{})
		if err == nil || listquery.IsValidationError(err) {
			t.Fatalf("ilike on a number must fail as a programming error, not reach the database: %v", err)
		}
	})
}

// plainTime is a plain time.Time over a column that is nullable in the database.
type plainTime struct {
	ID       uint `gorm:"primaryKey"`
	SentAt   time.Time
	Attempts int `gorm:"not null"`
}

func TestKeysetRefusesAPlainGoTypeOverANullableColumn(t *testing.T) {
	db := databases(t)["sqlite"]
	if err := db.AutoMigrate(&plainTime{}); err != nil {
		t.Fatal(err)
	}
	s := spec
	s.Filters = nil
	s.Sorts = map[string]string{"sent_at": "sent_at"}
	s.DefaultSort = []listquery.Sort{{Column: "id"}}
	if err := s.ValidateKeyset(db, &plainTime{}); err == nil || !strings.Contains(err.Error(), "can be NULL") {
		t.Fatal("sent_at is not marked not null, but was accepted for keyset")
	}
	_, err := listquery.ListKeyset(context.Background(), db, s, params("orderby=sent_at"), &[]plainTime{})
	if err == nil || listquery.IsValidationError(err) {
		t.Fatalf("expected a programming error, got %v", err)
	}
	s.Sorts = map[string]string{"attempts": "attempts"}
	if err := s.ValidateKeyset(db, &plainTime{}); err != nil {
		t.Fatalf("attempts is not null: %v", err)
	}
	if err := spec.ValidateKeyset(db, &item{}); err != nil {
		t.Fatalf("the test spec is valid for keyset: %v", err)
	}
}

func TestListKeysetLeadsTheCursorConditionWithAnIndexBound(t *testing.T) {
	eachDB(t, 6, func(t *testing.T, db *gorm.DB) {
		var sql string
		capture := db.Session(&gorm.Session{NewDB: true})
		if err := capture.Callback().Query().After("gorm:query").Register("capture_sql", func(d *gorm.DB) {
			sql = d.Statement.SQL.String()
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = capture.Callback().Query().Remove("capture_sql") })
		next, err := listquery.ListKeyset(context.Background(), db, spec, params("size=2"), &[]item{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := listquery.ListKeyset(context.Background(), db, spec, params("size=2&after="+next), &[]item{}); err != nil {
			t.Fatal(err)
		}
		bound := strings.Index(sql, "created_at")
		or := strings.Index(sql, " OR ")
		if bound < 0 || or < 0 || bound > or || !strings.Contains(sql[bound:or], "<=") {
			t.Fatalf("expected created_at <= ? before the OR chain, got %s", sql)
		}
	})
}

func TestParseReportsTheSameErrorEveryRun(t *testing.T) {
	db := databases(t)["sqlite"]
	for range 50 {
		_, err := listquery.List(context.Background(), db, spec, params("eq__zzz=1&eq__aaa=1&eq__mmm=1"), &[]item{})
		if err == nil || !strings.HasPrefix(err.Error(), "eq__aaa:") {
			t.Fatalf("filters are read in name order, so eq__aaa is reported first; got %v", err)
		}
	}
}

type note struct {
	ID    uint `gorm:"primaryKey"`
	Body  sql.NullString
	Count int
}

func TestValidateAllowsTextSearchOnNullStringAndReportsTheSameFilterEveryRun(t *testing.T) {
	db := databases(t)["sqlite"]
	s := endingOn("id")
	s.Filters = map[string]listquery.Filter{"body": {Column: "body", Ops: []listquery.Op{listquery.Ilike}}}
	if err := s.Validate(db, &note{}); err != nil {
		t.Fatalf("sql.NullString is text: %v", err)
	}
	s.Filters = map[string]listquery.Filter{
		"b_count": {Column: "count", Ops: []listquery.Op{listquery.Like}},
		"a_count": {Column: "count", Ops: []listquery.Op{listquery.Ilike}},
		"c_count": {Column: "count", Ops: []listquery.Op{listquery.Like}},
	}
	for range 50 {
		if err := s.Validate(db, &note{}); err == nil || !strings.Contains(err.Error(), `filter "a_count"`) {
			t.Fatalf("filters are checked in name order, so a_count is reported; got %v", err)
		}
	}
}

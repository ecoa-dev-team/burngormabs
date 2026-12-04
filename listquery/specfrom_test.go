package listquery_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ecoa-dev-team/burngormabs/listquery"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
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

	for want, bad := range map[string]listquery.Defaults{
		`"hidden" in Defaults is not a column`: {DefaultSort: widgetDefaults.DefaultSort, DefaultSize: 10, MaxSize: 100,
			Only: []string{"hidden"}},
		`"nope" in Defaults is not a column`: {DefaultSort: widgetDefaults.DefaultSort, DefaultSize: 10, MaxSize: 100,
			Exclude: []string{"nope"}},
		`"meta", which its type makes neither filterable nor sortable`: {DefaultSort: widgetDefaults.DefaultSort,
			DefaultSize: 10, MaxSize: 100, Ops: map[string][]listquery.Op{"meta": {listquery.Eq}}},
		`gives "price" ilike, which its type does not allow`: {DefaultSort: widgetDefaults.DefaultSort,
			DefaultSize: 10, MaxSize: 100, Ops: map[string][]listquery.Op{"price": {listquery.Ilike}}},
	} {
		if _, err := listquery.SpecFrom(db, &widget{}, widgetView{}, bad); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want an error containing %q, got %v", want, err)
		}
	}
}

func TestSpecFromIsCheckedLikeAHandWrittenSpec(t *testing.T) {
	db := databases(t)["sqlite"]
	for want, d := range map[string]listquery.Defaults{
		"needs a DefaultSort": {DefaultSize: 10, MaxSize: 100},
		"unique on its own":   {DefaultSort: []listquery.Sort{{Column: "name"}}, DefaultSize: 10, MaxSize: 100},
	} {
		if _, err := listquery.SpecFrom(db, &widget{}, widgetView{}, d); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want an error containing %q, got %v", want, err)
		}
	}
	if _, err := listquery.SpecFrom(db, &widget{}, "not a struct", widgetDefaults); err == nil ||
		!strings.Contains(err.Error(), "needs a struct DTO") {
		t.Errorf("a non-struct DTO must be refused, got %v", err)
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
				{ledgerSpec(nil, map[string]string{"created_at": "created_at"}), nil, `sort created_at: no btree index of ledgers starts with "created_at"`},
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
			// A hash index serves equality but cannot return rows in order or by range.
			if err := db.Exec("CREATE INDEX idx_ledger_status_hash ON ledgers USING hash (status)").Error; err != nil {
				t.Fatal(err)
			}
			byStatus := ledgerSpec(map[string]listquery.Filter{"status": {Column: "status", Ops: eq}}, nil)
			if err := byStatus.ValidateIndexes(db, "ledgers"); err != nil {
				t.Errorf("an eq filter is served by a hash index: %v", err)
			}
			for _, bad := range []listquery.Spec{
				ledgerSpec(nil, map[string]string{"status": "status"}),
				ledgerSpec(map[string]listquery.Filter{"status": {Column: "status", Ops: []listquery.Op{listquery.Gte}}}, nil),
			} {
				err := bad.ValidateIndexes(db, "ledgers")
				if err == nil || !strings.Contains(err.Error(), `no btree index of ledgers starts with "status"`) {
					t.Errorf("a sort or range on a hash-indexed column needs a btree, got %v", err)
				}
			}
			// A non-default operator class or another collation cannot serve plain ORDER BY or ranges.
			for _, sql := range []string{
				"CREATE INDEX idx_ledger_note_pattern ON ledgers (note text_pattern_ops)",
				`CREATE INDEX idx_ledger_status_c ON ledgers (status COLLATE "C")`,
			} {
				if err := db.Exec(sql).Error; err != nil {
					t.Fatal(err)
				}
			}
			for _, column := range []string{"note", "status"} {
				err := ledgerSpec(nil, map[string]string{column: column}).ValidateIndexes(db, "ledgers")
				if err == nil || !strings.Contains(err.Error(), `starts with "`+column+`"`) {
					t.Errorf("%s: an index with another operator class or collation must not count, got %v", column, err)
				}
			}
			// neq and nin match most of a table: no index narrows them.
			for _, op := range []listquery.Op{listquery.Neq, listquery.Nin} {
				spec := ledgerSpec(map[string]listquery.Filter{"reference": {Column: "reference", Ops: []listquery.Op{op}}}, nil)
				if err := spec.ValidateIndexes(db, "ledgers"); err == nil || !strings.Contains(err.Error(), "cannot use an index") {
					t.Errorf("%s must be refused, got %v", op, err)
				}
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

// shown is embedded with its fields flattened into the JSON response.
type shown struct {
	Name string `json:"name"`
}

// omitted is embedded but left out of the response.
type omitted struct {
	Hidden string `json:"hidden"`
}

type nested struct {
	Price int `json:"price"`
}

type embeddingView struct {
	ID       uint `json:"id"`
	*shown        // pointer to an unexported struct: encoding/json still promotes its fields
	Shown         // exported, flattened
	omitted  `json:"-"`
	nested   `json:"details"` // a named object in the response, not flattened
	Internal string           `json:"-" listquery:"hidden"` // json:"-" wins over the listquery tag
}

// Shown is an exported copy of shown, embedded by value.
type Shown struct {
	Open bool `json:"open"`
}

func TestSpecFromFollowsWhatTheJSONResponseContains(t *testing.T) {
	db := databases(t)["sqlite"]
	s, err := listquery.SpecFrom(db, &widget{}, embeddingView{}, widgetDefaults)
	if err != nil {
		t.Fatal(err)
	}
	if got := keysOf(s.Filters); !slices.Equal(got, []string{"id", "name", "open"}) {
		t.Fatalf("filters %v, want [id name open]: hidden is json:\"-\" (also on the embedded struct), "+
			"price is nested under details", got)
	}

	type exportedPointer struct {
		ID uint `json:"id"`
		*Shown
	}
	s, err = listquery.SpecFrom(db, &widget{}, exportedPointer{}, widgetDefaults)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Filters["open"]; !ok {
		t.Fatal("an embedded pointer to an exported struct is flattened into the response")
	}
}

func TestSpecFromDefaultsCannotReachBeyondTheResponse(t *testing.T) {
	db := databases(t)["sqlite"]
	for name, c := range map[string]struct {
		d    listquery.Defaults
		want string
	}{
		"default sort on a hidden column": {listquery.Defaults{DefaultSort: []listquery.Sort{{Column: "hidden"}, {Column: "id"}},
			DefaultSize: 10, MaxSize: 100}, `DefaultSort column "hidden"`},
		"default sort on an excluded column": {listquery.Defaults{DefaultSort: []listquery.Sort{{Column: "id"}},
			DefaultSize: 10, MaxSize: 100, Exclude: []string{"id"}}, `DefaultSort column "id"`},
		"default sort on a JSON column": {listquery.Defaults{DefaultSort: []listquery.Sort{{Column: "meta"}, {Column: "id"}},
			DefaultSize: 10, MaxSize: 100}, `DefaultSort column "meta"`},
		"empty Ops making a JSON column sortable": {listquery.Defaults{DefaultSort: []listquery.Sort{{Column: "id"}},
			DefaultSize: 10, MaxSize: 100, Ops: map[string][]listquery.Op{"meta": {}}}, `"meta", which its type makes neither`},
	} {
		if _, err := listquery.SpecFrom(db, &widget{}, widgetView{}, c.d); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want an error containing %q, got %v", name, c.want, err)
		}
	}
}

// event has a nullable time column read as sql.NullTime.
type event struct {
	ID     uint `gorm:"primaryKey"`
	DoneAt sql.NullTime
}

type eventView struct {
	ID     uint         `json:"id"`
	DoneAt sql.NullTime `json:"done_at"`
}

func TestSpecFromNullTimeFiltersAreParsedAsDates(t *testing.T) {
	for name, db := range databases(t) {
		t.Run(name, func(t *testing.T) {
			if err := db.AutoMigrate(&event{}); err != nil {
				t.Fatal(err)
			}
			day := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
			for _, e := range []event{
				{DoneAt: sql.NullTime{Time: day, Valid: true}},
				{DoneAt: sql.NullTime{Time: day.AddDate(0, 0, 2), Valid: true}},
				{},
			} {
				if err := db.Create(&e).Error; err != nil {
					t.Fatal(err)
				}
			}
			s, err := listquery.SpecFrom(db, &event{}, eventView{}, widgetDefaults)
			if err != nil {
				t.Fatal(err)
			}
			_, err = listquery.List(context.Background(), db, s, params("gte__done_at=yesterday"), &[]event{})
			if !listquery.IsValidationError(err) || !strings.Contains(err.Error(), "date/time") {
				t.Fatalf("a malformed date must be a 400 naming the date format, got %v", err)
			}
			var later []event
			count, err := listquery.List(context.Background(), db, s, params("gte__done_at=2026-12-02T00:00:00%2B03:00"), &later)
			if err != nil || count != 1 {
				t.Fatalf("a date with an offset compares as the same instant: count=%d err=%v", count, err)
			}
		})
	}
}

// account holds a full account number; the response shows only its last four digits.
type account struct {
	ID            uint   `gorm:"primaryKey"`
	AccountNumber string `gorm:"not null"`
	Secret        string
	Token         string `gorm:"column:Token"` // matches the untagged key "Token"
	Ref           string `gorm:"type:uuid"`
	State         string `gorm:"type:payout_state"`
	Level         level  `gorm:"type:text"`
	Label         string `gorm:"type:varchar(40)"`
	Grade         grade
}

// level is stored as text ("L2") through its own Valuer; grade too, without a type tag, so GORM
// would call its column an int from the Go type alone.
type level int

type grade int

func (g grade) Value() (driver.Value, error) { return fmt.Sprintf("G%d", int(g)), nil }

func (l level) Value() (driver.Value, error) { return fmt.Sprintf("L%d", int(l)), nil }

type accountBase struct {
	ID     uint   `json:"id"`
	Secret string `json:"secret"`
}

type tokenA struct {
	Token string
}

type tokenB struct {
	Token string
}

type accountView struct {
	accountBase
	AccountNumber string `json:"account_last4"`        // the same Go name, a masked value
	Secret        string `json:"secret" listquery:"-"` // hides accountBase.Secret, opted out
	tokenA               // token appears twice at the same depth:
	tokenB               // encoding/json writes neither
	Ref           string `json:"ref"`
	State         string `json:"state"`
	Level         level  `json:"level"`
	Label         string `json:"label"`
	Grade         grade  `json:"grade"`
}

var accountDefaults = listquery.Defaults{DefaultSort: []listquery.Sort{{Column: "id"}}, DefaultSize: 10, MaxSize: 100}

func TestSpecFromNeverExposesWhatTheResponseHides(t *testing.T) {
	db := databases(t)["sqlite"]
	s, err := listquery.SpecFrom(db, &account{}, accountView{}, accountDefaults)
	if err != nil {
		t.Fatal(err)
	}
	if got := keysOf(s.Filters); !slices.Equal(got, []string{"id", "label"}) {
		t.Fatalf("filters %v, want [id label]:\n"+
			"account_number: shown only as account_last4, its Go name must not match the column\n"+
			"secret: the outer field opts out and hides the embedded one\n"+
			"token: ambiguous, encoding/json writes neither\n"+
			"ref (uuid), state (enum): not text in the database\n"+
			"level, grade: convert themselves with a Valuer (grade has no type tag)", got)
	}
	if got := keysOf(s.Sorts); !slices.Equal(got, []string{"id", "label"}) {
		t.Fatalf("sorts %v, want [id label]", got)
	}
	b, err := json.Marshal(accountView{})
	if err != nil {
		t.Fatal(err)
	}
	for _, hidden := range []string{`"account_number"`, `"Token"`} {
		if strings.Contains(string(b), hidden) {
			t.Fatalf("the test DTO is wrong: %s is in its response %s", hidden, b)
		}
	}
}

// selfMarshaling decides its own JSON; withTime gets MarshalJSON from the embedded time.Time.
type selfMarshaling struct {
	ID     uint   `json:"id"`
	Secret string `json:"secret"`
}

func (selfMarshaling) MarshalJSON() ([]byte, error) { return []byte(`{"id":1}`), nil }

type withTime struct {
	time.Time
	ID uint `json:"id"`
}

// node embeds itself; encoding/json walks such a type once.
type node struct {
	*node
	ID uint `json:"id"`
}

func TestSpecFromRefusesDTOsWhoseResponseCannotBeKnownAndSurvivesCycles(t *testing.T) {
	db := databases(t)["sqlite"]
	for _, dto := range []any{selfMarshaling{}, withTime{}} {
		if _, err := listquery.SpecFrom(db, &account{}, dto, accountDefaults); err == nil ||
			!strings.Contains(err.Error(), "MarshalJSON") {
			t.Errorf("%T decides its own JSON, so it must be refused, got %v", dto, err)
		}
	}
	s, err := listquery.SpecFrom(db, &account{}, node{node: &node{}}, accountDefaults)
	if err != nil || !slices.Equal(keysOf(s.Filters), []string{"id"}) {
		t.Fatalf("a self-embedding DTO: filters %v err %v", keysOf(s.Filters), err)
	}
}

type typoView struct {
	ID    uint   `json:"id"`
	Label string `json:"label" listquery:"lable"`
}

func TestSpecFromRefusesTypos(t *testing.T) {
	db := databases(t)["sqlite"]
	if _, err := listquery.SpecFrom(db, &account{}, typoView{}, accountDefaults); err == nil ||
		!strings.Contains(err.Error(), `listquery:"lable"`) {
		t.Errorf("a listquery tag naming no column must be refused, got %v", err)
	}
	type view struct {
		ID    uint   `json:"id"`
		Label string `json:"label"`
	}
	d := accountDefaults
	d.Exclude = []string{"label"}
	d.Ops = map[string][]listquery.Op{"label": {listquery.Eq}}
	if _, err := listquery.SpecFrom(db, &account{}, view{}, d); err == nil ||
		!strings.Contains(err.Error(), "which Only or Exclude leaves out") {
		t.Errorf("Ops on a column Exclude leaves out must be refused, got %v", err)
	}
}

// measure has columns whose declared type is narrower than, or different from, the Go type.
type measure struct {
	ID        uint      `gorm:"primaryKey"`
	Small     int       `gorm:"type:integer"`
	Amount    float64   `gorm:"type:numeric(12,2)"`
	Code      string    `gorm:"serializer:json"`
	Ghost     string    `gorm:"-:all;column:ghost"`
	State     stateEnum `gorm:"column:state"`
	Tags      string    `gorm:"type:varchar(32)[]"`
	CreatedBy string
}

// stateEnum tells GORM its own database type (a Postgres enum, say).
type stateEnum string

func (stateEnum) GormDBDataType(*gorm.DB, *schema.Field) string { return "state_enum" }

type measureAudit struct {
	CreatedBy string `json:"created_by"`
}

type measureSubA struct{ measureAudit }

type measureSubB struct{ measureAudit }

type measureView struct {
	ID          uint      `json:"id"`
	Small       int       `json:"small"`
	Amount      float64   `json:"amount"`
	Code        string    `json:"code"`
	Ghost       string    `json:"ghost"`
	State       stateEnum `json:"state"`
	Tags        string    `json:"tags"`
	measureSubA           // created_by twice at one depth: encoding/json writes neither
	measureSubB
}

func TestSpecFromColumnsTheDatabaseCannotCompareAsTheirGoTypeGetNothing(t *testing.T) {
	db := databases(t)["sqlite"]
	s, err := listquery.SpecFrom(db, &measure{}, measureView{}, accountDefaults)
	if err != nil {
		t.Fatal(err)
	}
	if got := keysOf(s.Filters); !slices.Equal(got, []string{"amount", "id", "small"}) {
		t.Fatalf("filters %v, want [amount id small]:\n"+
			"code: stored serialized\nghost: not a column GORM reads\nstate: declares its own database type\n"+
			"tags: an array column\ncreated_by: embedded twice at one depth, not in the response", got)
	}
	b, _ := json.Marshal(measureView{})
	if strings.Contains(string(b), "created_by") {
		t.Fatalf("the test DTO is wrong: created_by is in %s", b)
	}
}

func TestListRefusesValuesTheColumnCannotHold(t *testing.T) {
	for name, db := range databases(t) {
		t.Run(name, func(t *testing.T) {
			type gauge struct {
				ID       uint    `gorm:"primaryKey"`
				Small    int     `gorm:"type:integer"`
				SmallInt int     `gorm:"type:int"` // "int" written in a tag: 32 bits
				Big      int     // no tag: GORM reports "int", but the column is 64-bit
				Amount   float64 `gorm:"type:numeric(12,2)"`
				Units    int64   `gorm:"type:numeric(18,0)"`
			}
			if err := db.AutoMigrate(&gauge{}); err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&gauge{Small: 7, Big: 3000000000, Amount: 9999999999.99,
				Units: 999999999999999999}).Error; err != nil {
				t.Fatal(err)
			}
			s := listquery.Spec{
				Filters: map[string]listquery.Filter{
					"id":        {Column: "id", Ops: []listquery.Op{listquery.Eq}},
					"small":     {Column: "small", Ops: []listquery.Op{listquery.Eq}},
					"small_int": {Column: "small_int", Ops: []listquery.Op{listquery.Eq}},
					"big":       {Column: "big", Ops: []listquery.Op{listquery.Eq}},
					"amount":    {Column: "amount", Ops: []listquery.Op{listquery.Gte}},
					"units":     {Column: "units", Ops: []listquery.Op{listquery.Eq}},
				},
				DefaultSort: []listquery.Sort{{Column: "id"}}, DefaultSize: 10, MaxSize: 100,
			}
			for _, query := range []string{
				"eq__small=4294967296",          // over a 32-bit integer column
				"eq__small_int=4294967296",      // type:int in a tag is 32-bit too
				"eq__units=1000000000000000000", // numeric(18,0) holds 18 digits; compared exactly
				"eq__id=18446744073709551615",   // over the int64 maximum: no unsigned bigint
				"gte__amount=10000000000",       // over numeric(12,2): 10 digits before the point
				"gte__amount=NaN", "gte__amount=Inf", "gte__amount=-Inf",
			} {
				_, err := listquery.List(context.Background(), db, s, params(query), &[]gauge{})
				if !listquery.IsValidationError(err) {
					t.Errorf("%s: want a 400, got %v", query, err)
				}
			}
			count, err := listquery.List(context.Background(), db, s,
				params("eq__small=7&gte__amount=9999999999.99&eq__id=1&eq__units=999999999999999999"), &[]gauge{})
			if err != nil || count != 1 {
				t.Fatalf("values at the limit are accepted: count=%d err=%v", count, err)
			}
			// An untagged int is a 64-bit column: a value over 32 bits is a valid filter.
			count, err = listquery.List(context.Background(), db, s, params("eq__big=3000000000"), &[]gauge{})
			if err != nil || count != 1 {
				t.Fatalf("an untagged int column takes 64-bit values: count=%d err=%v", count, err)
			}
		})
	}
}

// page is a list type that writes its own JSON.
type page []account

func (page) MarshalJSON() ([]byte, error) { return []byte("[]"), nil }

func TestSpecFromRefusesASliceDTOThatMarshalsItself(t *testing.T) {
	db := databases(t)["sqlite"]
	for _, dto := range []any{page{}, []page{}, &[]page{}} {
		_, err := listquery.SpecFrom(db, &account{}, dto, accountDefaults)
		if err == nil || !strings.Contains(err.Error(), "MarshalJSON") {
			t.Errorf("%T: a slice type with its own MarshalJSON, at any layer, must be refused, got %v", dto, err)
		}
	}
}

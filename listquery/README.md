# listquery

Safe list queries for every Ecoa service: the familiar `op__name` filters, `page`/`size` paging and
`{count, data}` responses of burngormabs, with the columns declared by the endpoint instead of taken
from the request.

It is its own Go module (`github.com/ecoa-dev-team/burngormabs/listquery`, tags `listquery/vX.Y.Z`),
so a service can use it without moving its burngormabs version, and it needs only GORM and Go 1.26.

## Use

```go
var payoutPurposeList = listquery.Spec{
	Filters: map[string]listquery.Filter{
		"enabled":          {Column: "enabled", Ops: []listquery.Op{listquery.Eq}},
		"finance_category": {Column: "finance_category", Ops: []listquery.Op{listquery.Eq, listquery.In}},
	},
	Sorts:       map[string]string{"code": "code", "updated_at": "updated_at"},
	DefaultSort: []listquery.Sort{{Column: "code"}, {Column: "id"}}, // ends on a unique column
	DefaultSize: 10,
	MaxSize:     200,
}

// At startup, so a bad spec stops the service instead of failing its first request:
if err := payoutPurposeList.Validate(db, &models.PayoutPurpose{}); err != nil {
	log.Fatal(err)
}

var purposes []models.PayoutPurpose
base := db.Where("country = ?", country) // the endpoint's own scoping
count, err := listquery.List(ctx, base, payoutPurposeList, ctx.Request.URL.Query(), &purposes)
if listquery.IsValidationError(err) {
	// 400, naming err.(*listquery.ValidationError).Param
}
```

For tables that grow without limit (transactions, payouts, outbox), use `ListKeyset`: no count, and an
`after` cursor (returned as the next cursor) instead of `page`, so each page costs the same however deep
it is. Index the sort columns (in the default sort's order and directions). Every column it can sort by
must be NOT NULL in the database **and** marked so in the model (`gorm:"not null"`, or the primary key):
a NULL never compares as before or after a cursor, so its rows would be skipped without an error.
listquery reads the model, not the database, so a plain `time.Time` over a nullable column is refused
until the model says `not null`. Check it at startup with `spec.ValidateKeyset(db, &Model{})`. The base
query must not have its own `ORDER BY`; the cursor only works with the Spec's order.

To read into a DTO, set the model on the base query (`db.Model(&models.Payout{})`) and pass a slice of the
DTO as `out`; filters are typed from the model, and for `ListKeyset` the DTO must include the sort columns.

## Choosing a spec

Every list needs a spec. There is no open mode: without one, or with an invalid one, `List` returns an
error and `Validate` stops the service at startup. A filter or sort a spec does not list is a 400.
What changes between the two ways below is only who writes the list of allowed filters.

| Table | Spec | Filters decided by | Check at startup |
|---|---|---|---|
| Stays small (purposes, audits, configs, uploads) | `SpecFrom(db, &Model{}, DTO{}, Defaults{...})` | the model and the response DTO | `SpecFrom` validates it |
| Grows without limit (payouts, transactions, outbox) | a hand-written `Spec{...}`, usually with `ListKeyset` | you, column by column | `Validate` (or `ValidateKeyset`) **and** `ValidateIndexes` |

### Built from the model and DTO: `SpecFrom`

A new filter needs no change to the spec: a column is filterable and sortable as soon as it is both a
model column and a key of the JSON response the endpoint answers with. `SpecFrom` is for `List`: its
sorts are not checked as NOT NULL, so `ListKeyset` refuses a spec built this way.

```go
var payoutPurposeList, err = listquery.SpecFrom(db, &models.PayoutPurpose{}, models.PayoutPurposeDTO{},
	listquery.Defaults{
		DefaultSort: []listquery.Sort{{Column: "country"}, {Column: "code"}, {Column: "id"}},
		DefaultSize: 10,
		MaxSize:     200,
	})
```

- **Only what the response shows.** A column the response leaves out (credentials, internal state) is
  never filterable or sortable, so filtering cannot reveal anything a caller cannot already see. A key
  that is not a model column (computed, like a wallet label) is skipped.
- **Which keys.** The response's keys are worked out exactly as encoding/json writes them: `json:"-"`
  leaves a field out (`json:"-,"` names it `-`); an embedded struct, or pointer to one, without a json
  name has its fields promoted, while one with a json name is a nested object; of fields sharing a key
  the shallowest wins, then the one named by a tag, and if several are left, none is written (so a
  struct embedded twice at one depth writes none of its fields); a json name encoding/json rejects is
  replaced by the Go name. A test checks this against `json.Marshal`. A DTO with its own `MarshalJSON` or `MarshalText` (including one
  promoted from an embedded type such as `time.Time`, or a slice type) is refused: its output cannot
  be known.
- **Matching.** A key matches a column only when it is exactly the name of a column GORM reads
  (not `gorm:"-"`, `"-:all"` or write-only `"<-"`), or through a
  `listquery:"column"` tag, which must name a real column (a typo is an error). The Go field name is
  never used: a field shown under its own key, such as a masked `AccountNumber` written as
  `account_last4`, does not make `account_number` filterable. `listquery:"-"` opts a field out (it still
  hides deeper fields of its key, as in the response). Parameter names are the column names:
  ``CountryISO string `json:"country_iso" listquery:"country"` `` is filtered as `eq__country`.
- **Operations by type.** The Go type decides, and when the model declares the database type
  (`gorm:"type:..."`) that must agree: a `string` declared `uuid`, an enum or `inet` gets nothing, since
  text operations would fail in the database.

  | Column type | Operations |
  |---|---|
  | text (`string`, `sql.NullString`; declared varchar, char, text, citext, …) | `eq`, `neq`, `in`, `nin`, `like`, `ilike` |
  | numbers (declared int, bigint, numeric, real, …) | `eq`, `neq`, `in`, `nin`, `gt`, `gte`, `lt`, `lte`, `btwn` |
  | dates and times (`time.Time`, `sql.NullTime`; declared timestamp, date, …; values parsed and compared in UTC) | `eq`, `gt`, `gte`, `lt`, `lte`, `btwn` |
  | booleans | `eq` |
  | anything else: JSON, arrays (`text[]`), maps, other structs, uuid, enums, a GORM serializer, any type with its own `driver.Valuer` or `GormDBDataType` | none: not filterable or sortable |

- **Overrides** in `Defaults`: `Only` keeps just the listed columns, `Exclude` leaves columns out, and
  `Ops` narrows a column to some of the operations its type allows (an empty list makes it sortable
  only). Naming a column the response does not show, one its type makes neither filterable nor
  sortable, one `Only`/`Exclude` leaves out (in `Ops`), or an operation its type does not allow, is an
  error. Every `DefaultSort` column must be one the spec can sort by: the default order
  cannot use a column the response leaves out.
- **Everything else is unchanged:** column names come from the model, never the request; values are
  bound and typed; `size` is capped at `MaxSize`; the sort ends on a unique column; anything not
  allowed is a 400.
- **For reviewers:** adding a field to a DTO makes it filterable and sortable from that day. That is
  the point, but it means a DTO change is also a change to what a list can be filtered by.

Why only for small tables: a caller can filter or sort by any shown column, indexed or not. On a
table of a few hundred rows that costs nothing; on a table of millions it reads the whole table.

### Written by hand, with an index check: large tables

For large tables write the spec by hand, allowing only columns the indexes serve, and check it
against the real indexes at startup:

```go
var payoutList = listquery.Spec{
	Filters: map[string]listquery.Filter{
		"status":           {Column: "status", Ops: []listquery.Op{listquery.Eq, listquery.In}},
		"provider_receipt": {Column: "provider_receipt", Ops: []listquery.Op{listquery.Eq}},
	},
	Sorts:       map[string]string{"created_at": "created_at"},
	DefaultSort: []listquery.Sort{{Column: "created_at", Desc: true}, {Column: "id", Desc: true}},
	DefaultSize: 50,
	MaxSize:     200,
}

// The base query always fixes purpose_code and country, so an index on
// (purpose_code, country, created_at) serves a sort by created_at.
if err := payoutList.ValidateIndexes(db, "payouts", "purpose_code", "country"); err != nil {
	log.Fatal(err) // e.g. sort created_at: no index of payouts starts with "created_at"
}
```

`ValidateIndexes(db, table, scope...)`:

- reads the indexes Postgres really has (from its catalog), not the model's tags, so it also sees
  indexes created by migrations;
- requires every filter column, every sort column and the default sort's first column to be the first
  column of a valid index, or to follow only `scope` columns in one (`scope` is the columns the base
  query always fixes with equality);
- requires a **btree** index for sorts and for range filters (`gt`, `gte`, `lt`, `lte`, `btwn`): it is
  the only kind that returns rows in order or by range. An equality filter (`eq`, `in`) is also served
  by a hash index. GIN, GiST, BRIN and other kinds are not counted;
- ignores partial indexes (`WHERE ...`), which do not cover every row, and `INCLUDE` columns, which
  are stored in an index but cannot be searched or sorted by; an expression column, or a column
  indexed with a non-default operator class (`text_pattern_ops`) or another collation
  (`COLLATE "C"`), ends what an index can serve, since plain comparisons and `ORDER BY` cannot use it;
- refuses `like`, `ilike`, `neq` and `nin` filters: they match most of a table, so no index narrows
  them and on a large table they read every row;
- reads `table` as Postgres reads a name: it may be schema-qualified (`public.payouts`), and a
  mixed-case name must be given in double quotes (`"Payouts"`);
- works with any spec, including one from `SpecFrom`;
- checks nothing on databases other than Postgres (SQLite in tests) and returns nil there.

## Rules

- Only filters and sorts in the `Spec` are accepted; anything else with `__`, an unknown `orderby`, or an
  operation not allowed on a column is a `ValidationError`. Parameters without `__` (such as
  `country_iso`) are left to the endpoint.
- Column names come only from the `Spec` and are quoted by GORM; values are always bound parameters, and
  are converted to the model field's type (times in UTC, numbers within the column's size, booleans) before
  use. Values are trimmed; `in`/`nin`/`btwn` values cannot be empty.
- `page`, `size`, `orderby`, `after` and every filter may be given once.
- A number must fit the column, not just the Go type: a Go `int` declared `integer` holds 32 bits, a
  `uint` stops at the int64 maximum (databases have no unsigned 64-bit integer), `numeric(12,2)` holds
  ten digits before the point, and `NaN` or infinities are refused. Anything else is a 400, never a
  database error.
- A cursor belongs to the sort and filters it was made with; sending it with others is a `ValidationError`.
- `page` from 1, `size` from 1 to `MaxSize`, offset at most 1,000,000; never silently replaced.
- `orderby=name` or `orderby=-name` (descending), comma-separated; the default sort's last (unique)
  column is always appended so pages never overlap or skip rows.
- That last column must be unique on its own: the model's only primary key (usually `id`), a `unique`
  field, or the only field of a unique index. One column of a composite key is not enough: give the
  table an `id`. A spec that breaks this is refused (by `Validate`, and by every `List` call).
- `like` / `ilike` match "contains"; `%` and `_` in the value are literal. They are allowed only on
  text fields. `btwn=from,to` is from-inclusive, to-exclusive. `in` / `nin` take up to 200
  comma-separated values.
- A date without a time is midnight UTC at the start of that day: `lte__created_at=2026-12-01` leaves
  out the rest of 1 December. For whole days use `lt__created_at=2026-12-02`, or
  `btwn__created_at=2026-12-01,2026-12-02`.
- Filters are applied in parameter-name order, so the SQL and the first error reported are the same
  on every request.

## Test

```sh
go test ./...                                   # SQLite
LISTQUERY_POSTGRES_DSN="host=... dbname=..." go test ./...   # and Postgres
```

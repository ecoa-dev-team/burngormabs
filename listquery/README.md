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

var purposes []models.PayoutPurpose
base := db.Where("country = ?", country) // the endpoint's own scoping
count, err := listquery.List(ctx, base, payoutPurposeList, ctx.Request.URL.Query(), &purposes)
if listquery.IsValidationError(err) {
	// 400, naming err.(*listquery.ValidationError).Param
}
```

For tables that grow without limit (transactions, payouts, outbox), use `ListKeyset`: no count, and an
`after` cursor (returned as the next cursor) instead of `page`, so each page costs the same however deep
it is. Index the sort columns, and make them NOT NULL (a nullable keyset sort column is refused). The base
query must not have its own `ORDER BY`; the cursor only works with the Spec's order.

To read into a DTO, set the model on the base query (`db.Model(&models.Payout{})`) and pass a slice of the
DTO as `out`; filters are typed from the model, and for `ListKeyset` the DTO must include the sort columns.

## Rules

- Only filters and sorts in the `Spec` are accepted; anything else with `__`, an unknown `orderby`, or an
  operation not allowed on a column is a `ValidationError`. Parameters without `__` (such as
  `country_iso`) are left to the endpoint.
- Column names come only from the `Spec` and are quoted by GORM; values are always bound parameters, and
  are converted to the model field's type (times in UTC, numbers within the column's size, booleans) before
  use. Values are trimmed; `in`/`nin`/`btwn` values cannot be empty.
- `page`, `size`, `orderby`, `after` and every filter may be given once.
- A cursor belongs to the sort and filters it was made with; sending it with others is a `ValidationError`.
- `page` from 1, `size` from 1 to `MaxSize`, offset at most 1,000,000; never silently replaced.
- `orderby=name` or `orderby=-name` (descending), comma-separated; the default sort's last (unique)
  column is always appended so pages never overlap or skip rows.
- That last column must be unique on its own, usually the `id` primary key. One column of a composite
  key is not enough: give the table an `id`.
- `like` / `ilike` match "contains"; `%` and `_` in the value are literal. `btwn=from,to` is
  from-inclusive, to-exclusive. `in` / `nin` take up to 200 comma-separated values.

## Test

```sh
go test ./...                                   # SQLite
LISTQUERY_POSTGRES_DSN="host=... dbname=..." go test ./...   # and Postgres
```

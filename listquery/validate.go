package listquery

import (
	"database/sql"
	"fmt"
	"reflect"
	"sort"

	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// Validate checks spec against the model it lists, so a service can refuse to start with a bad spec
// instead of failing on the first request. List runs the same checks on every call:
//   - DefaultSort's last column is unique on its own: the model's only primary key, a `unique` field,
//     or the only field of a unique index. One column of a composite key is not enough.
//   - like and ilike are only allowed on text fields (on Postgres, LOWER() of a number fails).
func (s Spec) Validate(db *gorm.DB, model any) error {
	sch, err := parseSchema(db, model)
	if err != nil {
		return err
	}
	return s.validate(sch)
}

// ValidateKeyset is Validate for a spec used with ListKeyset, which also needs every column it can
// sort by to be NOT NULL in the model (`gorm:"not null"` or the primary key): a NULL never compares as
// before or after a cursor, so rows holding one would be skipped without an error. ListKeyset runs
// the same checks on every call.
func (s Spec) ValidateKeyset(db *gorm.DB, model any) error {
	sch, err := parseSchema(db, model)
	if err != nil {
		return err
	}
	return s.validateKeyset(sch)
}

func (s Spec) validate(sch *schema.Schema) error {
	if err := s.check(); err != nil {
		return err
	}
	tie := s.DefaultSort[len(s.DefaultSort)-1].Column
	if !uniqueOnItsOwn(sch, tie) {
		return fmt.Errorf("listquery: DefaultSort must end on a column unique on its own (the primary key, "+
			"a `unique` field or a single-column unique index of %s); %q is not", sch.Name, tie)
	}
	names := make([]string, 0, len(s.Filters))
	for name := range s.Filters {
		names = append(names, name)
	}
	sort.Strings(names) // the same error on every run when several filters are wrong
	for _, name := range names {
		f := s.Filters[name]
		field := sch.LookUpField(f.Column)
		if field == nil || isText(field.FieldType) {
			continue
		}
		for _, op := range f.Ops {
			if op == Like || op == Ilike {
				return fmt.Errorf("listquery: filter %q allows %s, but %q is not a text field of %s",
					name, op, f.Column, sch.Name)
			}
		}
	}
	return nil
}

func (s Spec) validateKeyset(sch *schema.Schema) error {
	if err := s.validate(sch); err != nil {
		return err
	}
	columns := make([]string, 0, len(s.Sorts)+len(s.DefaultSort))
	for _, column := range s.Sorts {
		columns = append(columns, column)
	}
	for _, sort := range s.DefaultSort {
		columns = append(columns, sort.Column)
	}
	for _, column := range columns {
		field := sch.LookUpField(column)
		if field == nil {
			return fmt.Errorf("listquery: keyset sort column %q is not a field of %s", column, sch.Name)
		}
		if nullable(field) || !field.NotNull && !field.PrimaryKey {
			return fmt.Errorf("listquery: keyset sort column %q can be NULL; sort by NOT NULL columns and "+
				"mark them `gorm:\"not null\"` in %s", column, sch.Name)
		}
	}
	return nil
}

func uniqueOnItsOwn(sch *schema.Schema, column string) bool {
	field := sch.LookUpField(column)
	if field == nil {
		return false
	}
	if field.PrimaryKey && len(sch.PrimaryFields) == 1 || field.Unique {
		return true
	}
	for _, index := range sch.ParseIndexes() {
		if index.Class == "UNIQUE" && index.Where == "" && len(index.Fields) == 1 &&
			index.Fields[0].Field == field {
			return true
		}
	}
	return false
}

var nullStringType = reflect.TypeOf(sql.NullString{})

func isText(t reflect.Type) bool {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.Kind() == reflect.String || t == nullStringType
}

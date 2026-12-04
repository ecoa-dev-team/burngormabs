package listquery

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"gorm.io/gorm/schema"
)

type jfInner struct {
	A string `json:"a"`
	B string
}

type jfOther struct {
	A string `json:"a"`
	C string `json:"c"`
}

type jfTagged struct {
	D string `json:"d"`
}

type jfUntagged struct {
	D string
}

type jfDTO struct {
	*jfInner
	jfOther
	jfTagged
	jfUntagged
	E   string `json:"-,"` //nolint:staticcheck // the name "-", which jsonFields must handle
	F   string `json:"-"`
	G   string `json:",omitempty"`
	h   string
	Sub jfInner `json:"sub"`
	B   string  `json:"b2"`
}

// jfAudit is embedded twice at the same depth (through jfViewA and jfViewB): encoding/json writes
// neither copy of created_by.
type jfAudit struct {
	CreatedBy string `json:"created_by"`
}

type jfViewA struct{ jfAudit }

type jfViewB struct{ jfAudit }

type jfTwice struct {
	ID int `json:"id"`
	jfViewA
	jfViewB
}

// jfBadTag has a json name encoding/json rejects, so it writes the Go name.
type jfBadTag struct {
	Password string `json:"pass'word"` //nolint:staticcheck // a name encoding/json rejects, which jsonFields must handle
	Other    string `json:"other"`
}

type jfShadow struct {
	jfInner
	A string `json:"a"`
}

// TestJSONFieldsMatchEncodingJSON checks jsonFields against what json.Marshal really writes.
func TestJSONFieldsMatchEncodingJSON(t *testing.T) {
	for _, v := range []any{
		jfDTO{jfInner: &jfInner{}, G: "set so omitempty writes it", h: "unexported, never written"},
		jfShadow{},
		jfInner{},
		jfTwice{},
		jfBadTag{},
	} {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var written map[string]any
		if err := json.Unmarshal(raw, &written); err != nil {
			t.Fatal(err)
		}
		want := slices.Sorted(func(yield func(string) bool) {
			for k := range written {
				if !yield(k) {
					return
				}
			}
		})
		var got []string
		for _, f := range jsonFields(reflect.TypeOf(v)) {
			got = append(got, f.name)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%T: jsonFields %v, json.Marshal writes %v", v, got, want)
		}
	}
}

func TestTypedValueHonoursADeclaredUnsignedColumn(t *testing.T) {
	uintType := reflect.TypeOf(uint64(0))
	unsigned := &schema.Field{FieldType: uintType, DataType: "bigint unsigned",
		TagSettings: map[string]string{"TYPE": "bigint unsigned"}}
	if _, err := typedValue(unsigned, "18446744073709551615"); err != nil {
		t.Errorf("a bigint unsigned column holds the uint64 maximum: %v", err)
	}
	small := &schema.Field{FieldType: uintType, DataType: "int unsigned",
		TagSettings: map[string]string{"TYPE": "int unsigned"}}
	if _, err := typedValue(small, "4294967295"); err != nil {
		t.Errorf("an int unsigned column holds 2^32-1: %v", err)
	}
	if _, err := typedValue(small, "4294967296"); err == nil {
		t.Error("an int unsigned column stops at 2^32-1")
	}
	signed := &schema.Field{FieldType: uintType, DataType: "uint", TagSettings: map[string]string{}}
	if _, err := typedValue(signed, "18446744073709551615"); err == nil {
		t.Error("an untagged uint column (bigint on Postgres) stops at the int64 maximum")
	}
}

package couchdb

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"

	"rowsmith/internal/driver"
)

// decodeOrdered reads one JSON value keeping object keys in document order:
// objects become driver.Doc, numbers json.Number.
func decodeOrdered(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := readValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("unexpected data after the JSON value")
	}
	return v, nil
}

func readValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			d := driver.Doc{Values: map[string]any{}}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				k, _ := kt.(string)
				v, err := readValue(dec)
				if err != nil {
					return nil, err
				}
				if _, dup := d.Values[k]; !dup {
					d.Keys = append(d.Keys, k)
				}
				d.Values[k] = v
			}
			_, err := dec.Token() // }
			return d, err
		case '[':
			arr := []any{}
			for dec.More() {
				v, err := readValue(dec)
				if err != nil {
					return nil, err
				}
				arr = append(arr, v)
			}
			_, err := dec.Token() // ]
			return arr, err
		}
		return nil, fmt.Errorf("unexpected %v", t)
	}
	return tok, nil
}

// docOf reads a document; anything but an object is an error.
func docOf(raw json.RawMessage) (driver.Doc, error) {
	v, err := decodeOrdered(raw)
	if err != nil {
		return driver.Doc{}, err
	}
	d, ok := v.(driver.Doc)
	if !ok {
		return driver.Doc{}, errors.New("not a JSON object")
	}
	return d, nil
}

// cell turns a decoded JSON value into a grid cell.
func cell(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return driver.EncodeInt(i)
		}
		if !strings.ContainsAny(string(x), ".eE") {
			return string(x) // an integer beyond 64 bits
		}
		f, err := x.Float64()
		if err != nil {
			return string(x)
		}
		return driver.EncodeFloat(f)
	case string:
		return driver.EncodeText(x)
	case driver.Doc:
		out := driver.Doc{Keys: x.Keys, Values: make(map[string]any, len(x.Values))}
		for k, e := range x.Values {
			out.Values[k] = cell(e)
		}
		return out
	case map[string]any:
		d := driver.Doc{Values: map[string]any{}}
		for k, e := range x {
			d.Keys = append(d.Keys, k)
			d.Values[k] = cell(e)
		}
		sort.Strings(d.Keys)
		return d
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = cell(e)
		}
		return out
	}
	return v
}

// ---- inferred columns ---------------------------------------------------------------

func kindOfValue(v any) driver.ValueKind {
	switch x := v.(type) {
	case nil:
		return ""
	case json.Number:
		if _, err := x.Int64(); err == nil || !strings.ContainsAny(string(x), ".eE") {
			return driver.KindInt
		}
		return driver.KindFloat
	case string:
		return driver.KindString
	case bool:
		return driver.KindBool
	case driver.Doc, map[string]any:
		return driver.KindObject
	case []any:
		return driver.KindArray
	}
	return driver.KindOther
}

// typeName is the hint shown for a kind: JSON's types.
func typeName(k driver.ValueKind) string {
	switch k {
	case driver.KindInt:
		return "integer"
	case driver.KindFloat:
		return "number"
	case driver.KindString:
		return "string"
	case driver.KindBool:
		return "boolean"
	case driver.KindObject:
		return "object"
	case driver.KindArray:
		return "array"
	}
	return "mixed"
}

// merge combines the kinds a field has in several documents.
func merge(a, b driver.ValueKind) driver.ValueKind {
	switch {
	case a == "" || a == b:
		return b
	case b == "":
		return a
	case (a == driver.KindInt && b == driver.KindFloat) || (a == driver.KindFloat && b == driver.KindInt):
		return driver.KindFloat
	}
	return driver.KindOther
}

func column(name string, k driver.ValueKind) driver.Column {
	if k == "" {
		k = driver.KindOther
	}
	t := typeName(k)
	return driver.Column{Name: name, Type: t, BaseType: t, Kind: k, Nullable: true}
}

// inferColumns lists _id and _rev, then every field the documents have, in
// the order first seen, typed by their values.
func inferColumns(docs []driver.Doc) []driver.Column {
	cols := []driver.Column{
		{Name: "_id", Type: "string", BaseType: "string", Kind: driver.KindString, PrimaryKey: true},
		{Name: "_rev", Type: "string", BaseType: "string", Kind: driver.KindString, Comment: "the revision the document was read at; saving checks it"},
	}
	var order []string
	kinds := map[string]driver.ValueKind{}
	seen := map[string]bool{}
	for _, d := range docs {
		for _, k := range d.Keys {
			if k == "_id" || k == "_rev" || k == "_attachments" || k == "_conflicts" || k == "_deleted" {
				continue
			}
			if !seen[k] {
				seen[k] = true
				order = append(order, k)
			}
			kinds[k] = merge(kinds[k], kindOfValue(d.Values[k]))
		}
	}
	for _, k := range order {
		cols = append(cols, column(k, kinds[k]))
	}
	return cols
}

// ---- values from the grid, imports and migrations ---------------------------------------

// inputValue turns an edited or imported cell into the JSON value stored in
// the document, using the column's kind.
func inputValue(col *driver.Column, v any) (any, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case map[string]any:
		switch {
		case x["$null"] == true:
			return nil, nil
		case x["$default"] == true || x["$expr"] != nil:
			return nil, fmt.Errorf("field %s: documents take values, not expressions", col.Name)
		case x["$bin"] != nil:
			b64, _ := x["$bin"].(string)
			if _, err := base64.StdEncoding.DecodeString(b64); err != nil {
				return nil, fmt.Errorf("field %s: invalid binary value", col.Name)
			}
			return b64, nil
		case x["$geo"] != nil:
			return x["$geo"], nil // GeoJSON, as it is
		case x["$text"] != nil:
			return nil, fmt.Errorf("field %s: the value was cut short and can't be saved", col.Name)
		}
		return x, nil
	case driver.LongText:
		return x.Text, nil
	case driver.LargeBinary:
		return base64.StdEncoding.EncodeToString(x.Data), nil
	case []byte:
		return base64.StdEncoding.EncodeToString(x), nil
	case float64:
		if col.Kind == driver.KindInt && x == math.Trunc(x) && math.Abs(x) < 1e15 {
			return json.Number(strconv.FormatInt(int64(x), 10)), nil
		}
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, fmt.Errorf("field %s: %v can't be stored in JSON", col.Name, x)
		}
		return x, nil
	case string:
		s := strings.TrimSpace(x)
		switch col.Kind {
		case driver.KindInt, driver.KindFloat, driver.KindDecimal:
			if s == "" {
				return nil, nil
			}
			if _, err := strconv.ParseFloat(s, 64); err != nil {
				return nil, fmt.Errorf("field %s: %q is not a number", col.Name, x)
			}
			return json.Number(s), nil
		case driver.KindBool:
			b, err := strconv.ParseBool(s)
			if err != nil {
				return nil, fmt.Errorf("field %s: %q is not true or false", col.Name, x)
			}
			return b, nil
		case driver.KindObject, driver.KindArray, driver.KindJSON, driver.KindOther:
			if (strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[")) && json.Valid([]byte(s)) {
				return json.RawMessage(s), nil
			}
		}
		return x, nil
	}
	return v, nil
}

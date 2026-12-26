package api

import (
	"fmt"
	"reflect"
	"strings"
)

// Sparse fieldsets (#59): list endpoints accept ?fields=a,b,c to return only
// the requested fields on each item, shrinking mobile and dashboard payloads.
// Field names are the JSON keys of the item type; unknown names are rejected
// with 400 before the store is queried, so a typo never silently returns an
// empty object.

// jsonFieldNames returns the JSON field names of a struct type (the part
// before any comma in each `json` tag, skipping unexported fields, "-" and
// anonymous embeds with no tag).
func jsonFieldNames(v any) []string {
	t := reflect.TypeOf(v)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	names := make([]string, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name := strings.Split(f.Tag.Get("json"), ",")[0]
		if name == "-" {
			continue
		}
		if name == "" {
			if f.Anonymous {
				continue
			}
			name = f.Name
		}
		names = append(names, name)
	}
	return names
}

// parseFields validates the ?fields= query parameter against allowed JSON field
// names. An empty value means no projection and returns (nil, nil). Duplicates
// are harmless; an empty entry or an unknown field returns an error.
func parseFields(raw string, allowed []string) (map[string]struct{}, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	ok := make(map[string]struct{}, len(allowed))
	for _, name := range allowed {
		ok[name] = struct{}{}
	}
	out := make(map[string]struct{})
	for _, part := range strings.Split(raw, ",") {
		name := strings.TrimSpace(part)
		if name == "" {
			return nil, fmt.Errorf("fields contains an empty field name")
		}
		if _, exists := ok[name]; !exists {
			return nil, fmt.Errorf("unknown field %q", name)
		}
		out[name] = struct{}{}
	}
	return out, nil
}

// projectFields converts each item to a map containing only the requested JSON
// fields. Values keep their Go types (so int64 amounts are not round-tripped
// through float64), and a nil slice stays nil so an empty page keeps its
// existing JSON shape.
func projectFields[T any](items []T, fields map[string]struct{}) []map[string]any {
	if items == nil {
		return nil
	}
	out := make([]map[string]any, len(items))
	for i, item := range items {
		rv := reflect.ValueOf(item)
		for rv.Kind() == reflect.Pointer {
			if rv.IsNil() {
				break
			}
			rv = rv.Elem()
		}
		rt := rv.Type()
		m := make(map[string]any, len(fields))
		for j := 0; j < rt.NumField(); j++ {
			f := rt.Field(j)
			if !f.IsExported() {
				continue
			}
			name := strings.Split(f.Tag.Get("json"), ",")[0]
			if name == "-" {
				continue
			}
			if name == "" {
				if f.Anonymous {
					continue
				}
				name = f.Name
			}
			if _, wanted := fields[name]; !wanted {
				continue
			}
			m[name] = rv.Field(j).Interface()
		}
		out[i] = m
	}
	return out
}

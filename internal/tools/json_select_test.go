package tools

import (
	"encoding/json/v2"
	"reflect"
	"testing"
)

func TestSelectJSONPathMultiFieldAndProjections(t *testing.T) {
	raw := `{
		"status": "ok",
		"total": 3,
		"meta": {"source": "api", "version": 2, "a.b": "dotted"},
		"items": [
			{"id": 1, "title": "One", "heat": 100, "author": {"name": "Alice"}},
			{"id": 2, "title": "Two", "heat": 90, "author": {"name": "Bob"}},
			{"id": 3, "title": "Three", "heat": 80, "author": {"name": "Carol"}}
		],
		"empty": []
	}`
	var root any
	if err := json.Unmarshal([]byte(raw), &root); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		expr string
		want any
		ok   bool
	}{
		{
			name: "comma separated top-level fields",
			expr: "status, total",
			want: map[string]any{"status": "ok", "total": float64(3)},
			ok:   true,
		},
		{
			name: "comma separated nested paths",
			expr: "meta.source, total",
			want: map[string]any{"meta.source": "api", "total": float64(3)},
			ok:   true,
		},
		{
			name: "bracket list on object",
			expr: "meta.[source, version]",
			want: map[string]any{"source": "api", "version": float64(2)},
			ok:   true,
		},
		{
			name: "array slice bracket projection",
			expr: "items[0:2].[title, heat]",
			want: []any{
				map[string]any{"title": "One", "heat": float64(100)},
				map[string]any{"title": "Two", "heat": float64(90)},
			},
			ok: true,
		},
		{
			name: "array slice brace projection with aliases and nested paths",
			expr: "items[0:2].{name:title, by:author.name}",
			want: []any{
				map[string]any{"name": "One", "by": "Alice"},
				map[string]any{"name": "Two", "by": "Bob"},
			},
			ok: true,
		},
		{
			name: "array slice brace projection without aliases",
			expr: "items[1:3].{id, title}",
			want: []any{
				map[string]any{"id": float64(2), "title": "Two"},
				map[string]any{"id": float64(3), "title": "Three"},
			},
			ok: true,
		},
		{
			name: "quoted key with dot",
			expr: "meta['a.b']",
			want: "dotted",
			ok:   true,
		},
		{
			name: "dollar prefix compatibility",
			expr: "$.items[0].title",
			want: "One",
			ok:   true,
		},
		{
			name: "empty array projection returns empty slice",
			expr: "empty[0:5].{id, title}",
			want: []any{},
			ok:   true,
		},
		{
			name: "missing fields in projection returns false",
			expr: "items[0:2].[nonexistent, missing]",
			ok:   false,
		},
		{
			name: "unclosed brace returns false",
			expr: "items[0:2].{title, heat",
			ok:   false,
		},
		{
			name: "negative index returns false",
			expr: "items[-1]",
			ok:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := SelectJSONPath(root, tc.expr)
			if ok != tc.ok {
				t.Fatalf("SelectJSONPath(%q) ok=%v, want %v (got=%#v)", tc.expr, ok, tc.ok, got)
			}
			if tc.ok && !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("SelectJSONPath(%q)\ngot:  %#v\nwant: %#v", tc.expr, got, tc.want)
			}
		})
	}
}

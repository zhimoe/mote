package tools

import (
	"encoding/json/v2"
	"reflect"
	"testing"
	"unicode/utf8"
)

func FuzzSelectJSONPath(f *testing.F) {
	f.Add(`{"a":[{"b":1}]}`, `a[0].b`)
	f.Add(`{"status":"ok","total":3,"meta":{"source":"api","a.b":"dotted"},"items":[{"title":"One","heat":100},{"title":"Two","heat":90}],"empty":[]}`, `items[0:2].{name:title, heat}`)
	f.Add(`{"status":"ok","total":3,"meta":{"source":"api","a.b":"dotted"},"items":[{"title":"One","heat":100}],"empty":[]}`, `items[0:5].[title, heat]`)
	f.Add(`{"meta":{"a.b":"dotted"}}`, `meta['a.b']`)
	f.Add(`{"a":1,"b":2}`, `a, b`)
	f.Add(`{"items":[{"id":1,"author":{"name":"Alice"}}]}`, `$.items[0].{id, by:author.name}`)
	f.Add(`{"empty":[]}`, `empty[0:5].{id, title}`)
	f.Add(`[]`, `a[0:5].{x:a}`)
	f.Add(`{"a":1}`, `items[0:2].{title, heat`)

	f.Fuzz(func(t *testing.T, raw, expr string) {
		if len(raw) > 16<<10 || len(expr) > 512 {
			t.Skip()
		}
		// Tool arguments arrive from decoded JSON, so expressions are always
		// valid UTF-8 in production.
		if !utf8.ValidString(expr) {
			t.Skip()
		}
		var doc any
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			t.Skip()
		}

		got, ok := SelectJSONPath(doc, expr)
		if !ok && got != nil {
			t.Fatalf("failed selection returned non-nil value %#v for expr %q", got, expr)
		}

		again, okAgain := SelectJSONPath(doc, expr)
		if ok != okAgain || !reflect.DeepEqual(got, again) {
			t.Fatalf("SelectJSONPath not deterministic for expr %q: (%#v, %v) vs (%#v, %v)", expr, got, ok, again, okAgain)
		}

		if ok {
			if _, err := json.Marshal(got); err != nil {
				t.Fatalf("selection result for expr %q is not JSON-marshalable: %v", expr, err)
			}
			_ = SummarizeJSONStructure(got, 0)
		}
	})
}

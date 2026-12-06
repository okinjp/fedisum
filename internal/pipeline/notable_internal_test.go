package pipeline

import "testing"

// A reduce reply whose notable list has non-object elements (gpt-oss on
// Groq interleaved "" between the objects, 2026-12-06) still decodes: only
// those elements are dropped.
func TestDecodeNotableLenient(t *testing.T) {
	reply := `{"headline":"h","topics":[{"title":"t","summary":"s","from":[0],"importance":3}],` +
		`"notable":[{"note_id":"a1","reason":"r1"},"",{"note_id":"b2","reason":"r2"},"",null,5,[],true,{"note_id":7,"reason":"bad type"},{"note_id":"c3"}]}`
	var out reduceOut
	if err := decode(reply, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Headline != "h" || len(out.Topics) != 1 {
		t.Errorf("rest of the reply lost: %+v", out)
	}
	want := []notable{{"a1", "r1"}, {"b2", "r2"}, {"c3", ""}}
	if len(out.Notable) != len(want) {
		t.Fatalf("notable %+v, want %+v", out.Notable, want)
	}
	for i, n := range want {
		if out.Notable[i] != n {
			t.Errorf("notable[%d] = %+v, want %+v", i, out.Notable[i], n)
		}
	}

	// absent / null / empty: no notable, no error
	for _, s := range []string{`{"headline":"h"}`, `{"headline":"h","notable":null}`, `{"headline":"h","notable":[]}`, `{"headline":"h","notable":["",""]}`} {
		var o reduceOut
		if err := decode(s, &o); err != nil || len(o.Notable) != 0 {
			t.Errorf("%s: %+v %v", s, o.Notable, err)
		}
	}
	// a notable that is not a list at all is still a bad reply (JSON retry)
	var o reduceOut
	if err := decode(`{"headline":"h","notable":"x"}`, &o); err == nil {
		t.Error("notable as a string accepted")
	}
}

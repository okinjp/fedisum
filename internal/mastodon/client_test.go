package mastodon

import "testing"

func TestNextMaxID(t *testing.T) {
	cases := map[string]string{
		`<https://m.example/api/v1/timelines/home?limit=40&max_id=123>; rel="next", <https://m.example/api/v1/timelines/home?min_id=456>; rel="prev"`: "123",
		`<https://m.example/api/v1/timelines/home?min_id=456>; rel="prev"`:                                                                            "",
		`<https://m.example/x?max_id=9>; rel=next`:                                                                                                    "9",
		``: "",
	}
	for in, want := range cases {
		if got := NextMaxID(in); got != want {
			t.Errorf("NextMaxID(%q) = %q, want %q", in, got, want)
		}
	}
}

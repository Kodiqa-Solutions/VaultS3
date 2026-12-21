package metadata

import "testing"

func TestQuoteETag(t *testing.T) {
	cases := map[string]string{
		`0123abcd`:   `"0123abcd"`,
		`"0123abcd"`: `"0123abcd"`,
		`"ab-3"`:     `"ab-3"`,
		`W/"ab"`:     `W/"ab"`,
		``:           ``,
	}
	for in, want := range cases {
		if got := QuoteETag(in); got != want {
			t.Errorf("QuoteETag(%s) = %s, want %s", in, got, want)
		}
	}
}

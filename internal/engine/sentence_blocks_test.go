package engine

import "testing"

func TestIsTitleCaseNav(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{
			name: "title case headline with capitalised function word is nav",
			in:   "Apple Announces New iPhone Models With Faster Chips Today",
			want: true,
		},
		{
			name: "lowercase function word rescues sentence",
			in:   "Apple announces new iPhone models with faster chips today",
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTitleCaseNav(tc.in); got != tc.want {
				t.Errorf("isTitleCaseNav(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

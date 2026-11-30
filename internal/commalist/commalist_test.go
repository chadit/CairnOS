package commalist_test

import (
	"slices"
	"testing"

	"github.com/chadit/CairnOS/internal/commalist"
)

// Entries several rows expect back, named so each row reads as its input.
const (
	entryGo      = "go"
	entrySQLite  = "sqlite"
	noCommaEntry = "a;b c"
)

func TestSplit(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		raw  string
		want []string
	}{
		"empty input":                  {raw: "", want: nil},
		"blank input":                  {raw: " \t ", want: nil},
		"only commas":                  {raw: ",,", want: nil},
		"commas around blanks":         {raw: " , ,\t", want: nil},
		"single entry":                 {raw: entryGo, want: []string{entryGo}},
		"spaces after commas":          {raw: "HOME, USER", want: []string{"HOME", "USER"}},
		"tabs and newlines trimmed":    {raw: "\tgo\n,sqlite ", want: []string{entryGo, entrySQLite}},
		"empty entries dropped":        {raw: ",go,,sqlite,", want: []string{entryGo, entrySQLite}},
		"repeated entries kept":        {raw: "go,go", want: []string{entryGo, entryGo}},
		"inner whitespace kept":        {raw: "two words, three  spaced words", want: []string{"two words", "three  spaced words"}},
		"order kept":                   {raw: "zeta,alpha", want: []string{"zeta", "alpha"}},
		"other separators not a comma": {raw: noCommaEntry, want: []string{noCommaEntry}},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got := commalist.Split(tt.raw)
			if !slices.Equal(got, tt.want) || (got == nil) != (tt.want == nil) {
				t.Errorf("Split(%q) = %#v, want %#v", tt.raw, got, tt.want)
			}
		})
	}
}

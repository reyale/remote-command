package main

import (
	"strings"
	"testing"
)

func TestUnseen(t *testing.T) {
	long := strings.Repeat("line\n", 300)
	for _, x := range [][3]string{{"", "a", "a"}, {"a\n", "a\nb\n", "b\n"}, {"x" + long + "end\n", long + "end\nnew\n", "new\n"}, {"gone\n", "other\n", "other\n"}} {
		if got := unseen(x[0], x[1]); got != x[2] {
			t.Errorf("%.20q", got)
		}
	}
}

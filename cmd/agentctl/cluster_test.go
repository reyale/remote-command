package main

import "testing"

func TestExtURL(t *testing.T) {
	if got := extURL([]string{"/a b/kubectl", "x%y"}); got != "ext::/a% b/kubectl x%%y" {
		t.Error(got)
	}
}

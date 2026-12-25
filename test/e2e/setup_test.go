package main

import (
	"strings"
	"testing"
)

func TestManifests(t *testing.T) {
	text, err := fillIn(77)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(text, "tolerationSeconds: 77"); n != 4 {
		t.Errorf("the time is there %d times, want 4", n)
	}
}

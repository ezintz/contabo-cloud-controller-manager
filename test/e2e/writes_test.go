package main

import (
	"testing"
	"time"
)

// What the end-to-end test counts is only worth something if it would notice.
func TestAnalyse(t *testing.T) {
	const volume = `1 1000000000 a old
2 2000000000 a old
3 3000000000 a old
4 4000000000 b new
4 4100000000 a old
5 5000000000 b new
broken
`
	lines, damaged := parseLines(volume)
	if damaged != 1 || len(lines) != 6 {
		t.Fatalf("%d damaged of %d", damaged, len(lines))
	}
	confirmed := append([]line{{number: 6, pod: "old"}, {number: 5, pod: "old"}}, lines...)
	w := analyse(lines, confirmed, time.Unix(2, 500), "old")
	if w.confirmed != 8 || w.lost != 2 || w.duplicated != 1 || w.late != 1 || w.afterFault != 2 ||
		!w.firstNew.Equal(time.Unix(4, 0)) || !w.lastOld.Equal(time.Unix(4, 100000000)) {
		t.Errorf("got %+v", w)
	}
	if clean := analyse(lines[:4], lines[:4], time.Unix(2, 500), "old"); clean.lost+clean.duplicated+clean.late != 0 {
		t.Errorf("a clean handover: %+v", clean)
	}
}

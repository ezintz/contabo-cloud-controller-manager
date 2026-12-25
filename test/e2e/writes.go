package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// line is one write to a volume: number, time, node and the pod that wrote it.
type line struct {
	number int
	at     time.Time
	node   string
	pod    string
}

func parseLines(text string) (lines []line, damaged int) {
	for one := range strings.Lines(text) {
		f := strings.Fields(one)
		if len(f) == 0 {
			continue
		}
		if len(f) != 4 {
			damaged++
			continue
		}
		number, err := strconv.Atoi(f[0])
		nanos, err2 := strconv.ParseInt(f[1], 10, 64)
		if err != nil || err2 != nil {
			damaged++
			continue
		}
		lines = append(lines, line{number, time.Unix(0, nanos), f[2], f[3]})
	}
	return lines, damaged
}

// writes is what happened to one volume from the fault on.
type writes struct {
	confirmed  int       // lines a pod knows it wrote safely
	lost       int       // confirmed, but not on the volume
	duplicated int       // numbers that are there more than once
	late       int       // lines of the old pod behind the first one of the new pod
	afterFault int       // lines of the old pod after the fault
	damaged    int       // lines that cannot be read
	lastOld    time.Time // zero without one
	firstNew   time.Time
}

// analyse compares the volume with what the pods confirmed. Lines are in the order
// they reached the volume.
func analyse(volume, confirmed []line, fault time.Time, old string) writes {
	w := writes{confirmed: len(confirmed)}
	type key struct {
		pod    string
		number int
	}
	there, numbers := map[key]bool{}, map[int]int{}
	for _, l := range volume {
		there[key{l.pod, l.number}] = true
		if numbers[l.number]++; numbers[l.number] > 1 {
			w.duplicated++
		}
		switch {
		case l.pod != old:
			if w.firstNew.IsZero() {
				w.firstNew = l.at
			}
		default:
			w.lastOld = l.at
			if l.at.After(fault) {
				w.afterFault++
			}
			if !w.firstNew.IsZero() {
				w.late++
			}
		}
	}
	for _, l := range confirmed {
		if !there[key{l.pod, l.number}] {
			w.lost++
		}
	}
	return w
}

// readWrites reads the lines written to a volume after from.
func readWrites(dir, volume string, from time.Time) (onVolume, confirmed []line, damaged int, err error) {
	recent := func(path string) ([]line, error) {
		text, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		lines, bad := parseLines(string(text))
		damaged += bad
		for i, l := range lines {
			if !l.at.Before(from) {
				return lines[i:], err
			}
		}
		return nil, err
	}
	// What was confirmed first: a line written in between is then on the volume
	// and not yet confirmed, instead of the other way round.
	files, err := filepath.Glob(filepath.Join(dir, "confirmed", volume+".*"))
	if err != nil {
		return nil, nil, 0, err
	}
	for _, file := range files {
		lines, err := recent(file)
		if err != nil {
			return nil, nil, 0, err
		}
		confirmed = append(confirmed, lines...)
	}
	onVolume, err = recent(filepath.Join(dir, "volumes", volume, "log"))
	return onVolume, confirmed, damaged, err
}

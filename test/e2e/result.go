package main

import (
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
)

type check struct {
	ok   bool
	text string
}

type row struct {
	text  string
	after time.Duration
}

// result is one case. Its rows are times after the fault.
type result struct {
	name, title string
	fault       time.Time
	rows        []row
	checks      []check
	notes       []string
}

func (r *result) check(ok bool, format string, args ...any) {
	r.checks = append(r.checks, check{ok, fmt.Sprintf(format, args...)})
	mark := "ok    "
	if !ok {
		mark = "FAILED"
	}
	log.Printf("  %s %s", mark, fmt.Sprintf(format, args...))
}

func (r *result) note(format string, args ...any) {
	r.notes = append(r.notes, fmt.Sprintf(format, args...))
	log.Printf("  note: %s", fmt.Sprintf(format, args...))
}

func (r *result) row(text string, at time.Time) {
	r.rows = append(r.rows, row{text, at.Sub(r.fault)})
}

func (r *result) failed() bool {
	return slices.ContainsFunc(r.checks, func(c check) bool { return !c.ok })
}

func report(began time.Time, facts []string, cases []*result, pauses []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# End-to-end test of %s\n\nIt took %s.\n\n## Set-up\n\n", began.Format("2006-01-02 15:04"), time.Since(began).Round(time.Second))
	for _, f := range facts {
		fmt.Fprintf(&b, "- %s\n", f)
	}
	fmt.Fprintf(&b, "- settings of the program, all others are its defaults:\n\n```yaml\ntiming:\n%s```\n", timing)
	if len(pauses) > 0 {
		fmt.Fprintf(&b, "\n**Nothing was observed for a while, probably because this computer slept: %s. Times around that are wrong.**\n", strings.Join(pauses, "; "))
	}
	b.WriteString("\n## Summary\n\n| Case | Result |\n| --- | --- |\n")
	for _, c := range cases {
		verdict := "as promised"
		if c.failed() {
			verdict = "**FAILED**"
		}
		fmt.Fprintf(&b, "| %s: %s | %s |\n", c.name, c.title, verdict)
	}
	for _, c := range cases {
		fmt.Fprintf(&b, "\n## %s: %s\n", c.name, c.title)
		if len(c.rows) > 0 {
			slices.SortStableFunc(c.rows, func(a, b row) int { return int(a.after - b.after) })
			fmt.Fprintf(&b, "\nThe fault was at %s.\n\n| Seconds after the fault | |\n| ---: | --- |\n", c.fault.Format(time.TimeOnly))
			for _, r := range c.rows {
				fmt.Fprintf(&b, "| %.1f | %s |\n", r.after.Seconds(), r.text)
			}
		}
		b.WriteString("\n")
		for _, one := range c.checks {
			mark := "ok"
			if !one.ok {
				mark = "**FAILED**"
			}
			fmt.Fprintf(&b, "- %s: %s\n", mark, one.text)
		}
		for _, n := range c.notes {
			fmt.Fprintf(&b, "- %s\n", n)
		}
	}
	return b.String()
}

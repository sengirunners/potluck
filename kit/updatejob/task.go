package updatejob

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Task makes a job an ordinary scheduled one instead of the daily update: it
// has its own words and schedule, no time limit, and what it starts ends with
// it. Exactly one of Every and At is set.
//
// The schedule says when to look, not that a run is due: the program decides
// that from its own last run. Every task also starts when the scheduler loads
// it (login, boot, Install), because a time of day that passed while the
// machine was off is otherwise forgotten; and some systemd versions start it
// again when it is installed anew just after its hour. An interval counts from
// the last start, load included: allow a few seconds' slack when judging one,
// and give a long one as a shorter Every, or restarts keep putting it off.
type Task struct {
	About string        // one line: the units' description
	Every time.Duration // whole seconds, a minute or more
	At    *At
}

// At is a time of day on this machine's clock.
type At struct {
	Hour, Minute int
	Days         []time.Weekday // empty: every day
}

// check is an error for a task no scheduler could run, or whose words would
// end their line in a unit file and start another directive.
func (t *Task) check(sp Spec) error {
	if (t.Every != 0) == (t.At != nil) {
		return errors.New("a task needs an interval or a time of day, and not both")
	}
	if t.At == nil && (t.Every < time.Minute || t.Every%time.Second != 0) {
		return fmt.Errorf("a task cannot run every %s: whole seconds, a minute or more", t.Every)
	}
	if a := t.At; a != nil {
		if a.Hour < 0 || a.Hour > 23 || a.Minute < 0 || a.Minute > 59 {
			return fmt.Errorf("%02d:%02d is not a time of day", a.Hour, a.Minute)
		}
		for _, d := range a.Days {
			if d < time.Sunday || d > time.Saturday {
				return fmt.Errorf("%d is not a day of the week", int(d))
			}
		}
	}
	if len(sp.Argv) == 0 {
		return errors.New("a task needs a command")
	}
	text := append([]string{t.About, sp.Log}, sp.Argv...)
	for _, e := range sp.Env {
		text = append(text, e.Key, e.Value)
	}
	for _, s := range text {
		if !utf8.ValidString(s) || strings.ContainsFunc(s, unicode.IsControl) {
			return fmt.Errorf("a task's text must be UTF-8 with no line break or other control character: %q", s)
		}
	}
	for _, s := range []string{t.About, sp.Log} { // unquoted in a unit, where a last \ joins the next line
		if strings.HasSuffix(s, `\`) {
			return fmt.Errorf("a task's text cannot end in a backslash: %q", s)
		}
	}
	return nil
}

// days are the days it runs on, each once, in order; none means every day.
func (a *At) days() []time.Weekday {
	d := slices.Clone(a.Days)
	slices.Sort(d)
	return slices.Compact(d)
}

// description is About as a unit's Description: % is a specifier there.
func (t *Task) description() string { return strings.ReplaceAll(t.About, "%", "%%") }

// timer is the [Timer] section.
func (t *Task) timer() string {
	var b strings.Builder
	b.WriteString("[Timer]\n")
	if a := t.At; a != nil {
		var days []string
		for _, d := range a.days() {
			days = append(days, d.String()[:3])
		}
		on := strings.Join(days, ",")
		if on != "" {
			on += " "
		}
		fmt.Fprintf(&b, "OnCalendar=%s*-*-* %02d:%02d:00\n", on, a.Hour, a.Minute)
	} else {
		fmt.Fprintf(&b, "OnUnitActiveSec=%ds\n", int64(t.Every/time.Second))
	}
	b.WriteString("OnActiveSec=1s\n# The default lets a run be a minute late: too much for a short interval.\nAccuracySec=5s\n")
	return b.String()
}

// launchd is the task's part of the plist: when it runs, and at what priority.
func (t *Task) launchd() string {
	var b strings.Builder
	if a := t.At; a != nil {
		at := fmt.Sprintf("<key>Hour</key><integer>%d</integer><key>Minute</key><integer>%d</integer>", a.Hour, a.Minute)
		b.WriteString("  <key>StartCalendarInterval</key>\n")
		if days := a.days(); len(days) == 0 {
			b.WriteString("  <dict>" + at + "</dict>\n")
		} else {
			b.WriteString("  <array>\n")
			for _, d := range days {
				fmt.Fprintf(&b, "    <dict><key>Weekday</key><integer>%d</integer>%s</dict>\n", int(d), at)
			}
			b.WriteString("  </array>\n")
		}
	} else {
		fmt.Fprintf(&b, "  <key>StartInterval</key><integer>%d</integer>\n", int64(t.Every/time.Second))
	}
	b.WriteString("  <key>RunAtLoad</key><true/>\n  <key>LowPriorityIO</key><true/>\n  <key>Nice</key><integer>10</integer>\n")
	return b.String()
}

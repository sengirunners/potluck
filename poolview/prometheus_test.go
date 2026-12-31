package poolview_test

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/poolview"
)

func readDoc(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../docs/pool-view.md")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func prometheus(t *testing.T, v poolview.View) string {
	t.Helper()
	f, ok := poolview.FormatNamed("prometheus")
	if !ok {
		t.Fatal("no prometheus format")
	}
	b, err := f.Write(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// sampleLine is one sample of the text format: a metric name, labels whose
// values hold no raw quote, backslash or line break, and a number.
var sampleLine = regexp.MustCompile(`^[a-z_]+\{pool="(?:[^"\\\n]|\\["\\n])*"(?:,[a-z]+="(?:[^"\\\n]|\\["\\n])*")*\} -?[0-9.e+]+$`)

func TestPrometheusText(t *testing.T) {
	text := prometheus(t, poolview.Join(example()))
	for _, want := range []string{
		`potluck_pool_machine_up{pool="bakery",machine="old-laptop"} 0`,
		`potluck_pool_machine_up{pool="bakery",machine="studio"} 1`,
		`potluck_pool_machine_refusing{pool="bakery",machine="studio"} 1`,
		`potluck_pool_machine_slots_free{pool="bakery",machine="pool-mac",os="linux"} 1`,
		`potluck_pool_sandboxes{pool="bakery",machine="studio",state="stopped"} 1`,
		`potluck_pool_jobs{pool="bakery",phase="queued"} 1`,
		`potluck_pool_machine_jobs_running{pool="bakery",machine="pool-mac"} 1`,
		// The alert "jobs have waited over 10 minutes":
		// potluck_pool_job_queued_oldest_seconds > 600
		`potluck_pool_job_queued_oldest_seconds{pool="bakery"} 840`,
	} {
		if !strings.Contains(text, want+"\n") {
			t.Errorf("no %s in:\n%s", want, text)
		}
	}
	// A machine that is down has no refusing series: not known, not 0.
	if strings.Contains(text, `potluck_pool_machine_refusing{pool="bakery",machine="old-laptop"}`) {
		t.Error("a down machine's refusal is shown")
	}
	// Low cardinality: no job, handle, repository or holder is a label.
	for _, never := range []string{"41", "acme", "alice", "01JH", "test (linux)"} {
		if strings.Contains(text, never) {
			t.Errorf("%q is in the text", never)
		}
	}
	for _, l := range strings.Split(strings.TrimSpace(text), "\n") {
		if !strings.HasPrefix(l, "# ") && !sampleLine.MatchString(l) {
			t.Errorf("not a sample: %q", l)
		}
	}
}

// Jobs not known write no job series (an alert sees no data, not 0) and
// name the part; a name from outside is escaped and bounded.
func TestPrometheusUnknownAndEscaped(t *testing.T) {
	in := example()
	in.Jobs = nil
	in.Unknown = []string{"jobs: the pool's machine runs no runner broker for it"}
	in.Pool = "ba\"d\\pool\nx 1"
	in.Hosts = map[string]bool{strings.Repeat("m", 300) + "\"} 1\nevil 1": false}
	text := prometheus(t, poolview.Join(in))
	if strings.Contains(text, "potluck_pool_jobs{") || strings.Contains(text, "potluck_pool_job_queued_oldest_seconds{") {
		t.Errorf("job series without jobs:\n%s", text)
	}
	if !strings.Contains(text, `potluck_pool_unknown{pool="ba\"d\\pool\nx 1",part="jobs"} 1`) {
		t.Errorf("unknown part, escaped pool:\n%s", text)
	}
	for _, l := range strings.Split(strings.TrimSpace(text), "\n") {
		if !strings.HasPrefix(l, "# ") && !sampleLine.MatchString(l) {
			t.Errorf("not a sample: %q", l)
		}
		if len(l) > 600 {
			t.Errorf("an unbounded line: %d bytes", len(l))
		}
	}
	if strings.Contains(text, "\nevil 1") {
		t.Error("a machine name ended its line")
	}
}

func TestFormats(t *testing.T) {
	if f, ok := poolview.FormatNamed(""); !ok || f.Name != "json" {
		t.Errorf("default format %+v", f)
	}
	if _, ok := poolview.FormatNamed("yaml"); ok {
		t.Error("a format that is not there")
	}
	if poolview.FormatNames() != "json, prometheus" {
		t.Errorf("names %q", poolview.FormatNames())
	}
}

// A lender's words never make a series of their own: an os label is one of
// a few, and two values that clean to one label are one series.
func TestPrometheusLabelsAreBoundedAndOnce(t *testing.T) {
	in := example()
	slots := func(os string) *computeapi.RunTargetSlots {
		return &computeapi.RunTargetSlots{OS: os, Total: 2, Free: 1}
	}
	box := func(name, host, os string) computeapi.RunTargetView {
		return computeapi.RunTargetView{RunTarget: computeapi.RunTarget{Name: name, Kind: computeapi.RunTargetKindBox}, Host: host,
			Describe: &computeapi.RunTargetDescribe{Available: true, Size: &computeapi.RunTargetSize{Name: "s", OS: os}, Slots: slots(os)}}
	}
	long := strings.Repeat("m", 200)
	in.Targets = append(in.Targets, box("a@x", "x", "TempleOS 1"), box("b@x", "x", "TempleOS\x002"), box("c@x", "x", "Darwin"),
		box("d@"+long+"1", long+"1", "linux"), box("e@"+long+"2", long+"2", "linux"))
	text := prometheus(t, poolview.Join(in))
	seen := map[string]bool{}
	for _, l := range strings.Split(strings.TrimSpace(text), "\n") {
		if strings.HasPrefix(l, "# ") {
			continue
		}
		series, _, _ := strings.Cut(l, "} ")
		if seen[series] {
			t.Errorf("two samples of %s}", series)
		}
		seen[series] = true
		if m := regexp.MustCompile(`os="([^"]*)"`).FindStringSubmatch(l); m != nil && !slices.Contains([]string{"linux", "macos", "windows", "other"}, m[1]) {
			t.Errorf("os label %q: %s", m[1], l)
		}
	}
	for _, want := range []string{`potluck_pool_machine_slots{pool="bakery",machine="x",os="other"} 2`, `potluck_pool_machine_slots{pool="bakery",machine="x",os="macos"} 2`} {
		if !strings.Contains(text, want+"\n") {
			t.Errorf("no %s in:\n%s", want, text)
		}
	}
}

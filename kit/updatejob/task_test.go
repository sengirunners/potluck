package updatejob

import (
	"os"
	"strings"
	"testing"
	"time"
)

func taskSpec(t Task) Spec {
	return Spec{Argv: []string{"/opt/example", "fire", "a b"}, Env: []EnvVar{{"PATH", "/usr/bin"}}, Task: &t}
}

// installed is every file Install wrote, joined.
func installed(t *testing.T, goos string, sp Spec) string {
	t.Helper()
	s, _ := newSchedule(t, goos)
	if _, err := s.Install(sp); err != nil {
		t.Fatalf("%s: %v", goos, err)
	}
	var out string
	for _, f := range s.Files() {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		out += string(b)
	}
	return out
}

func TestTaskSchedules(t *testing.T) {
	for name, c := range map[string]struct {
		task          Task
		linux, darwin string
	}{
		"hours": {
			task:   Task{About: "x", Every: 2 * time.Hour},
			linux:  "[Timer]\nOnUnitActiveSec=7200s\n",
			darwin: "<key>StartInterval</key><integer>7200</integer>\n",
		},
		"weekdays, in order and once": {
			task:  Task{About: "x", At: &At{Hour: 17, Days: []time.Weekday{time.Friday, time.Sunday, time.Friday}}},
			linux: "[Timer]\nOnCalendar=Sun,Fri *-*-* 17:00:00\n",
			darwin: `  <array>
    <dict><key>Weekday</key><integer>0</integer><key>Hour</key><integer>17</integer><key>Minute</key><integer>0</integer></dict>
    <dict><key>Weekday</key><integer>5</integer><key>Hour</key><integer>17</integer><key>Minute</key><integer>0</integer></dict>
  </array>
`,
		},
	} {
		for goos, want := range map[string]string{"linux": c.linux, "darwin": c.darwin} {
			if got := installed(t, goos, taskSpec(c.task)); !strings.Contains(got, want) {
				t.Errorf("%s, %s: want %q:\n%s", name, goos, want, got)
			}
		}
	}
}

// The whole text of every file, so nothing a scheduler reads can change
// unseen: the update job's, and a task's of each kind.
func TestWholeFiles(t *testing.T) {
	const (
		update = "Written by example (example upgrade enable); example upgrade disable removes it."
		head   = "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n" +
			"<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n" +
			"<!-- " + update + " -->\n<plist version=\"1.0\">\n<dict>\n  <key>Label</key><string>sh.example.update</string>\n" +
			"  <key>ProgramArguments</key>\n  <array>\n"
		taskService = "# " + update + `
[Unit]
Description=Free disk under 5%%

[Service]
Type=oneshot
Nice=10
# A run that ends well logs no start and finish lines; a failure and the program's output still do.
LogLevelMax=notice
Environment=PATH=/usr/bin
ExecStart=/opt/example fire "a b"
`
		taskProgram = head + `    <string>/opt/example</string>
    <string>fire</string>
    <string>a b</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>PATH</key><string>/usr/bin</string>
  </dict>
`
		taskEnd = `  <key>RunAtLoad</key><true/>
  <key>LowPriorityIO</key><true/>
  <key>Nice</key><integer>10</integer>
</dict>
</plist>
`
	)
	for name, c := range map[string]struct {
		spec          Spec
		linux, darwin string
	}{
		"update": {
			spec: spec,
			linux: "# " + update + `
[Unit]
Description=Install the newest example release
After=network-online.target

[Service]
Type=oneshot
# The upgrade may start a new daemon; nothing it starts may die with this unit.
KillMode=process
Environment="PATH=/opt/my bin:/usr/bin"
Environment="EXAMPLE_HOME=/h/$x%%y"
StandardOutput=append:/h/update.log
StandardError=inherit
ExecStart="/opt/my bin/example" upgrade --dir "/opt/my bin"
TimeoutStartSec=35min
# ` + update + `
[Unit]
Description=Check for the newest example release once a day

[Timer]
OnCalendar=*-*-* 03:17:00
# A machine that was off or asleep checks when it comes back.
Persistent=true

[Install]
WantedBy=timers.target
`,
			darwin: head + `    <string>/opt/my bin/example</string>
    <string>upgrade</string>
    <string>--dir</string>
    <string>/opt/my bin</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>PATH</key><string>/opt/my bin:/usr/bin</string>
    <key>EXAMPLE_HOME</key><string>/h/$x%y</string>
  </dict>
  <key>StartCalendarInterval</key>
  <dict><key>Hour</key><integer>3</integer><key>Minute</key><integer>17</integer></dict>
  <key>AbandonProcessGroup</key><true/>
  <key>ProcessType</key><string>Background</string>
  <key>StandardOutPath</key><string>/h/update.log</string>
  <key>StandardErrorPath</key><string>/h/update.log</string>
</dict>
</plist>
`,
		},
		"interval": {
			spec: taskSpec(Task{About: "Free disk under 5%", Every: 2 * time.Minute}),
			linux: taskService + "# " + update + `
[Unit]
Description=Free disk under 5%%

[Timer]
OnUnitActiveSec=120s
OnActiveSec=1s
# The default lets a run be a minute late: too much for a short interval.
AccuracySec=5s

[Install]
WantedBy=timers.target
`,
			darwin: taskProgram + "  <key>StartInterval</key><integer>120</integer>\n" + taskEnd,
		},
		"time of day": {
			spec: taskSpec(Task{About: "Free disk under 5%", At: &At{Hour: 4, Minute: 30}}),
			linux: taskService + "# " + update + `
[Unit]
Description=Free disk under 5%%

[Timer]
OnCalendar=*-*-* 04:30:00
OnActiveSec=1s
# The default lets a run be a minute late: too much for a short interval.
AccuracySec=5s

[Install]
WantedBy=timers.target
`,
			darwin: taskProgram + `  <key>StartCalendarInterval</key>
  <dict><key>Hour</key><integer>4</integer><key>Minute</key><integer>30</integer></dict>
` + taskEnd,
		},
	} {
		for goos, want := range map[string]string{"linux": c.linux, "darwin": c.darwin} {
			if got := installed(t, goos, c.spec); got != want {
				t.Errorf("%s, %s:\n%s\nwant:\n%s", name, goos, got, want)
			}
		}
	}
}

func TestABadTaskWritesNothing(t *testing.T) {
	ok := Task{About: "x", Every: time.Hour}
	with := func(f func(*Spec)) Spec { sp := taskSpec(ok); f(&sp); return sp }
	for name, sp := range map[string]Spec{
		"no schedule":         taskSpec(Task{About: "x"}),
		"two schedules":       taskSpec(Task{About: "x", Every: time.Hour, At: &At{}}),
		"too often":           taskSpec(Task{About: "x", Every: time.Second}),
		"negative":            taskSpec(Task{About: "x", Every: -time.Hour}),
		"part of a second":    taskSpec(Task{About: "x", Every: time.Minute + time.Millisecond}),
		"hour 24":             taskSpec(Task{About: "x", At: &At{Hour: 24}}),
		"minute 60":           taskSpec(Task{About: "x", At: &At{Minute: 60}}),
		"day 7":               taskSpec(Task{About: "x", At: &At{Days: []time.Weekday{7}}}),
		"a second directive":  taskSpec(Task{About: "x\nExecStart=/bin/evil", Every: time.Hour}),
		"a joined line":       taskSpec(Task{About: `x\`, Every: time.Hour}),
		"no command":          with(func(sp *Spec) { sp.Argv = nil }),
		"a directive in argv": with(func(sp *Spec) { sp.Argv[2] = "a\nExecStart=/bin/evil" }),
		"a directive in env":  with(func(sp *Spec) { sp.Env[0].Value = "a\nExecStart=/bin/evil" }),
		"a directive in key":  with(func(sp *Spec) { sp.Env[0].Key = "a\nExecStart=/bin/evil" }),
		"half a character":    taskSpec(Task{About: "x \xc3", Every: time.Hour}),
		"a log that joins":    with(func(sp *Spec) { sp.Log = `/l\` }),
		"a directive in log":  with(func(sp *Spec) { sp.Log = "/l\nExecStart=/bin/evil" }),
	} {
		for _, goos := range []string{"linux", "darwin"} {
			s, r := newSchedule(t, goos)
			if _, err := s.Install(sp); err == nil {
				t.Errorf("%s, %s: no error", name, goos)
			}
			if s.Installed() || len(r.calls) != 0 {
				t.Errorf("%s, %s: installed %v, calls %v", name, goos, s.Installed(), r.calls)
			}
		}
	}
}

package main

import (
	"strings"
	"testing"
	"time"
)

func TestBatchMessage(t *testing.T) {
	good := RecreateResult{Name: "web", Outcome: RecreateDone, Image: "me/web"}
	for _, c := range []struct {
		name      string
		results   []RecreateResult
		scheduled bool
		title     string
		has       []string
		ok        bool
	}{
		{"nothing ran", nil, true, "", nil, true},
		{"nothing newer", []RecreateResult{{Name: "a", Outcome: RecreateUnchanged}}, true, "", nil, true},
		{"only refusals, the page shows them", []RecreateResult{{Name: "a", Outcome: RecreateRefused, Error: "no"}}, false, "", nil, true},
		{"refused on schedule", []RecreateResult{{Name: "a", Outcome: RecreateRefused, Error: "no network"}}, true,
			"Automatic Updates With Problems", []string{"**a** was not updated: no network"}, false},
		{"good", []RecreateResult{good, {Name: "db", Outcome: RecreateDone}}, false, "Containers Updated", []string{"2 containers updated:\n• **web** — `me/web`\n• **db** — `db`"}, true},
		{"one bad", []RecreateResult{good, {Name: "db", Outcome: RecreateRolledBack, Error: "it stopped"}}, true,
			"Automatic Updates With Problems", []string{"1 container updated:\n• **web** — `me/web`", "**db** could not be updated. The previous version is back.", "it stopped"}, false},
		{"stopped", []RecreateResult{{Name: "app", Image: "me/app", Outcome: RecreateDone, Stopped: true}}, false,
			"Containers Updated", []string{"• **app** — `me/app` (still stopped)"}, true},
		{"lost dependent", []RecreateResult{{Name: "vpn", Outcome: RecreateDone, Dependents: []RecreateResult{{Name: "qbit", Outcome: RecreateFailed, Error: "gone"}}}}, false,
			"Containers Updated With Problems", []string{"1 container updated:\n• **vpn** — `vpn`", "**qbit** could not be reconnected: gone"}, false},
	} {
		title, text, ok := batchMessage(c.results, c.scheduled)
		if title != c.title || ok != c.ok {
			t.Errorf("%s: %q %v", c.name, title, ok)
		}
		for _, h := range c.has {
			if !strings.Contains(text, h) {
				t.Errorf("%s: %q lacks %q", c.name, text, h)
			}
		}
	}
}

func TestAutoUpdateDue(t *testing.T) {
	on := ConfigData{UpdateCheckEnabled: "true", AutoUpdateEnabled: "true", AutoUpdateTime: "04:00", Timezone: "Europe/Oslo"}
	at := time.Date(2026, 12, 14, 3, 0, 40, 0, time.UTC) // a Monday, 04:00 in Oslo
	for _, c := range []struct {
		name string
		edit func(*ConfigData)
		at   time.Time
		want bool
	}{
		{"on time", func(*ConfigData) {}, at, true},
		{"a minute late", func(*ConfigData) {}, at.Add(time.Minute), false},
		{"off", func(c *ConfigData) { c.AutoUpdateEnabled = "false" }, at, false},
		{"checks off", func(c *ConfigData) { c.UpdateCheckEnabled = "false" }, at, false},
		{"right day", func(c *ConfigData) { c.AutoUpdateDays = "mon,fri" }, at, true},
		{"wrong day", func(c *ConfigData) { c.AutoUpdateDays = "tue" }, at, false},
		{"12-hour clock", func(c *ConfigData) { c.AutoUpdateTime = "04:00 AM" }, at, true},
		{"day in the local time zone", func(c *ConfigData) { c.AutoUpdateDays, c.AutoUpdateTime = "tue", "00:30" }, time.Date(2026, 12, 14, 23, 30, 0, 0, time.UTC), true},
	} {
		cfg := on
		c.edit(&cfg)
		if _, got := autoUpdateDue(&cfg, c.at); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

func TestAutoUpdateWants(t *testing.T) {
	c := ConfigData{AutoUpdateMode: "only", AutoUpdateOnly: "web, db", AutoUpdateExcept: "plex"}
	if !autoUpdateWants(&c, "db") || autoUpdateWants(&c, "plex") || autoUpdateWants(&c, "other") {
		t.Error("only")
	}
	c.AutoUpdateMode = "except"
	if autoUpdateWants(&c, "plex") || !autoUpdateWants(&c, "other") {
		t.Error("except")
	}
	if autoUpdateWants(&ConfigData{AutoUpdateMode: "except"}, "constat", "constat") ||
		!autoUpdateWants(&ConfigData{AutoUpdateSelf: "true"}, "constat", "constat") {
		t.Error("Constat itself is updated only when that is ticked")
	}
	if autoUpdateWants(&ConfigData{}, "x") {
		t.Error("nothing is chosen by default")
	}
}

func TestValidateAutoUpdate(t *testing.T) {
	for _, c := range []ConfigData{{AutoUpdateTime: "25:00"}, {AutoUpdateDays: "monday"}, {AutoUpdateMode: "all"}, {AutoUpdateOnly: "a b"}, {UnraidStatus: "yes"}} {
		if validateAutoUpdate(&c) == nil {
			t.Errorf("%+v accepted", c)
		}
	}
	if err := validateAutoUpdate(&ConfigData{AutoUpdateTime: "4:00 PM", AutoUpdateDays: "mon,sun", AutoUpdateMode: "except", AutoUpdateExcept: "plex, my.db-1"}); err != nil {
		t.Error(err)
	}
}

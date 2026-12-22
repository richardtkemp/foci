package config

import (
	"strings"
	"testing"

	"foci/internal/timeutil"
)

// tools.remind_default_time (#3469): 08:00 unless set, the agent's value over
// the global one.
func TestRemindDefaultTimeResolves(t *testing.T) {
	for _, tt := range []struct {
		name, global, agent string
		want                timeutil.ClockTime
	}{
		{"default", "", "", timeutil.ClockTime{Hour: 8}},
		{"global", "[tools]\nremind_default_time = \"09:30\"\n", "", timeutil.ClockTime{Hour: 9, Min: 30}},
		{"agent over global", "[tools]\nremind_default_time = \"09:30\"\n", "[agents.tools]\nremind_default_time = \"7:15\"\n", timeutil.ClockTime{Hour: 7, Min: 15}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := LoadContent([]byte(tt.global+durationTestBase+"\n"+tt.agent), t.TempDir()+"/foci.toml", nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := Resolve(cfg, cfg.Agents[0]).Tools.RemindDefaultTime; got != tt.want {
				t.Errorf("RemindDefaultTime = %v, want %v", got, tt.want)
			}
		})
	}
	if got := Resolve(&Config{}, AgentConfig{}).Tools.RemindDefaultTime; got != DefaultRemindTime {
		t.Errorf("a config built without Load: RemindDefaultTime = %v, want %v", got, DefaultRemindTime)
	}
}

// A value that is not HH:MM is refused by the load and by every set path (the
// registry row's FormatTOMLValue), for the global and the per-agent row. Unlike
// a schedule, a duration and an empty string are refused too.
func TestRemindDefaultTimeRefusesBadValues(t *testing.T) {
	for _, bad := range []string{"banana", "25:00", "8", "8am", "20h", "08:00:00", ""} {
		line := "remind_default_time = \"" + bad + "\"\n"
		for where, toml := range map[string]string{
			"[tools]":        durationTestBase + "\n[tools]\n" + line,
			`agent "test" [`: durationTestBase + "\n[agents.tools]\n" + line,
		} {
			err := loadDurationFixture(t, toml)
			if err == nil {
				t.Errorf("Load accepted %s remind_default_time = %q", where, bad)
				continue
			}
			for _, want := range []string{where, "remind_default_time", "HH:MM"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %q", err, want)
				}
			}
		}
		for _, row := range []string{"tools.remind_default_time", "agent.tools.remind_default_time"} {
			f, ok := LookupField(row)
			if !ok {
				t.Fatalf("no registry row %s", row)
			}
			if f.NeedsRestart {
				t.Errorf("%s needs a restart, want live", row)
			}
			if _, err := FormatTOMLValue(bad, f.Type); err == nil {
				t.Errorf("FormatTOMLValue(%q) for %s accepted, want refused", bad, row)
			}
		}
	}
	for _, in := range []string{"08:00", `"08:00"`} {
		if got, err := FormatTOMLValue(in, FieldClock); err != nil || got != `"08:00"` {
			t.Errorf("FormatTOMLValue(%s) = %s, %v; want \"08:00\"", in, got, err)
		}
	}
}

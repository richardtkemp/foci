package main

import "testing"

func TestParseLockScreenStartArgs(t *testing.T) {
	t.Setenv("FOCI_AGENT", "polaris")
	a, err := parseLockScreenStartArgs([]string{"--for", "20m", "Take", "a", "break!"})
	if err != nil {
		t.Fatal(err)
	}
	if a.duration != "20m" || a.message != "Take a break!" || a.source != "polaris" {
		t.Errorf("parsed %+v", a)
	}

	// The message is free text from its first word on: flag-like words in it
	// are message, and -- ends the flags explicitly.
	a, err = parseLockScreenStartArgs([]string{"--for=1h", "--source=cron", "--", "--for", "real"})
	if err != nil {
		t.Fatal(err)
	}
	if a.duration != "1h" || a.source != "cron" || a.message != "--for real" {
		t.Errorf("parsed %+v", a)
	}
	a, err = parseLockScreenStartArgs([]string{"--for", "5m", "go", "--source", "x"})
	if err != nil || a.message != "go --source x" || a.source != "polaris" {
		t.Errorf("parsed %+v, %v", a, err)
	}

	for _, bad := range [][]string{
		{"Take a break"},           // no --for
		{"--for", "soon", "x"},     // not a duration
		{"--for", "5m"},            // no message
		{"--for"},                  // flag without value
		{"--for", "5m", "--", " "}, // blank message
	} {
		if _, err := parseLockScreenStartArgs(bad); err == nil {
			t.Errorf("%q: nil error, want refusal", bad)
		}
	}
	if a, err := parseLockScreenStartArgs([]string{"-h"}); err != nil || !a.help {
		t.Errorf("-h: %+v %v", a, err)
	}
}

package secrets

import (
	"slices"
	"testing"
)

// TestRedactSkipsPlaceholderValues is the #3461 case: the work Mac's
// secrets.toml held [local] api_key = "none" (a keyless Ollama endpoint), and
// substring redaction rewrote every "none" in a downloaded en_GB.dic, e.g.
// "cannoneer" became "can[REDACTED]er". A value on the placeholder list is not
// a secret worth scrubbing, so redaction ignores it; it still resolves.
func TestRedactSkipsPlaceholderValues(t *testing.T) {
	path := writeSecrets(t, `
[local]
api_key = "none"

[other]
a = "N/A"
b = "Unset"
c = "NULL"
d = "changeme"

[real]
api_key = "BSA-mykey123"
`)
	s, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}

	dic := "benzophenone/SM\ncannoneer/SM\nnone\nN/A unset NULL changeme\nkey=BSA-mykey123\n"
	got := s.Redact(dic)
	want := "benzophenone/SM\ncannoneer/SM\nnone\nN/A unset NULL changeme\nkey=[REDACTED]\n"
	if got != want {
		t.Errorf("Redact:\n got %q\nwant %q", got, want)
	}

	vals := s.RedactionValues()
	for _, p := range []string{"none", "N/A", "Unset", "NULL", "changeme"} {
		if slices.Contains(vals, p) {
			t.Errorf("RedactionValues contains placeholder %q", p)
		}
	}
	if !slices.Contains(vals, "BSA-mykey123") {
		t.Errorf("RedactionValues lost the real secret: %v", vals)
	}

	// The secret itself still works for {{secret:...}} use.
	if v, ok := s.Get("local.api_key"); !ok || v != "none" {
		t.Errorf("Get(local.api_key) = %q, %v; want \"none\", true", v, ok)
	}
	r, err := s.Resolve("Bearer {{secret:local.api_key}}")
	if err != nil || r != "Bearer none" {
		t.Errorf("Resolve = %q, %v; want \"Bearer none\"", r, err)
	}
}

func TestIsPlaceholderValue(t *testing.T) {
	for _, v := range []string{"none", " None ", "NONE", "n/a", "unset", "null", "nil", "changeme", "placeholder", "dummy", "xxxx", ""} {
		if !IsPlaceholderValue(v) {
			t.Errorf("IsPlaceholderValue(%q) = false, want true", v)
		}
	}
	for _, v := range []string{"nonevalue", "sk-none", "hunter2", "BSA-mykey123", "noneX"} {
		if IsPlaceholderValue(v) {
			t.Errorf("IsPlaceholderValue(%q) = true, want false", v)
		}
	}
}

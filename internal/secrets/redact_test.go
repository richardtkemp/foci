package secrets

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func listOf(t *testing.T, file string) *Store {
	t.Helper()
	s, err := Load(writeSecrets(t, file))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func wantRedacted(t *testing.T, s *Store, cases map[string]string) {
	t.Helper()
	for in, want := range cases {
		if got := s.Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
}

// What foci took from the vault is hidden for every Store of the gateway, and
// in the form that JSON, an address or HTML gives it.
func TestVaultValuesAreOnTheOneList(t *testing.T) {
	root := listOf(t, "")
	one, other := root.ForAgent("one"), root.ForAgent("other")
	const password = `pa"ss <w0rd>&'x`
	wantRedacted(t, other, map[string]string{password: password}) // control
	one.HidePassword(password)
	for _, s := range []*Store{root, one, other} {
		for _, form := range Spellings(password) {
			if got := s.Redact("a " + form + " b"); got != "a [REDACTED] b" {
				t.Errorf("Redact(%q) = %q", form, got)
			}
		}
		if !slices.Contains(s.RedactionValues(), password) || !slices.Contains(s.PictureSecrets(), password) {
			t.Error("the password is not in the values for traces and pictures")
		}
	}
}

// The list follows the file: a new value is hidden, and one that is gone is not.
func TestRedactFollowsTheFile(t *testing.T) {
	path := writeSecrets(t, "[a]\nkey = \"firstvalue1\"\n")
	s, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	wantRedacted(t, s, map[string]string{"firstvalue1 secondvalue2": "[REDACTED] secondvalue2"})
	rewrite(t, path, "[a]\nkey = \"secondvalue2\"\n", mtimeSeq()())
	wantRedacted(t, s, map[string]string{"firstvalue1 secondvalue2": "firstvalue1 [REDACTED]"})
}

// A value of the file is hidden inside other text from 4 characters on, as
// before the vault's were on the list, and only a long one in other spellings.
func TestFileValuesStayAsTheyWere(t *testing.T) {
	s := listOf(t, "[a]\nshort = \"beer\"\ntiny = \"abc\"\nnothing = \"none\"\nkey = \"line one\\nline two\"\n")
	wantRedacted(t, s, map[string]string{
		"rootbeers abc cannoneer YmVlcg==": "root[REDACTED]s abc cannoneer YmVlcg==",
		`{"k":"line one\nline two"}`:       `{"k":"[REDACTED]"}`,
	})
}

// A short or common value of the vault must not eat ordinary text.
func TestShortVaultValues(t *testing.T) {
	s := listOf(t, "")
	for _, v := range []string{"", "ab1", "2024", "password", "changeme", "kiwi7", "482913"} {
		s.HidePassword(v)
	}
	wantRedacted(t, s, map[string]string{
		"ab1 in 2024, password: changeme":                         "ab1 in 2024, password: changeme",
		"kiwi7, kiwi70 xkiwi7 my_kiwi7 (kiwi7)":                   "[REDACTED], kiwi70 xkiwi7 my_kiwi7 ([REDACTED])",
		"pin=482913. 1482913 4829130 £1.482913 482913.50 482913,": "pin=[REDACTED]. 1482913 4829130 £1.482913 482913.50 [REDACTED],",
	})
	if vs := s.PictureSecrets(); len(vs) != 0 {
		t.Errorf("a picture is searched for %q", vs)
	}
}

// A two-step code is hidden while a site can take it, and is a number after.
func TestCodesAreHiddenForAWhile(t *testing.T) {
	s := listOf(t, "")
	now := time.Unix(1700000000, 0)
	s.src.used.now = func() time.Time { return now }
	s.HideCode("135790")
	now = now.Add(codeLife / 2)
	s.HideCode("246801")
	in := "135790 135 790 9135790 246801"
	wantRedacted(t, s, map[string]string{in: "[REDACTED] [REDACTED] 9135790 [REDACTED]"})
	now = now.Add(codeLife / 2)
	wantRedacted(t, s, map[string]string{in: "135790 135 790 9135790 [REDACTED]"})
	now = now.Add(codeLife / 2)
	wantRedacted(t, s, map[string]string{in: in})
}

// A card's number is hidden however it is written, its code and date only next
// to their names.
func TestCards(t *testing.T) {
	s := listOf(t, "")
	s.HideCard("4242 4242 4242 4242", "123", "03", "2029")
	wantRedacted(t, s, map[string]string{
		"4242424242424242, 4242 4242-4242 4242": "[REDACTED], [REDACTED]",
		`{"cvc": "123", "count": 123}`:          `{"cvc": "[REDACTED]", "count": 123}`,
		"CVV 123 and cvc=1234":                  "CVV [REDACTED] and cvc=1234",
		"Expires 03/29, on 03/29/2027":          "Expires [REDACTED], on 03/29/2027",
		`"expiry":"3/2029" exp: 03/28`:          `"expiry":"[REDACTED]" exp: 03/28`,
		"123 files, 2029-03":                    "123 files, 2029-03",
	})
	s.HideCard("12", "", "", "") // an empty card hides nothing
	wantRedacted(t, s, map[string]string{"12 cvc: x": "12 cvc: x"})
}

// Data that is not text is refused for a value it can only hold on purpose,
// and not for digits it holds by chance.
func TestHoldsSecret(t *testing.T) {
	s := listOf(t, "[a]\nkey = \"filevalue1\"\n")
	s.HidePassword("vaultpass1")
	s.HideCode("135790")
	s.HideCard("4242424242424242", "123", "3", "2029")
	for data, want := range map[string]bool{
		"\x00filevalue1\xff": true, "\x00vaultpass1\xff": true, "\x004242424242424242\xff": true,
		"\x00 135790 \xff": false, "\x00cvc 123 \xff": false,
	} {
		if got := s.HoldsSecret(data); got != want {
			t.Errorf("HoldsSecret(%q) = %t", data, got)
		}
	}
	raw := string([]byte{0xff, 0x00, 0xfe, 'a'})
	if got := s.Redact(raw + "filevalue1" + raw); got != raw+"[REDACTED]"+raw {
		t.Errorf("bytes that are not text changed: %q", got)
	}
}

func BenchmarkRedact(b *testing.B) {
	s, err := Load("/nonexistent")
	if err != nil {
		b.Fatal(err)
	}
	s.HidePassword("correct horse 1")
	s.HideCode("135790")
	s.HideCard("4242424242424242", "123", "3", "2029")
	text := strings.Repeat("The 42 quick brown foxes expire at 135791 on 4242 lazy dogs.\n", 16<<10)
	b.SetBytes(int64(len(text)))
	for b.Loop() {
		s.Redact(text)
	}
}

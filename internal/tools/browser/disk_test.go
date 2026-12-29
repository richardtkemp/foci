package browser

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"foci/internal/testtemp"

	"github.com/go-rod/rod/lib/proto"
)

// storingPage keeps something in every place a site has, and names each value
// after the page and the place: "<page>-cookie-of-3588".
const storingPage = `<title>%[1]s-title-of-3588</title><p id=out></p><a target=_blank href="/tab">Open</a><script>(async () => {
	const at = '%[1]s-', of = '-of-3588';
	document.cookie = at + 'cookie' + of + '=1; max-age=100000; path=/';
	localStorage.setItem('k-' + at, at + 'local' + of);
	sessionStorage.setItem('k', at + 'session' + of);
	const db = await new Promise((done, failed) => {
		const r = indexedDB.open('db-' + at);
		r.onupgradeneeded = () => r.result.createObjectStore('s');
		r.onsuccess = () => done(r.result);
		r.onerror = () => failed(r.error);
	});
	await new Promise((done, failed) => {
		const t = db.transaction('s', 'readwrite', { durability: 'strict' });
		t.objectStore('s').put(at + 'indexed' + of, 'k');
		t.objectStore('s').put(new Blob([at + 'blob' + of]), 'b');
		t.oncomplete = done;
		t.onerror = () => failed(t.error);
	});
	await (await caches.open('c')).put('/put', new Response(at + 'caches' + of));
	const file = await (await navigator.storage.getDirectory()).getFileHandle(at + 'file', { create: true });
	const w = await file.createWritable();
	await w.write(at + 'opfs' + of);
	await w.close();
	await (await fetch('/cacheable?' + at)).text();
	out.textContent = 'all stored';
})().catch(e => { out.textContent = 'failed: ' + e })</script>`

// storedPlaces is what storingPage leaves on the disk of a browser that writes
// its sites there. The title is in the page itself, which the cache keeps.
var storedPlaces = []string{"cookie", "local", "session", "indexed", "blob", "caches", "opfs", "response", "title"}

// onDisk returns which places of which page are in a file under dir. A cookie
// is found by its name, because the browser encrypts the value.
func onDisk(t *testing.T, dir string, pages ...string) (found []string) {
	t.Helper()
	files := 0
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if os.IsNotExist(err) { // the browser removes files as it runs
			return nil
		}
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		files++
		for _, page := range pages {
			for _, place := range storedPlaces {
				value := page + "-" + place + "-of-3588"
				var wide []byte
				for _, u := range utf16.Encode([]rune(value)) {
					wide = binary.LittleEndian.AppendUint16(wide, u)
				}
				if bytes.Contains(b, []byte(value)) || bytes.Contains(b, wide) {
					if what := page + " " + place; !slices.Contains(found, what) {
						t.Logf("%s is in %s", what, strings.TrimPrefix(path, dir))
						found = append(found, what)
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files == 0 {
		t.Fatalf("premise: no file in the profile %s", dir)
	}
	return found
}

// What a site stores is in no file of the browser's profile, which every
// program of the foci user can read (#3588): not while the browser runs, and
// not when it ends, which is when it writes what it still holds. That is so in
// a tab the site opens too.
func TestSitesLeaveNothingOnTheDisk(t *testing.T) {
	t.Parallel()
	skipIfNoBrowser(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/cacheable" {
			w.Header().Set("Cache-Control", "public, max-age=100000")
			fmt.Fprint(w, req.URL.RawQuery+"response-of-3588")
			return
		}
		w.Header().Set("Content-Type", "text/html")
		page := "first"
		if req.URL.Path == "/tab" {
			page = "tab"
		}
		fmt.Fprintf(w, storingPage, page)
	}))
	t.Cleanup(srv.Close)
	eachMode(t, func(t *testing.T, mgr *BrowserManager) {
		tool := NewBrowserTool(mgr)
		do := func(params map[string]any) string {
			t.Helper()
			res, err := tool.Execute(context.Background(), marshalParams(t, params))
			if err != nil {
				t.Fatalf("%v: %v", params, err)
			}
			return res.Text
		}
		stored := func(page string) {
			t.Helper()
			var text string
			eventually(t, page+" stores its values", func() bool {
				pages, err := mgr.browser.Pages()
				if err != nil {
					t.Fatal(err)
				}
				for _, p := range pages {
					if info, err := p.Info(); err != nil || info.Title != page+"-title-of-3588" {
						continue
					}
					if res, err := p.Eval(`() => out.textContent`); err == nil {
						text = res.Value.Str()
					}
				}
				return text != ""
			})
			if text != "all stored" {
				t.Fatalf("premise: %s: %s", page, text)
			}
		}
		// localhost counts as secure, which some of the places need.
		snap := do(map[string]any{"action": "navigate", "url": strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)})
		stored("first")
		do(map[string]any{"action": "click", "ref": extractRef(t, snap, "link")})
		stored("tab")

		mgr.mu.Lock()
		defer mgr.mu.Unlock()
		if found := onDisk(t, mgr.profileDir, "first", "tab"); len(found) > 0 {
			t.Errorf("on the disk while the browser runs: %q", found)
		}
		if err := (proto.BrowserClose{}).Call(mgr.browser); err != nil {
			t.Fatal(err)
		}
		mgr.awaitExit(true)
		if found := onDisk(t, mgr.profileDir, "first", "tab"); len(found) > 0 {
			t.Errorf("on the disk when the browser has ended: %q", found)
		}
		mgr.reset(true)
	})
}

// A download arrives in the Downloads folder under its name, and replaces no
// file there.
func TestDownloads(t *testing.T) {
	t.Parallel()
	skipIfNoBrowser(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if name, ok := strings.CutPrefix(req.URL.Path, "/get/"); ok {
			w.Header().Set("Content-Disposition", "attachment; filename="+name)
			fmt.Fprint(w, "from the site")
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<a href="/get%s">Get</a>`, req.URL.Path)
	}))
	t.Cleanup(srv.Close)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, "Downloads")
	eachMode(t, func(t *testing.T, mgr *BrowserManager) {
		stem := fmt.Sprintf("foci-test-%d-%s", os.Getpid(), filepath.Base(t.Name()))
		file := func(suffix string) string { return filepath.Join(dir, stem+suffix+".txt") }
		t.Cleanup(func() {
			for _, suffix := range []string{"", " (1)", " (2)"} {
				_ = os.Remove(file(suffix))
			}
		})
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file(""), []byte("the user's"), 0o600); err != nil {
			t.Fatal(err)
		}
		tool := NewBrowserTool(mgr)
		for _, suffix := range []string{" (1)", " (2)"} {
			res, err := tool.Execute(context.Background(), marshalParams(t, map[string]any{"action": "navigate", "url": srv.URL + "/" + stem + ".txt"}))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tool.Execute(context.Background(), marshalParams(t, map[string]any{"action": "click", "ref": extractRef(t, res.Text, "link")})); err != nil {
				t.Fatal(err)
			}
			eventually(t, "the download is there"+suffix, func() bool {
				b, err := os.ReadFile(file(suffix))
				return err == nil && string(b) == "from the site"
			})
		}
		if b, err := os.ReadFile(file("")); err != nil || string(b) != "the user's" {
			t.Errorf("the user's own file is now %q, %v", b, err)
		}
	})
}

// A site chooses the name of a download, and not the folder.
func TestNameDownload(t *testing.T) {
	t.Parallel()
	dir, err := testtemp.Mkdir("foci-downloads-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	for _, tc := range []struct{ name, want string }{
		{"a.tar.gz", "a.tar.gz"},
		{"a.tar.gz", "a.tar (1).gz"},
		{"../../b", "b"},
		{"/etc/b", "b (1)"},
		{"..", "download"},
		{"", "download (1)"},
		{"/", "download (2)"},
	} {
		if err := os.WriteFile(filepath.Join(dir, "id"), []byte(tc.want), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := nameDownload(dir, "id", tc.name); err != nil {
			t.Fatalf("%q: %v", tc.name, err)
		}
		if b, err := os.ReadFile(filepath.Join(dir, tc.want)); err != nil || string(b) != tc.want {
			t.Errorf("%q is not at %q: %q, %v", tc.name, tc.want, b, err)
		}
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 7 {
		t.Errorf("files = %v, %v", left, err)
	}
}

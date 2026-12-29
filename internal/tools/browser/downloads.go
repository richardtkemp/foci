package browser

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// downloads.go saves what a site gives to download in the Downloads folder of
// the user foci runs as, where a browser puts it by itself.
//
// In a memory-only context (Start) the browser asks where to save each file,
// and nobody sees the question (#3588). Told a folder, it does not ask, but
// writes over a file of the same name. So it saves under an id of its own, and
// foci gives the file its name.

// saveDownloads starts that for browser. It ends with the browser.
func (m *BrowserManager) saveDownloads(browser *rod.Browser) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(home, "Downloads")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	names := make(map[string]string) // by id
	wait := browser.EachEvent(func(e *proto.BrowserDownloadWillBegin) {
		names[e.GUID] = e.SuggestedFilename
	}, func(e *proto.BrowserDownloadProgress) {
		name, known := names[e.GUID]
		if !known || e.State == proto.BrowserDownloadProgressStateInProgress {
			return
		}
		delete(names, e.GUID)
		if e.State != proto.BrowserDownloadProgressStateCompleted {
			return
		}
		if err := nameDownload(dir, e.GUID, name); err != nil {
			m.logger.Warnf("the download %q stays under the name %s: %v", name, filepath.Join(dir, e.GUID), err)
		}
	})
	go wait()
	return proto.BrowserSetDownloadBehavior{Behavior: proto.BrowserSetDownloadBehaviorBehaviorAllowAndName,
		BrowserContextID: browser.BrowserContextID, DownloadPath: dir, EventsEnabled: true}.Call(browser)
}

// nameDownload renames the file id in dir to name, or to "name (1)" and so on
// where that is taken, as the browser does. A site chose the name.
func nameDownload(dir, id, name string) error {
	name = filepath.Base(name)
	if name == "." || name == ".." || name == string(filepath.Separator) {
		name = "download"
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	from, to := filepath.Join(dir, id), filepath.Join(dir, name)
	for n := 1; ; n++ {
		// A link, unlike a rename, never replaces a file.
		err := os.Link(from, to)
		if err == nil {
			return os.Remove(from)
		}
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
		to = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, n, ext))
	}
}

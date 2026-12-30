package browser

import (
	"context"
	"fmt"
	"regexp"
	"runtime"
	"strings"
	"time"

	"foci/internal/procx"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// identity.go makes a headless browser describe itself as what it is but for
// the word headless (#3574): the same browser, version and computer. A browser
// with a window needs none of this, and gets none: every value a site reads
// from it is its own.

// uaPlatform is the platform part of Chromium's user agent. Chromium sends
// the same text from every computer of a kind, whatever its version is.
var uaPlatform = map[string]string{
	"linux":  "X11; Linux x86_64",
	"darwin": "Macintosh; Intel Mac OS X 10_15_7",
}

var fullVersion = regexp.MustCompile(`\b(\d+)\.\d+\.\d+\.\d+\b`)

// headlessUserAgent is the user agent bin has with a window. A flag gives it
// to the browser, and not a command per page, so that it also holds for the
// pages and workers a site opens itself.
func headlessUserAgent(bin string) (string, error) {
	platform := uaPlatform[runtime.GOOS]
	if platform == "" {
		return "", fmt.Errorf("the user agent on %s is not known", runtime.GOOS)
	}
	ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
	defer cancel()
	cmd := procx.Spawn(ctx, procx.Trusted, bin, "--version")
	cmd.Env = childEnv(bin, cmd.Env)
	cmd.WaitDelay = time.Second // a program it left behind can hold the output open
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("read the browser's version: %w", err)
	}
	v := fullVersion.FindSubmatch(out)
	if v == nil {
		return "", fmt.Errorf("read the browser's version: %q names none", strings.TrimSpace(string(out)))
	}
	return fmt.Sprintf("Mozilla/5.0 (%s) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s.0.0.0 Safari/537.36", platform, v[1]), nil
}

// describeHeadless completes what the user agent flag leaves out: the details a
// site can ask for about the browser and the computer. It returns the command
// that gives them to a page.
func describeHeadless(browser *rod.Browser, userAgent string, timeout time.Duration) (*proto.EmulationSetUserAgentOverride, error) {
	version, err := browser.Version()
	if err != nil {
		return nil, fmt.Errorf("read the browser's version: %w", err)
	}
	_, number, _ := strings.Cut(version.Product, "/")
	major, _, _ := strings.Cut(number, ".")
	about := &proto.EmulationUserAgentMetadata{Platform: "Linux", Architecture: "x86", Bitness: "64"}
	if runtime.GOOS == "darwin" {
		about.Platform, about.PlatformVersion = "macOS", osVersion()
	}
	if strings.HasPrefix(runtime.GOARCH, "arm") {
		about.Architecture = "arm"
	}
	// The names are the browser's own. It tells them to a secure page only.
	err = withBlankPage(browser, timeout, func(page *rod.Page) error {
		if err := page.Navigate("https://blank.invalid/"); err != nil {
			return err
		}
		res, err := page.Eval(`() => navigator.userAgentData.brands`)
		if err != nil {
			return err
		}
		return res.Value.Unmarshal(&about.Brands)
	})
	if err != nil {
		return nil, fmt.Errorf("read the browser's names: %w", err)
	}
	for _, b := range about.Brands {
		full := b.Version + ".0.0.0"
		if b.Version == major {
			full = number
		}
		about.FullVersionList = append(about.FullVersionList, &proto.EmulationUserAgentBrandVersion{Brand: b.Brand, Version: full})
	}
	return &proto.EmulationSetUserAgentOverride{UserAgent: userAgent, UserAgentMetadata: about}, nil
}

// screenOverride is the window and screen to emulate for page, or nil when its
// own are right. An older headless browser has a screen of 800x600 whatever
// the size of its window.
func screenOverride(page *rod.Page) (*proto.EmulationSetDeviceMetricsOverride, error) {
	res, err := page.Eval(`() => screen.width >= outerWidth && screen.height >= outerHeight ? null : { width: innerWidth, height: innerHeight }`)
	if err != nil {
		return nil, fmt.Errorf("read the size of the screen: %w", err)
	}
	if res.Value.Nil() {
		return nil, nil
	}
	w, h := screenWidth, screenHeight
	return &proto.EmulationSetDeviceMetricsOverride{Width: res.Value.Get("width").Int(), Height: res.Value.Get("height").Int(), ScreenWidth: &w, ScreenHeight: &h}, nil
}

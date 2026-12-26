package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"foci/internal/fap"
)

// KlwpImageAction puts an image on the user's KLWP live wallpaper (#3547). The
// phone hands it to KLWP under the extension name "foci", so a KLWP bitmap
// formula $br(foci, <variable>)$ shows it.
const KlwpImageAction = "klwp_image"

// KlwpImageSender is the optional capability an AppInvoker may also satisfy:
// hold an image where only a paired device can fetch it, have the phone fetch
// it and hand it to KLWP, and return the phone's answer. A phone with no live
// socket is woken by push. The errors are InvokeTool's, *KlwpImageWaiting when
// ctx ended before the phone answered, and ErrKlwpImageReplaced. *app.appConn
// implements it.
type KlwpImageSender interface {
	SendKlwpImage(ctx context.Context, variable string, image io.Reader, mimeType string) (fap.ToolResult, error)
}

// KlwpImageWaiting says that the image is still on the server, and goes to the
// phone if it connects before Until.
type KlwpImageWaiting struct{ Until time.Time }

func (w *KlwpImageWaiting) Error() string {
	return "the image waits for the phone until " + w.Until.Format(time.RFC3339)
}

// ErrKlwpImageReplaced ends the wait of an image when a newer one for the same
// variable is sent.
var ErrKlwpImageReplaced = errors.New("a newer image for this variable was sent before the phone answered for this one, and replaces it")

// KlwpFetchFailedPrefix starts the phone's error when it could not download the
// image: the one refusal that a later try can mend. Keep in step with
// KlwpImages.FETCH_FAILED in foci-client.
const KlwpFetchFailedPrefix = KlwpImageAction + ": the phone could not fetch the image"

const klwpWaitingNote = "The phone has not confirmed the image yet, so the wallpaper may still show the last one. " +
	"The image waits on the server and goes to the phone when the phone is next reachable, without the user, until the time in \"until\"; " +
	"then it is dropped. A newer image for this variable replaces it. No later report comes: if klwp_image is " +
	"switched off in the foci app, or KLWP is not installed, the wallpaper does not change."

// kustomVariableRe is a name that is safe inside a Kustom formula: no comma,
// bracket, quote, space or $. Keep in step with KUSTOM_VARIABLE in foci-client.
var kustomVariableRe = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)

func buildKlwpImageArgs(p *clientParams) (map[string]any, error) {
	if p.Variable == "" {
		return nil, errors.New("variable: empty; give the Kustom variable name, as in the KLWP formula $br(foci, <variable>)$")
	}
	if !kustomVariableRe.MatchString(p.Variable) {
		return nil, fmt.Errorf("variable: %q is not a Kustom variable name (letters, digits and _, at most 64)", p.Variable)
	}
	if p.File == "" {
		return nil, errors.New("file: empty; give the image's path on the server with --file")
	}
	return map[string]any{"variable": p.Variable}, nil
}

// openImageFile opens an image the agent's file tools may read. The path goes
// through the same scope as theirs, and the type comes from the content, not
// from the name. The caller closes the file.
func (fs fileScope) openImageFile(path string) (*os.File, string, error) {
	resolved, err := fs.resolveFileArg(path)
	if err != nil {
		return nil, "", fmt.Errorf("file: %w", err)
	}
	// Before the open: opening a FIFO would block the gateway.
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, "", fmt.Errorf("file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, "", fmt.Errorf("file: %s is not a regular file", path)
	}
	f, err := os.Open(resolved)
	if err != nil {
		return nil, "", fmt.Errorf("file: %w", err)
	}
	head := make([]byte, 512)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		_ = f.Close()
		return nil, "", fmt.Errorf("file: %w", err)
	}
	mimeType := http.DetectContentType(head[:n])
	if !strings.HasPrefix(mimeType, "image/") {
		_ = f.Close()
		return nil, "", fmt.Errorf("file: %s is not an image (its content is %s)", path, mimeType)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, "", fmt.Errorf("file: %w", err)
	}
	return f, mimeType, nil
}

// sendKlwpImage sends an image that passed openImageFile. An image the phone has
// not answered for in time is a result of its own, neither success nor error.
func sendKlwpImage(ctx context.Context, inv AppInvoker, variable string, image io.Reader, mimeType string) (fap.ToolResult, error) {
	sender, ok := inv.(KlwpImageSender)
	if !ok {
		return fap.ToolResult{}, fmt.Errorf("%s: this connection cannot carry a file to the phone. Nothing was sent to the phone", KlwpImageAction)
	}
	res, err := sender.SendKlwpImage(ctx, variable, image, mimeType)
	var waiting *KlwpImageWaiting
	switch {
	case errors.As(err, &waiting):
		return fap.ToolResult{Status: fap.ToolStatusCompleted, Output: json.RawMessage(mustJSON(map[string]any{
			"variable": variable,
			"formula":  "$br(foci, " + variable + ")$",
			"fetched":  false,
			"waiting":  true,
			"until":    waiting.Until.Format(time.RFC3339),
			"note":     klwpWaitingNote,
		}))}, nil
	case errors.Is(err, ErrNoCapableDevice) && !errors.Is(err, ErrNoAppDevice):
		// Too old for any phone action, or only a desktop.
		return invokeLegacy(ctx, inv, KlwpImageAction, nil)
	case err != nil && !errors.Is(err, ErrNoAppDevice):
		return res, fmt.Errorf("%s: %w", KlwpImageAction, err)
	}
	return res, err
}

// invokeDevice runs an action on the phone's client handler, or on the Tasker
// handler of a phone whose app predates #2802.
func invokeDevice(ctx context.Context, inv AppInvoker, action string, args json.RawMessage) (fap.ToolResult, error) {
	res, err := inv.InvokeTool(ctx, ClientDeviceTool, action, args)
	if errors.Is(err, ErrNoCapableDevice) && !errors.Is(err, ErrNoAppDevice) {
		return invokeLegacy(ctx, inv, action, args)
	}
	return res, err
}

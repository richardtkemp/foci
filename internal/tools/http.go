package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"foci/internal/secrets"
	"foci/internal/tempdir"
	"foci/internal/tools/spill"
)

type fileAttachment struct {
	FieldName string `json:"field_name"`
	FilePath  string `json:"file_path"`
	Filename  string `json:"filename"`
}

// NewHTTPRequestTool creates an http_request tool with domain-locked secret resolution.
// Secrets referenced via {{secret:NAME}} are resolved server-side and validated
// against per-secret allowed_hosts before the request is sent. If store is nil,
// requests without secrets work normally but secret templates will fail.
// tempDir is used for auto-saving binary responses; if empty, /tmp/foci is used.
// autoBackgroundSecs is the threshold after which a running request is auto-backgrounded
// (0 disables). notifier delivers results when an auto-backgrounded request finishes.
// maxUploadFileSize is the max file size in bytes for multipart uploads (0 = 50MB default).
// maxSpillBytes is the ceiling on retained response bytes: the inline text path keeps a
// preview in the result and spills the full body (up to this cap) to disk (0 = 50MB default).
// maxResultChars is the agent's max_result_chars tool-result guard; it bounds that inline
// preview so a large text body can't flood the context (0 = no guard, 1MB preview).
func NewHTTPRequestTool(store *secrets.Store, tempDir string, autoBackgroundSecs func() int, maxUploadFileSize, maxSpillBytes, maxResultChars func() int64, notifier *AsyncNotifier, fileMode os.FileMode, opts ...FileOpt) *Tool {
	scope := newFileScope(fileScope{store: store}, opts)
	return &Tool{
		Name:        "http_request",
		ExecExport:  true,
		Positional:  []string{"url"},
		JSONOutput:  `{"status" (int), "status_text", "headers" ({name: [values]}, always included, secrets redacted), then either "body" (the inline text; when the response was larger, "body_file" is the full body on disk and "body_size" its bytes) or, for save_to and auto-saved binary responses, "saved_to" and "saved_bytes"}. "truncated": true when the body hit max_response_bytes or the spill ceiling. A backgrounded request prints {"result": "<the ack text>"}.`,
		Description: "Make an HTTP request. Secrets referenced via {{secret:NAME}} in headers are resolved server-side and validated against allowed_hosts. Secrets in request body/body_file/form_fields require the key to be listed in allowed_in_body in secrets.toml. Binary responses are auto-saved to files. Responses can be saved directly to a file path.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"url": {
					"type": "string",
					"description": "Request URL"
				},
				"method": {
					"type": "string",
					"description": "HTTP method (default GET)",
					"enum": ["GET", "POST", "PUT", "PATCH", "DELETE", "HEAD"]
				},
				"headers": {
					"type": "object",
					"description": "Request headers as key-value pairs. Use {{secret:NAME}} for credentials.",
					"additionalProperties": { "type": "string" }
				},
				"basic_auth": {
					"type": "string",
					"description": "HTTP Basic credentials as 'user:password', sent as Authorization: Basic <base64>. {{secret:NAME}} templates are resolved before encoding, e.g. '{{secret:NAME}}:' for an API key as username with an empty password. Mutually exclusive with an Authorization header."
				},
				"body": {
					"type": "string",
					"description": "Request body. Use {{secret:NAME}} for credentials. Mutually exclusive with body_file and files."
				},
				"body_file": {
					"type": "string",
					"description": "Read request body from this file path instead of inline body. Supports {{secret:NAME}} in file contents. Mutually exclusive with body and files. Use for large payloads that are impractical as inline strings."
				},
				"files": {
					"type": "array",
					"description": "File attachments for multipart/form-data upload. When files are present, the request is sent as multipart/form-data. Mutually exclusive with body. JSON array of objects: [{\"field_name\": \"file\" (required), \"file_path\": \"/path\" (required), \"filename\": \"override.pdf\" (optional, defaults to basename of file_path)}].",
					"items": {
						"type": "object",
						"properties": {
							"field_name": {
								"type": "string",
								"description": "Form field name (e.g. 'document', 'photo', 'file')"
							},
							"file_path": {
								"type": "string",
								"description": "Path to the file to upload"
							},
							"filename": {
								"type": "string",
								"description": "Override filename sent in the multipart header (optional, defaults to basename of file_path)"
							}
						},
						"required": ["field_name", "file_path"]
					}
				},
				"form_fields": {
					"type": "object",
					"description": "Additional form fields for multipart/form-data requests. Values support {{secret:NAME}} templates. Requires files.",
					"additionalProperties": { "type": "string" }
				},
				"query": {
					"type": "object",
					"description": "Query parameters as key-value pairs",
					"additionalProperties": { "type": "string" }
				},
				"save_to": {
					"type": "string",
					"description": "Save response body to this file path instead of returning it. The result is 'Saved N bytes to <path>' (preceded by the status line and response headers when include_headers is set). If save_from_json_path is also set, extracts and decodes that field from JSON response before saving."
				},
				"save_from_json_path": {
					"type": "string",
					"description": "Dot-separated JSON path to extract from response (e.g. 'data.0.url'). If the extracted value is a data: URI (data:image/png;base64,...), it is decoded to binary. Requires save_to."
				},
				"timeout": {
					"type": "integer",
					"description": "Request timeout in seconds (default 30, max 300)"
				},
				"max_response_bytes": {
					"type": "integer",
					"description": "Hard cap on the response body in bytes; anything past it is dropped. Without it, save_to/binary bodies are capped at 10MB, and a text body longer than the max_result_chars limit returns only its head inline, with the full body spilled to a file."
				},
				"background": {
					"type": "boolean",
					"description": "If true, run the request in the background immediately and deliver the result asynchronously."
				},
				"include_headers": {
					"type": "boolean",
					"description": "Include the HTTP status line and response headers before the body (default: body only, so the output pipes cleanly)"
				}
			},
			"required": ["url"]
		}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			return executeHTTPRequest(ctx, params, store, tempDir, autoBackgroundSecs(), maxUploadFileSize(), maxSpillBytes(), maxResultChars(), notifier, fileMode, scope)
		},
	}
}

func executeHTTPRequest(ctx context.Context, params json.RawMessage, store *secrets.Store, tempDir string, autoBackgroundSecs int, maxUploadFileSize, maxSpillBytes, maxResultChars int64, notifier *AsyncNotifier, fileMode os.FileMode, fs fileScope) (ToolResult, error) {
	p, err := UnmarshalParams[struct {
		URL              string            `json:"url"`
		Method           string            `json:"method"`
		Headers          map[string]string `json:"headers"`
		BasicAuth        string            `json:"basic_auth"`
		Body             string            `json:"body"`
		BodyFile         string            `json:"body_file"`
		Files            []fileAttachment  `json:"files"`
		FormFields       map[string]string `json:"form_fields"`
		Query            map[string]string `json:"query"`
		SaveTo           string            `json:"save_to"`
		SaveFromJSONPath string            `json:"save_from_json_path"`
		Timeout          int               `json:"timeout"`
		MaxResponseBytes int64             `json:"max_response_bytes"`
		Background       bool              `json:"background"`
		IncludeHeaders   bool              `json:"include_headers"`
	}](params)
	if err != nil {
		return ToolResult{}, err
	}

	if p.Method == "" {
		p.Method = "GET"
	}
	if p.SaveFromJSONPath != "" && p.SaveTo == "" {
		return ToolResult{}, fmt.Errorf("save_from_json_path requires save_to")
	}

	// Resolve and contain every file-path param before any I/O. body_file and
	// files[] are read, and save_to is written, inside foci-gw at full gateway
	// privilege, so each must lie in the agent's allowed areas (#3076) and
	// pass the blocklist (secrets file, /proc/self/environ). Isolated spawns
	// wrap this tool and confine the paths to their baseDir first.
	if p.BodyFile != "" {
		if p.BodyFile, err = fs.resolveFileArg(p.BodyFile); err != nil {
			return ToolResult{}, err
		}
	}
	for i := range p.Files {
		if p.Files[i].FilePath, err = fs.resolveFileArg(p.Files[i].FilePath); err != nil {
			return ToolResult{}, err
		}
	}
	if p.SaveTo != "" {
		if p.SaveTo, err = fs.resolveFileArg(p.SaveTo); err != nil {
			return ToolResult{}, err
		}
	}

	// basic_auth rides the header path as the Authorization value, so a secret
	// in it gets the header checks (allowed_hosts, https) and is resolved, and
	// only then encoded: the agent cannot base64 a secret it never sees (#2141).
	headers := p.Headers
	if p.BasicAuth != "" {
		headers = make(map[string]string, len(p.Headers)+1)
		for k, v := range p.Headers {
			if strings.EqualFold(k, "Authorization") {
				return ToolResult{}, fmt.Errorf("basic_auth and an Authorization header are mutually exclusive")
			}
			headers[k] = v
		}
		headers["Authorization"] = p.BasicAuth
	}

	// Validate params and resolve secrets
	resolved, err := validateAndResolveSecrets(SessionKeyFromContext(ctx), p.URL, p.Method, p.Body, p.BodyFile, headers, p.FormFields, p.Files, maxUploadFileSize, store)
	if err != nil {
		return ToolResult{}, err
	}
	var extraRedact []string
	if p.BasicAuth != "" {
		creds := resolved.headers["Authorization"]
		// The error must not quote the value: it may be a resolved secret.
		if !strings.Contains(creds, ":") {
			return ToolResult{}, fmt.Errorf("basic_auth must be user:password (the password may be empty, as in 'KEY:')")
		}
		token := base64.StdEncoding.EncodeToString([]byte(creds))
		resolved.headers["Authorization"] = "Basic " + token
		// The stores redact the raw secret only, and encoding hides it from that
		// scan, so a server echoing Authorization would hand the agent the
		// credential. Redacting the token covers the "Basic <token>" form too.
		if len(secrets.FindSecretRefs(p.BasicAuth)) > 0 {
			extraRedact = append(extraRedact, token)
		}
	}

	// Build URL with query params
	reqURL := p.URL
	if len(p.Query) > 0 {
		parsed, err := url.Parse(reqURL)
		if err != nil {
			return ToolResult{}, fmt.Errorf("parse URL: %w", err)
		}
		q := parsed.Query()
		for k, v := range p.Query {
			q.Set(k, v)
		}
		parsed.RawQuery = q.Encode()
		reqURL = parsed.String()
	}

	// Build request body
	var bodyReader io.Reader
	var multipartContentType string
	if len(p.Files) > 0 {
		buf, contentType, err := buildMultipartBody(p.Files, resolved.formFields, maxUploadFileSize)
		if err != nil {
			return ToolResult{}, err
		}
		bodyReader = buf
		multipartContentType = contentType
	} else if resolved.body != "" {
		bodyReader = strings.NewReader(resolved.body)
	}

	timeout := ResolveTimeout(p.Timeout, TimeoutConfig{DefaultSec: 30, MaxSec: 300})

	req, err := http.NewRequestWithContext(ctx, p.Method, reqURL, bodyReader)
	if err != nil {
		return ToolResult{}, fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("User-Agent", "Foci/1.0")
	for k, v := range resolved.headers {
		req.Header.Set(k, v)
	}
	if multipartContentType != "" {
		req.Header.Set("Content-Type", multipartContentType)
	}

	// Shared SSRF-safe client: validates the resolved IP on every dial (covering
	// redirects and DNS rebinding) and caps the redirect chain in all modes
	// (P1-4). When secrets are present, additionally block cross-domain redirects
	// so a secret header can't be replayed to another host.
	client := newSafeClient(timeout, defaultMaxRedirects)
	if resolved.hasSecrets {
		originalHost := req.URL.Hostname()
		base := client.CheckRedirect
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if err := base(req, via); err != nil {
				return err
			}
			if !strings.EqualFold(req.URL.Hostname(), originalHost) {
				return fmt.Errorf("blocked cross-domain redirect from %q to %q (secrets present)", originalHost, req.URL.Hostname())
			}
			// Secrets only travel over TLS: even a same-host redirect must stay
			// https (the base guard blocks https->http downgrades; this also
			// rejects an http hop when the request somehow began on http via a
			// loopback exemption). (P2-2.)
			if !strings.EqualFold(req.URL.Scheme, "https") {
				return fmt.Errorf("blocked non-https redirect to %q (secrets present)", req.URL.Scheme)
			}
			return nil
		}
	}

	doAndProcess := func(reqCtx context.Context) (ToolResult, error) {
		reqWithCtx := req.WithContext(reqCtx)
		resp, err := client.Do(reqWithCtx)
		if err != nil {
			return ToolResult{}, fmt.Errorf("request failed: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()
		return processHTTPResponse(SessionKeyFromContext(ctx), resp, p.URL, p.Method, p.SaveTo, p.SaveFromJSONPath, p.IncludeHeaders, WantsJSON(ctx), p.MaxResponseBytes, maxSpillBytes, maxResultChars, tempDir, store, extraRedact, fileMode)
	}

	displayURL := formatDisplayURL(p.URL, p.Method)

	// Try background execution (explicit or auto)
	if result, err, handled := runHTTPBackground(ctx, doAndProcess, displayURL, timeout, autoBackgroundSecs, p.Background, notifier); handled {
		return result, err
	}

	// No background — run directly
	return doAndProcess(ctx)
}

// processHTTPResponse reads and formats an HTTP response. The result is the
// body alone (or the "Saved N bytes" line alone) unless includeHeaders is set,
// in which case the "HTTP <status>\n<headers>\n\n" block precedes it. The
// choice lives here, in the tool, so every caller — exec bridge, API-backend
// tool call, background notifier — sees the same default; it used to be an
// exec-bridge-only strip, which left the flag out of the schema and the shell
// --help (#1817).
func processHTTPResponse(sessionKey string, resp *http.Response, reqURL, method, saveTo, saveFromJSONPath string, includeHeaders, asJSON bool, maxResponseBytes, maxSpillBytes, maxResultChars int64, tempDir string, store *secrets.Store, extraRedact []string, fileMode os.FileMode) (ToolResult, error) {
	if fileMode == 0 {
		fileMode = 0640
	}
	contentType := resp.Header.Get("Content-Type")

	// Determine save vs inline up front. An explicit save_to uses WriteFile
	// (the caller chose the path and may intend to overwrite); auto-saved binary
	// responses go to an atomically-created temp file (os.CreateTemp, O_EXCL) so
	// a predictable name in world-writable /tmp can't be pre-created or
	// symlinked by another process. The inline path streams instead of buffering.
	savePath := saveTo
	autoSave := false
	var autoDir, autoExt string
	if savePath == "" && isBinaryContentType(contentType) {
		autoSave = true
		autoDir = tempDir
		if autoDir == "" {
			autoDir = tempdir.Dir()
		}
		autoExt = extensionForContentType(contentType)
	}

	// writeAndClose writes data to an already-created file, sets its mode, and
	// closes it — used for the atomically-created auto-save temp file.
	writeAndClose := func(f *os.File, data []byte, mode os.FileMode) error {
		defer func() { _ = f.Close() }()
		if _, err := f.Write(data); err != nil {
			return err
		}
		return f.Chmod(mode)
	}

	// redactSecrets applies the secret store's redaction. It covers the header
	// block AND the inline body preview — before 2026-09-01 only the body was
	// covered, so a resolved {{secret:}} echoed back in a response header
	// printed raw. extraRedact carries request-derived secret forms the store
	// cannot know, such as an encoded basic_auth credential (#2141).
	redactSecrets := func(s string) string {
		// First, because the encoded form of a secret can be a part of one.
		for _, v := range extraRedact {
			s = strings.ReplaceAll(s, v, "[REDACTED]")
		}
		if store != nil {
			s = store.Redact(s)
		}
		return s
	}

	holdsSecret := func(data string) bool {
		return store != nil && store.HoldsSecret(data) ||
			slices.ContainsFunc(extraRedact, func(v string) bool { return strings.Contains(data, v) })
	}

	// Format the response header block: every header the server sent, sorted by
	// name for a stable result, one line per value (a header may repeat). This
	// replaced a four-name allowlist (Content-Type, Content-Length, Location,
	// X-Request-Id) which made Retry-After, the x-ratelimit-* family and Link
	// unreachable through the tool at any flag combination (#1810). Redaction is
	// what makes showing everything safe for foci's OWN secrets; it does not
	// mask a server-minted credential such as a Set-Cookie session value — a
	// deliberate trade (Dick, 2026-09-01).
	// headerPrefix is what goes in front of the body / Saved line: the header
	// block plus a blank-line separator when asked for, nothing otherwise.
	headerPrefix := func() string {
		if !includeHeaders {
			return ""
		}
		var hdr strings.Builder
		fmt.Fprintf(&hdr, "HTTP %s\n", resp.Status)
		names := make([]string, 0, len(resp.Header))
		for name := range resp.Header {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			for _, v := range resp.Header[name] {
				fmt.Fprintf(&hdr, "%s: %s\n", name, v)
			}
		}
		return redactSecrets(hdr.String()) + "\n"
	}

	// jsonResult is the --json form (#1215): status and every header always,
	// plus the save or body fields the text form would have printed.
	jsonResult := func(extra map[string]any) (ToolResult, error) {
		headers := make(map[string][]string, len(resp.Header))
		for name, vals := range resp.Header {
			red := make([]string, len(vals))
			for i, v := range vals {
				red[i] = redactSecrets(v)
			}
			headers[name] = red
		}
		out := map[string]any{"status": resp.StatusCode, "status_text": resp.Status, "headers": headers}
		for k, v := range extra {
			out[k] = v
		}
		return JSONResult(out)
	}

	if savePath != "" || autoSave {
		bodyLimit := getResponseBodyLimit(contentType, saveTo, maxResponseBytes)
		body, err := io.ReadAll(io.LimitReader(resp.Body, bodyLimit))
		if err != nil {
			return ToolResult{}, fmt.Errorf("read response: %w", err)
		}
		if parsed, perr := url.Parse(reqURL); perr == nil {
			http_requestLog.Debugf("session=%s response %s %s status=%d body=%d", sessionKey, method, parsed.Hostname(), resp.StatusCode, len(body))
		}

		saveData := body
		binary := isBinaryContentType(contentType)

		// Extract from JSON response if save_from_json_path is set
		if saveFromJSONPath != "" {
			extracted, err := extractJSONPath(body, saveFromJSONPath)
			if err != nil {
				return ToolResult{}, fmt.Errorf("extract %s from JSON: %w", saveFromJSONPath, err)
			}
			// If it's a data: URI, decode it
			if decoded, err := decodeDataURI(extracted); err == nil {
				saveData = decoded
				binary = true
			} else {
				// Not a data URI — save the extracted string as-is
				saveData = []byte(extracted)
				binary = false
			}
		}

		// The saved file gets the inline result's echo protection (#3077): the
		// agent can read it. Text is scrubbed. Binary data cannot be scrubbed
		// without corrupting it, so a binary body that holds a secret value is
		// refused and nothing is written. The error names no value.
		if !binary {
			saveData = []byte(redactSecrets(string(saveData)))
		} else if holdsSecret(string(saveData)) {
			return ToolResult{}, fmt.Errorf("response not saved: the binary body contains a configured secret value, and binary data cannot be redacted without corrupting it")
		}

		if autoSave {
			if err := os.MkdirAll(autoDir, 0755); err != nil {
				return ToolResult{}, fmt.Errorf("create temp dir: %w", err)
			}
			f, err := os.CreateTemp(autoDir, "http-*"+autoExt)
			if err != nil {
				return ToolResult{}, fmt.Errorf("create temp file: %w", err)
			}
			savePath = f.Name()
			if werr := writeAndClose(f, saveData, fileMode); werr != nil {
				_ = os.Remove(savePath)
				return ToolResult{}, fmt.Errorf("write response to %s: %w", savePath, werr)
			}
		} else {
			if err := os.MkdirAll(filepath.Dir(savePath), 0755); err != nil {
				return ToolResult{}, fmt.Errorf("create parent dirs for save_to: %w", err)
			}
			if err := os.WriteFile(savePath, saveData, fileMode); err != nil {
				return ToolResult{}, fmt.Errorf("write response to %s: %w", savePath, err)
			}
		}
		http_requestLog.Debugf("session=%s saved %d bytes to %s", sessionKey, len(saveData), savePath)
		if asJSON {
			return jsonResult(map[string]any{"saved_to": savePath, "saved_bytes": len(saveData)})
		}
		return TextResult(fmt.Sprintf("%sSaved %d bytes to %s", headerPrefix(), len(saveData), savePath)), nil
	}

	// Inline text path: stream the body through a spiller. The first `preview`
	// bytes stay in memory (the model-facing head); the full body — up to the
	// `ceiling` DoS cap — overflows to a temp file so the agent can recover it.
	// We do NOT truncate-with-marker or signal here: that's done by the layer
	// above (the API guard via ResultFile/ResultSize, or CC for exec-bridge
	// calls), where it won't corrupt a shell pipe.
	preview := getResponseBodyLimit(contentType, "", maxResponseBytes) // text limit (1MB default, or override); capped below
	ceiling := maxSpillBytes
	if ceiling <= 0 {
		ceiling = 50 << 20 // 50MB fallback
	}
	// An explicit max_response_bytes is a hard cap on the body, not just the
	// preview size: the caller asked for at most N bytes, so nothing past it is
	// kept or spilled (#2098). The DoS ceiling still wins when it is lower.
	userCapped := maxResponseBytes > 0 && maxResponseBytes < ceiling
	if userCapped {
		ceiling = maxResponseBytes
	}
	// The inline head is bounded by the agent's tool-result guard, same as the
	// shell tool's spill threshold: 1MB inline is ~250k tokens (#2107). The
	// rest of the body still spills, up to the ceiling.
	if maxResultChars > 0 && preview > maxResultChars {
		preview = maxResultChars
	}
	if preview > ceiling {
		preview = ceiling
	}
	spillDir := tempDir
	if spillDir == "" {
		spillDir = tempdir.Dir()
	}
	sw := spill.New(preview, ceiling, spillDir)
	if _, err := io.Copy(sw, resp.Body); err != nil {
		sw.Cleanup()
		return ToolResult{}, fmt.Errorf("read response: %w", err)
	}
	if err := sw.Close(); err != nil {
		sw.Cleanup()
		return ToolResult{}, fmt.Errorf("buffer response: %w", err)
	}

	if parsed, err := url.Parse(reqURL); err == nil {
		http_requestLog.Debugf("session=%s response %s %s status=%d body=%d", sessionKey, method, parsed.Hostname(), resp.StatusCode, sw.Total())
	}
	if sw.Truncated() && userCapped {
		http_requestLog.Debugf("session=%s response truncated to max_response_bytes %d (got %d)", sessionKey, ceiling, sw.Total())
	} else if sw.Truncated() {
		http_requestLog.Warnf("session=%s response exceeded spill ceiling %d bytes (got %d) — body truncated on disk", sessionKey, ceiling, sw.Total())
	}

	// Scrub the spill file before anything reads it: foci-call streams it to a
	// delegated agent's stdout and an API agent is told to read it, so the echo
	// protection must not depend on body size (#2885). The preview below is read
	// back from this file, so it cannot end in the start of a secret either. If
	// the scrub fails the file is still raw, so it must not be handed on.
	// Redaction is defence-in-depth, not a boundary.
	if sw.Spilled() {
		if err := spill.ScrubFile(sw.FilePath(), redactSecrets); err != nil {
			sw.Cleanup()
			return ToolResult{}, fmt.Errorf("scrub spilled response: %w", err)
		}
	}
	bodyStr := redactSecrets(sw.String())

	if asJSON {
		// The spill file is named rather than streamed: streaming it would put
		// the raw body, not JSON, on stdout.
		extra := map[string]any{"body": bodyStr}
		if sw.Spilled() {
			extra["body_file"] = sw.FilePath()
			extra["body_size"] = sw.Total()
		}
		if sw.Truncated() {
			extra["truncated"] = true
		}
		return jsonResult(extra)
	}

	result := TextResult(headerPrefix() + bodyStr)
	if sw.Spilled() {
		result.ResultFile = sw.FilePath() // scrubbed body on disk; full content for the agent / pipe
		result.ResultSize = sw.Total()
		result.FileRedacted = true
	}
	return result, nil
}

// normalizeContentType extracts the MIME type from a Content-Type header,
// removing parameters like charset and boundary.
func normalizeContentType(ct string) string {
	ct = strings.ToLower(strings.TrimSpace(ct))
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	return ct
}

// getResponseBodyLimit determines the max response body size based on content type and options.
func getResponseBodyLimit(contentType, saveTo string, maxResponseBytes int64) int64 {
	limit := int64(1024 * 1024) // 1MB default
	if saveTo != "" || isBinaryContentType(contentType) {
		limit = 10 * 1024 * 1024 // 10MB for files/binary
	}
	if maxResponseBytes > 0 {
		limit = maxResponseBytes
	}
	return limit
}

// formatDisplayURL creates a concise URL representation for logging.
func formatDisplayURL(urlStr, method string) string {
	if parsed, err := url.Parse(urlStr); err == nil {
		return method + " " + parsed.Hostname() + parsed.Path
	}
	return urlStr
}

// isBinaryContentType returns true for content types that are binary (not text).
func isBinaryContentType(ct string) bool {
	ct = normalizeContentType(ct)
	if ct == "" {
		return false
	}
	// Explicit text types
	if strings.HasPrefix(ct, "text/") {
		return false
	}
	// Common text-like application types
	textTypes := []string{
		"application/json",
		"application/xml",
		"application/javascript",
		"application/x-www-form-urlencoded",
		"application/graphql",
		"application/ld+json",
		"application/xhtml+xml",
		"application/atom+xml",
		"application/rss+xml",
		"application/soap+xml",
		"application/yaml",
		"application/toml",
	}
	for _, t := range textTypes {
		if ct == t {
			return false
		}
	}
	// Treat anything with +json or +xml suffix as text
	if strings.HasSuffix(ct, "+json") || strings.HasSuffix(ct, "+xml") {
		return false
	}
	// Everything else under image/, audio/, video/ is binary
	if strings.HasPrefix(ct, "image/") || strings.HasPrefix(ct, "audio/") ||
		strings.HasPrefix(ct, "video/") || strings.HasPrefix(ct, "application/octet-stream") ||
		strings.HasPrefix(ct, "application/pdf") || strings.HasPrefix(ct, "application/zip") {
		return true
	}
	// Unknown application/* types — treat as binary to be safe
	if strings.HasPrefix(ct, "application/") {
		return true
	}
	return false
}

// extensionForContentType returns a file extension for common content types.
func extensionForContentType(ct string) string {
	ct = normalizeContentType(ct)
	switch ct {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/svg+xml":
		return ".svg"
	case "audio/mpeg":
		return ".mp3"
	case "audio/wav":
		return ".wav"
	case "audio/ogg":
		return ".ogg"
	case "video/mp4":
		return ".mp4"
	case "application/pdf":
		return ".pdf"
	case "application/zip":
		return ".zip"
	case "application/octet-stream":
		return ".bin"
	default:
		return ".bin"
	}
}

// extractJSONPath extracts a string value from JSON using a dot-separated path.
// Array indices are supported (e.g. "data.0.url"). Returns the raw string value.
func extractJSONPath(data []byte, path string) (string, error) {
	var root interface{}
	if err := json.Unmarshal(data, &root); err != nil {
		return "", fmt.Errorf("parse JSON: %w", err)
	}

	parts := strings.Split(path, ".")
	current := root
	for _, part := range parts {
		switch v := current.(type) {
		case map[string]interface{}:
			val, ok := v[part]
			if !ok {
				return "", fmt.Errorf("key %q not found", part)
			}
			current = val
		case []interface{}:
			idx, err := strconv.Atoi(part)
			if err != nil {
				return "", fmt.Errorf("expected array index, got %q", part)
			}
			if idx < 0 || idx >= len(v) {
				return "", fmt.Errorf("array index %d out of range (len %d)", idx, len(v))
			}
			current = v[idx]
		default:
			return "", fmt.Errorf("cannot index into %T at %q", current, part)
		}
	}

	switch v := current.(type) {
	case string:
		return v, nil
	default:
		// For non-string values, marshal back to JSON
		b, err := json.Marshal(v)
		if err != nil {
			return "", fmt.Errorf("marshal extracted value: %w", err)
		}
		return string(b), nil
	}
}

// decodeDataURI decodes a data: URI (e.g. "data:image/png;base64,iVBOR...")
// into raw bytes. Returns an error if the string is not a valid data URI.
func decodeDataURI(s string) ([]byte, error) {
	if !strings.HasPrefix(s, "data:") {
		return nil, fmt.Errorf("not a data URI")
	}
	// Format: data:[<mediatype>][;base64],<data>
	commaIdx := strings.IndexByte(s, ',')
	if commaIdx < 0 {
		return nil, fmt.Errorf("malformed data URI: no comma")
	}
	meta := s[5:commaIdx] // between "data:" and ","
	payload := s[commaIdx+1:]

	if strings.HasSuffix(meta, ";base64") {
		return base64.StdEncoding.DecodeString(payload)
	}
	// Non-base64 data URI — return raw bytes
	return []byte(payload), nil
}

// buildMultipartBody constructs a multipart/form-data body from file attachments
// and form fields. Returns the buffer, Content-Type with boundary, and any error.
func buildMultipartBody(files []fileAttachment, formFields map[string]string, maxFileSize int64) (*bytes.Buffer, string, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)

	// Write text form fields first
	for k, v := range formFields {
		if err := w.WriteField(k, v); err != nil {
			return nil, "", fmt.Errorf("write form field %q: %w", k, err)
		}
	}

	// Write file parts
	for _, f := range files {
		if f.FieldName == "" {
			return nil, "", fmt.Errorf("file attachment missing field_name")
		}
		if f.FilePath == "" {
			return nil, "", fmt.Errorf("file attachment missing file_path")
		}

		// Validate file exists and check size
		info, err := os.Stat(f.FilePath)
		if err != nil {
			return nil, "", fmt.Errorf("file %q: %w", f.FilePath, err)
		}
		if info.IsDir() {
			return nil, "", fmt.Errorf("file %q is a directory", f.FilePath)
		}
		if info.Size() > maxFileSize {
			return nil, "", fmt.Errorf("file %q is %d bytes, exceeds %dMB limit", f.FilePath, info.Size(), maxFileSize/(1024*1024))
		}

		filename := f.Filename
		if filename == "" {
			filename = filepath.Base(f.FilePath)
		}

		part, err := w.CreateFormFile(f.FieldName, filename)
		if err != nil {
			return nil, "", fmt.Errorf("create form file %q: %w", f.FieldName, err)
		}

		file, err := os.Open(f.FilePath)
		if err != nil {
			return nil, "", fmt.Errorf("open %q: %w", f.FilePath, err)
		}
		_, err = io.Copy(part, file)
		_ = file.Close()
		if err != nil {
			return nil, "", fmt.Errorf("write file %q: %w", f.FilePath, err)
		}
	}

	if err := w.Close(); err != nil {
		return nil, "", fmt.Errorf("close multipart writer: %w", err)
	}

	return &buf, w.FormDataContentType(), nil
}

// isPrivateIP checks whether a hostname resolves to a private/loopback/link-local
// address. Used to block SSRF in isolated spawn contexts.
func isPrivateIP(hostname string) bool {
	// Check well-known names first
	if hostname == "localhost" {
		return true
	}

	ips, err := net.LookupHost(hostname)
	if err != nil {
		return false // can't resolve — let the request fail naturally
	}

	for _, ipStr := range ips {
		if isBlockedIP(net.ParseIP(ipStr)) {
			return true
		}
	}
	return false
}

// NewIsolatedHTTPRequestTool wraps an http_request tool for raw/isolated spawns.
// It blocks requests to private/loopback/link-local IPs (SSRF) and confines
// body_file, save_to, and every files[].file_path to baseDir (plus the
// blocklist), so a sandboxed spawn cannot read or write outside its temp dir
// via file params.
func NewIsolatedHTTPRequestTool(base *Tool, store *secrets.Store, baseDir string) *Tool {
	fs := fileScope{store: store, baseDir: baseDir}
	return &Tool{
		Name:        base.Name,
		Description: base.Description,
		Parameters:  base.Parameters,
		Execute: func(ctx context.Context, input json.RawMessage) (ToolResult, error) {
			p, err := UnmarshalParams[struct {
				URL string `json:"url"`
			}](input)
			if err != nil {
				return ToolResult{}, err
			}

			parsed, err := url.Parse(p.URL)
			if err != nil {
				return ToolResult{}, fmt.Errorf("invalid URL: %w", err)
			}

			hostname := parsed.Hostname()
			if isPrivateIP(hostname) {
				return ToolResult{}, fmt.Errorf("requests to private/loopback addresses are blocked in isolated mode")
			}

			contained, err := rewriteContainedPaths(input, fs, []string{"body_file", "save_to"}, "files", "file_path")
			if err != nil {
				return ToolResult{}, err
			}
			return base.Execute(ctx, contained)
		},
	}
}

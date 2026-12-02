// Package titleprefix is a Traefik middleware plugin that makes browser tabs
// of berth services show a prefix (e.g. "[berth] ") before the page title.
//
// berth embeds this file and copies it into the berth-traefik container as a
// local plugin, where Traefik interprets it with Yaegi. Keep it to the
// standard library and simple Go so Yaegi can run it.
//
// It only touches page loads (GET requests that accept text/html and get an
// uncompressed 200 text/html response): it inserts a small script before
// </head> that prefixes document.title and keeps the prefix when the app
// changes the title later. API calls, assets and websockets pass through.
package titleprefix

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

// Config is the middleware configuration set through Traefik labels.
type Config struct {
	Prefix string `json:"prefix,omitempty"`
}

// CreateConfig returns the default configuration.
func CreateConfig() *Config { return &Config{} }

type titlePrefix struct {
	next   http.Handler
	script []byte
}

// New creates the middleware.
func New(ctx context.Context, next http.Handler, cfg *Config, name string) (http.Handler, error) {
	return &titlePrefix{next: next, script: []byte(Script(cfg.Prefix))}, nil
}

// Script returns the <script> element that keeps prefix on document.title.
func Script(prefix string) string {
	p, _ := json.Marshal(prefix) // escapes <, > and & too, so it is safe inside <script>
	return "<script>(()=>{const p=" + string(p) +
		";const f=()=>{if(!document.title.startsWith(p))document.title=p+document.title};" +
		"f();new MutationObserver(f).observe(document.head,{subtree:true,childList:true,characterData:true})})()</script>"
}

func (t *titlePrefix) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet || req.Header.Get("Upgrade") != "" ||
		!strings.Contains(req.Header.Get("Accept"), "text/html") {
		t.next.ServeHTTP(rw, req)
		return
	}
	// Ask for an uncompressed page so it can be edited.
	req.Header.Del("Accept-Encoding")
	w := &writer{rw: rw}
	t.next.ServeHTTP(w, req)
	w.finish(t.script)
}

// writer buffers the response only when it is an HTML page it can edit.
type writer struct {
	rw     http.ResponseWriter
	status int
	wrote  bool
	html   bool
	buf    bytes.Buffer
}

func (w *writer) Header() http.Header { return w.rw.Header() }

func (w *writer) WriteHeader(code int) {
	if w.wrote {
		return
	}
	w.wrote = true
	w.status = code
	h := w.rw.Header()
	w.html = code == http.StatusOK && h.Get("Content-Encoding") == "" &&
		strings.HasPrefix(strings.ToLower(h.Get("Content-Type")), "text/html")
	if !w.html {
		w.rw.WriteHeader(code)
	}
}

func (w *writer) Write(b []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	if w.html {
		return w.buf.Write(b)
	}
	return w.rw.Write(b)
}

func (w *writer) Flush() {
	if w.html {
		return
	}
	if f, ok := w.rw.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *writer) finish(script []byte) {
	if !w.html {
		return
	}
	body := Inject(w.buf.Bytes(), script)
	w.rw.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.rw.WriteHeader(w.status)
	_, _ = w.rw.Write(body)
}

// Inject inserts script before </head>, or before <body when there is no
// </head>. A page with neither is returned unchanged.
func Inject(page, script []byte) []byte {
	lower := bytes.ToLower(page)
	i := bytes.Index(lower, []byte("</head>"))
	if i < 0 {
		i = bytes.Index(lower, []byte("<body"))
	}
	if i < 0 {
		return page
	}
	out := make([]byte, 0, len(page)+len(script))
	out = append(out, page[:i]...)
	out = append(out, script...)
	return append(out, page[i:]...)
}

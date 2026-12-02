package titleprefix

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func serve(t *testing.T, accept, ctype, enc, body string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	var gotEnc string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotEnc = r.Header.Get("Accept-Encoding")
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("Content-Length", "999")
		if enc != "" {
			w.Header().Set("Content-Encoding", enc)
		}
		_, _ = w.Write([]byte(body))
	})
	h, err := New(context.Background(), next, &Config{Prefix: "[berth] "}, "t")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept", accept)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec, gotEnc
}

func TestInjectsIntoPages(t *testing.T) {
	page := "<!doctype html><html><HEAD><title>App</title></HEAD><body>hi</body></html>"
	rec, enc := serve(t, "text/html,*/*", "text/html; charset=utf-8", "", page)
	got := rec.Body.String()
	want := strings.Replace(page, "</HEAD>", Script("[berth] ")+"</HEAD>", 1)
	if got != want {
		t.Fatalf("body = %q, want %q", got, want)
	}
	if enc != "" {
		t.Errorf("upstream got Accept-Encoding %q, want it removed", enc)
	}
	if cl := rec.Header().Get("Content-Length"); cl != strconv.Itoa(len(want)) {
		t.Errorf("Content-Length = %s, want %d", cl, len(want))
	}
}

func TestPassesThroughOtherResponses(t *testing.T) {
	cases := []struct{ name, accept, ctype, enc string }{
		{"api call", "application/json", "text/html", ""},
		{"json response", "text/html", "application/json", ""},
		{"compressed", "text/html", "text/html", "gzip"},
	}
	for _, c := range cases {
		body := "<html><head></head></html>"
		rec, _ := serve(t, c.accept, c.ctype, c.enc, body)
		if rec.Body.String() != body {
			t.Errorf("%s: body changed to %q", c.name, rec.Body.String())
		}
	}
}

func TestInjectFallbacks(t *testing.T) {
	s := []byte("<s>")
	if got := string(Inject([]byte("<p>x</p><body>y"), s)); got != "<p>x</p><s><body>y" {
		t.Errorf("no </head>: %q", got)
	}
	if got := string(Inject([]byte("plain"), s)); got != "plain" {
		t.Errorf("no head or body: %q", got)
	}
}

func TestScriptEscapesPrefix(t *testing.T) {
	if s := Script("</script><b>"); strings.Count(s, "</script>") != 1 {
		t.Errorf("prefix can close the script: %s", s)
	}
}

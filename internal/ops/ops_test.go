package ops

import (
	"strings"
	"testing"
)

func TestInjectEnvAddsAfterEveryFrom(t *testing.T) {
	df := "FROM node:22 AS build\nRUN npm run build\nfrom scratch AS out\nCOPY --from=build /src/dist /"
	got, err := InjectEnv(df, map[string]string{"VITE_API_URL": "http://api.demo.localhost", "A": `quote"d`})
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(got, `ENV VITE_API_URL="http://api.demo.localhost"`); n != 2 {
		t.Fatalf("want ENV after both FROM lines, got %d:\n%s", n, got)
	}
	if !strings.Contains(got, `ENV A="quote\"d"`) {
		t.Fatalf("value not quoted:\n%s", got)
	}
	if same, _ := InjectEnv(df, nil); same != df {
		t.Fatal("no env should leave the Dockerfile unchanged")
	}
}

func TestInjectEnvEscapesForDockerfile(t *testing.T) {
	got, err := InjectEnv("FROM alpine", map[string]string{"A": `p$ss\w0rd "x" café`})
	if err != nil {
		t.Fatal(err)
	}
	// $ must not be substituted, backslash kept literally, non-ASCII untouched.
	if want := `ENV A="p\$ss\\w0rd \"x\" café"`; !strings.Contains(got, want) {
		t.Fatalf("want %s in:\n%s", want, got)
	}

	// A `# escape=` directive changes the escape character.
	got, err = InjectEnv("# escape=`\nFROM mcr.microsoft.com/windows", map[string]string{"A": `C:\a$b`})
	if err != nil {
		t.Fatal(err)
	}
	if want := "ENV A=\"C:\\a`$b\""; !strings.Contains(got, want) {
		t.Fatalf("want %s in:\n%s", want, got)
	}
}

func TestInjectEnvRejectsUnsafeInput(t *testing.T) {
	for _, env := range []map[string]string{
		{"A=1\nRUN echo pwned": "x"},
		{"A B": "x"},
		{"A": "line1\nRUN echo pwned"},
		{"A": "tab\there"},
	} {
		if _, err := InjectEnv("FROM alpine", env); err == nil {
			t.Fatalf("%q should be rejected", env)
		}
	}
}

func TestCheckNames(t *testing.T) {
	if err := checkNames("guestbook", "api"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "Guestbook", "my_app", "a b", "a--b"} {
		if err := checkNames(bad, ""); err == nil {
			t.Fatalf("%q should be rejected", bad)
		}
	}
}

func TestNamesDoNotCollide(t *testing.T) {
	// Before the "--" separator, ("a-b","c") and ("a","b-c") both became "a-b-c".
	pairs := [][2]string{{"a-b", "c"}, {"a", "b-c"}, {"a", "b"}, {"ab", "c"}}
	dataVolume := func(p, s string) string { return volumeName(p, s, "data") }
	for _, f := range []func(string, string) string{containerName, imageTag, dataVolume, routerName} {
		seen := map[string][2]string{}
		for _, p := range pairs {
			n := f(p[0], p[1])
			if prev, ok := seen[n]; ok {
				t.Fatalf("%v and %v both map to %q", prev, p, n)
			}
			seen[n] = p
		}
	}
}

func TestPickPort(t *testing.T) {
	cases := []struct {
		in   []string
		want int
	}{
		{nil, 8080},
		{[]string{"2019/tcp", "8080/tcp"}, 8080}, // zbpack static site (Caddy)
		{[]string{"9090/tcp", "3000/tcp"}, 3000},
		{[]string{"5432/tcp"}, 5432},
		{[]string{"53/udp", "9000/tcp"}, 9000},
		{[]string{"2019/tcp"}, 8080},
	}
	for _, c := range cases {
		if got := pickPort(c.in); got != c.want {
			t.Errorf("pickPort(%v) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestCheckHTTP(t *testing.T) {
	const proxy404 = "404 page not found\n"
	type resp struct {
		code int
		body string
	}
	cases := []struct {
		name       string
		healthPath string
		routes     map[string]resp // missing path -> app 404
		want       healthVerdict
		wantIn     string
	}{
		{"root ok", "", map[string]resp{"/": {200, "hi"}}, healthOK, "/ -> 200"},
		{"redirect counts as up", "", map[string]resp{"/": {302, ""}}, healthOK, "-> 302"},
		{"proxy has no route yet", "", map[string]resp{"/": {404, proxy404}}, healthWait, "no route yet"},
		{"server error keeps waiting", "", map[string]resp{"/": {503, ""}}, healthWait, "-> 503"},
		{"root 404 falls back to /healthz", "", map[string]resp{"/healthz": {200, "{}"}}, healthOK, "/healthz -> 200"},
		{"fallback unhealthy keeps waiting", "", map[string]resp{"/health": {503, "db down"}}, healthWait, "/health -> 503"},
		{"no health endpoint at all", "", map[string]resp{}, healthOK, "unverified"},
		{"explicit path ok", "/ready", map[string]resp{"/ready": {204, ""}}, healthOK, "/ready -> 204"},
		{"explicit path without slash", "ready", map[string]resp{"/ready": {200, ""}}, healthOK, "/ready -> 200"},
		{"explicit path missing fails", "/nope", map[string]resp{"/healthz": {200, ""}}, healthFail, "does not exist"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			get := func(path string) (int, string, error) {
				if r, ok := c.routes[path]; ok {
					return r.code, r.body, nil
				}
				return 404, "Cannot GET " + path, nil
			}
			got, msg := checkHTTP(get, "http://api.demo.localhost", c.healthPath)
			if got != c.want || !strings.Contains(msg, c.wantIn) {
				t.Fatalf("got (%d, %q), want (%d, containing %q)", got, msg, c.want, c.wantIn)
			}
		})
	}
}

func TestVolumeBelongs(t *testing.T) {
	cases := []struct {
		vol, project, svc string
		want              bool
	}{
		{"deployer-gb--postgres--data", "gb", "", true},
		{"deployer-gb--postgres--data", "gb", "postgres", true},
		{"deployer-gb--app--uploads", "gb", "app", true},
		{"deployer-gb--postgres--data", "gb", "redis", false},
		{"deployer-gb--app--data", "gb", "ap", false},        // service with a shorter name
		{"deployer-gb-run--postgres--data", "gb", "", false}, // project with a longer name
		{"other-volume", "gb", "", false},
	}
	for _, c := range cases {
		if got := volumeBelongs(c.vol, c.project, c.svc); got != c.want {
			t.Errorf("volumeBelongs(%q, %q, %q) = %v, want %v", c.vol, c.project, c.svc, got, c.want)
		}
	}
}

func TestPrunedTotal(t *testing.T) {
	cases := map[string]string{
		"ID\tRECLAIMABLE\tSIZE\nabc\ttrue\t1.2GB\nTotal:\t10.9GB\n":           "10.9GB",
		"Deleted build cache objects:\nabc\n\nTotal reclaimed space: 512MB\n": "512MB",
		"": "0B",
	}
	for in, want := range cases {
		if got := prunedTotal(in); got != want {
			t.Errorf("prunedTotal(%q) = %q, want %q", in, got, want)
		}
	}
}

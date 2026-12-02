package ops

import (
	"reflect"
	"strings"
	"testing"

	"github.com/andrewyang/berth/internal/cloudflare"
)

func TestZoneForHost(t *testing.T) {
	zones := []cloudflare.Zone{{ID: "z1", Name: "example.com"}, {ID: "z2", Name: "other.dev"}}
	for _, tc := range []struct {
		host, zone, err string
	}{
		{"photos.example.com", "z1", ""},
		{"api.other.dev", "z2", ""},
		{"a.b.example.com", "", "two levels"},
		{"example.com", "", "not under a domain"},
		{"photos.nope.io", "", "not under a domain"},
		{"-bad.example.com", "", "not a valid DNS name"},
		{"notexample.com", "", "not under a domain"},
	} {
		z, err := zoneForHost(tc.host, zones)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: err = %v, want %q", tc.host, err, tc.err)
			}
			continue
		}
		if err != nil || z.ID != tc.zone {
			t.Errorf("%s: zone %q err %v, want %q", tc.host, z.ID, err, tc.zone)
		}
	}
}

func TestWithRouteKeepsCatchAllLastAndOtherRules(t *testing.T) {
	rules := []cloudflare.IngressRule{
		{Hostname: "manual.example.com", Service: "http://localhost:9000"},
		{Service: "http_status:404"},
	}
	got := withRoute(rules, "app.example.com")
	want := []cloudflare.IngressRule{
		{Hostname: "manual.example.com", Service: "http://localhost:9000"},
		{Hostname: "app.example.com", Service: tunnelOrigin},
		{Service: "http_status:404"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("withRoute = %+v", got)
	}
	// Adding again does not duplicate; the original slice is not changed.
	if again := withRoute(got, "app.example.com"); !reflect.DeepEqual(again, want) {
		t.Fatalf("second withRoute = %+v", again)
	}
	if len(rules) != 2 || rules[1].Service != "http_status:404" {
		t.Fatalf("input changed: %+v", rules)
	}
	if back := withoutRoute(got, "APP.example.com"); !reflect.DeepEqual(back, rules) {
		t.Fatalf("withoutRoute = %+v", back)
	}
	// No catch-all at all: one is added.
	if r := withRoute(nil, "a.example.com"); len(r) != 2 || r[1].Hostname != "" {
		t.Fatalf("withRoute(nil) = %+v", r)
	}
	if r := withoutRoute([]cloudflare.IngressRule{{Hostname: "a.example.com", Service: "x"}}, "a.example.com"); len(r) != 1 || r[0].Service != "http_status:404" {
		t.Fatalf("withoutRoute to empty = %+v", r)
	}
}

func TestDynamicConfig(t *testing.T) {
	got := dynamicConfig([]publicService{
		{Project: "shop", Service: "web", Host: "shop.example.com"},
		{Project: "immich", Service: "photos", Host: "photos.example.com"},
	})
	want := "# Written by berth: routes for services published through Cloudflare.\n" +
		"http:\n  routers:\n" +
		"    public-immich--photos:\n      rule: \"Host(`photos.example.com`)\"\n      entryPoints: [web]\n      service: \"immich--photos@docker\"\n" +
		"    public-shop--web:\n      rule: \"Host(`shop.example.com`)\"\n      entryPoints: [web]\n      service: \"shop--web@docker\"\n"
	if got != want {
		t.Fatalf("dynamicConfig =\n%s\nwant\n%s", got, want)
	}
	if empty := dynamicConfig(nil); !strings.HasSuffix(empty, "{}\n") {
		t.Fatalf("empty config = %q", empty)
	}
}

func TestFrontendURLRewrites(t *testing.T) {
	t.Setenv("BERTH_DOMAIN", "")
	env := map[string]string{
		"VITE_API_URL":  "http://api.shop.localhost",
		"VITE_AUTH_URL": "http://auth.shop.localhost:8080/login",
		"VITE_OTHER":    "http://api.blog.localhost", // another project
		"VITE_TITLE":    "Shop",
	}
	if refs := localRefs(env, "shop", "web"); !reflect.DeepEqual(refs, []string{"api", "auth"}) {
		t.Fatalf("localRefs = %v", refs)
	}
	if refs := localRefs(env, "shop", "api"); !reflect.DeepEqual(refs, []string{"auth"}) {
		t.Fatalf("localRefs without self = %v", refs)
	}
	urls := map[string]string{"api": "https://api-shop.example.com"} // auth not published
	pub := toInternet(env, "shop", urls)
	if pub["VITE_API_URL"] != "https://api-shop.example.com" || pub["VITE_AUTH_URL"] != env["VITE_AUTH_URL"] ||
		pub["VITE_OTHER"] != env["VITE_OTHER"] || pub["VITE_TITLE"] != "Shop" {
		t.Fatalf("toInternet = %v", pub)
	}
	rec := publicRecord{Services: []publicService{
		{Project: "shop", Service: "api", Host: "api-shop.example.com"},
		{Project: "blog", Service: "api", Host: "api-blog.example.com"},
	}}
	refs := internetRefs(pub, "shop", rec)
	if want := []serviceURL{{"api", "https://api-shop.example.com"}}; !reflect.DeepEqual(refs, want) {
		t.Fatalf("internetRefs = %v", refs)
	}
	if back := toLocal(pub, "shop", refs); !reflect.DeepEqual(back, env) {
		t.Fatalf("toLocal = %v, want %v", back, env)
	}
}

func TestMountedBackendURLs(t *testing.T) {
	t.Setenv("BERTH_DOMAIN", "")
	env := map[string]string{
		"VITE_API_URL":  "http://api.shop.localhost/v1",
		"VITE_AUTH_URL": "http://auth.shop.localhost",
	}
	pub := toInternet(env, "shop", map[string]string{
		"api":  "https://shop.example.com/_berth/api",
		"auth": "https://auth-shop.example.com",
	})
	if pub["VITE_API_URL"] != "https://shop.example.com/_berth/api/v1" || pub["VITE_AUTH_URL"] != "https://auth-shop.example.com" {
		t.Fatalf("toInternet = %v", pub)
	}
	rec := publicRecord{Services: []publicService{
		{Project: "shop", Service: "web", Host: "shop.example.com", Mounts: []publicMount{{"api", "/_berth/api"}}},
		{Project: "shop", Service: "auth", Host: "auth-shop.example.com"},
	}}
	// The mount counts as api, not as web (whose host it is under).
	refs := internetRefs(pub, "shop", rec)
	want := []serviceURL{{"api", "https://shop.example.com/_berth/api"}, {"auth", "https://auth-shop.example.com"}}
	if !reflect.DeepEqual(refs, want) {
		t.Fatalf("internetRefs = %v", refs)
	}
	if back := toLocal(pub, "shop", refs); !reflect.DeepEqual(back, env) {
		t.Fatalf("toLocal = %v, want %v", back, env)
	}
}

func TestDynamicConfigMounts(t *testing.T) {
	got := dynamicConfig([]publicService{
		{Project: "shop", Service: "web", Host: "shop.example.com", Mounts: []publicMount{{"api", "/_berth/api"}}},
	})
	want := "# Written by berth: routes for services published through Cloudflare.\n" +
		"http:\n  routers:\n" +
		"    public-shop--web:\n      rule: \"Host(`shop.example.com`)\"\n      entryPoints: [web]\n      service: \"shop--web@docker\"\n" +
		"    public-shop--web--api:\n      rule: \"Host(`shop.example.com`) && PathPrefix(`/_berth/api`)\"\n      entryPoints: [web]\n" +
		"      middlewares: [\"public-shop--web--api\"]\n      service: \"shop--api@docker\"\n" +
		"  middlewares:\n    public-shop--web--api:\n      stripPrefix:\n        prefixes: [\"/_berth/api\"]\n"
	if got != want {
		t.Fatalf("dynamicConfig =\n%s\nwant\n%s", got, want)
	}
}

func TestPublicRecordRoundTrip(t *testing.T) {
	t.Setenv("BERTH_STATE_DIR", t.TempDir())
	r, err := loadPublic()
	if err != nil || len(r.Services) != 0 {
		t.Fatalf("empty load = %+v, %v", r, err)
	}
	r.TunnelID = "t1"
	r.Services = []publicService{
		{Project: "b", Service: "web", Host: "b.example.com", Access: "public"},
		{Project: "a", Service: "web", Host: "a.example.com", Access: "admin"},
	}
	if err := savePublic(r); err != nil {
		t.Fatal(err)
	}
	got, err := loadPublic()
	if err != nil || got.TunnelID != "t1" || len(got.Services) != 2 || got.Services[0].Host != "a.example.com" {
		t.Fatalf("load = %+v, %v", got, err)
	}
	if _, ok := got.find("b", "web"); !ok {
		t.Fatal("find b/web")
	}
	if s, ok := got.byHost("a.example.com"); !ok || s.Project != "a" {
		t.Fatal("byHost")
	}
	got.remove("a", "web")
	if len(got.Services) != 1 || got.Services[0].Project != "b" {
		t.Fatalf("remove = %+v", got.Services)
	}
	if m := publishedByService(); m["a/web"].Access != "admin" {
		t.Fatalf("publishedByService = %+v", m)
	}
	got.Services[0].Mounts = []publicMount{{"api", "/_berth/api"}}
	if err := savePublic(got); err != nil {
		t.Fatal(err)
	}
	if m := publishedByService(); m["b/api"].URL != "https://b.example.com/_berth/api" || m["b/api"].Access != "public, via web" {
		t.Fatalf("publishedByService mount = %+v", m["b/api"])
	}
}

func TestCheckAccessChoice(t *testing.T) {
	for _, tc := range []struct {
		access string
		emails []string
		ok     bool
	}{
		{"", nil, false},
		{"admin user only", nil, true},
		{"public", nil, true},
		{"", []string{"a@example.com"}, true},
		{"admin", []string{"a@example.com"}, false},
		{"", []string{"not-an-email"}, false},
	} {
		if err := checkAccessChoice(tc.access, tc.emails); (err == nil) != tc.ok {
			t.Errorf("checkAccessChoice(%q, %v) = %v", tc.access, tc.emails, err)
		}
	}
}

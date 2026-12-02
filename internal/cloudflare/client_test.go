package cloudflare

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &Client{BaseURL: srv.URL, Token: "tok", HTTP: srv.Client()}
}

func TestErrorsAndAuth(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("auth header %q", r.Header.Get("Authorization"))
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"success":false,"errors":[{"code":10000,"message":"Authentication error"}],"result":null}`)
	})
	_, err := c.Zones(context.Background(), "acct")
	if err == nil || !strings.Contains(err.Error(), "403 Authentication error (code 10000)") || !strings.Contains(err.Error(), "permissions") {
		t.Fatalf("err = %v", err)
	}
	if NotFound(err) {
		t.Fatal("403 is not NotFound")
	}
}

func TestDeleteMissingIsNotAnError(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"success":false,"errors":[{"code":81044,"message":"Record does not exist."}]}`)
	})
	if err := c.DeleteDNSRecord(context.Background(), "z", "r"); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteAccessApp(context.Background(), "a", "x"); err != nil {
		t.Fatal(err)
	}
}

func TestTunnelConfigKeepsUnknownFields(t *testing.T) {
	var put map[string]any
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_, _ = io.WriteString(w, `{"success":true,"result":{"tunnel_id":"t","version":3,"config":{
				"ingress":[{"hostname":"a.example.com","service":"http://x:80","originRequest":{"noTLSVerify":true}},{"service":"http_status:404"}],
				"warp-routing":{"enabled":false},"originRequest":{"connectTimeout":10}}}}`)
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &put)
			_, _ = io.WriteString(w, `{"success":true,"result":{}}`)
		}
	})
	ctx := context.Background()
	cfg, err := c.GetTunnelConfig(ctx, "acct", "t")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Ingress) != 2 || string(cfg.Ingress[0].OriginRequest) != `{"noTLSVerify":true}` {
		t.Fatalf("ingress = %+v", cfg.Ingress)
	}
	if err := c.PutTunnelConfig(ctx, "acct", "t", cfg); err != nil {
		t.Fatal(err)
	}
	conf := put["config"].(map[string]any)
	if conf["warp-routing"] == nil || conf["originRequest"] == nil {
		t.Fatalf("unknown fields dropped: %v", conf)
	}
	ing := conf["ingress"].([]any)
	if len(ing) != 2 || ing[0].(map[string]any)["originRequest"] == nil {
		t.Fatalf("ingress sent = %v", ing)
	}
}

func TestAccountID(t *testing.T) {
	t.Setenv(AccountEnv, "")
	n := 1
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		accts := `{"id":"a1","name":"One"}`
		if n == 2 {
			accts += `,{"id":"a2","name":"Two"}`
		}
		_, _ = io.WriteString(w, `{"success":true,"result":[`+accts+`]}`)
	})
	if id, err := c.AccountID(context.Background()); err != nil || id != "a1" {
		t.Fatalf("one account: %q %v", id, err)
	}
	n = 2
	if _, err := c.AccountID(context.Background()); err == nil || !strings.Contains(err.Error(), "berth token account") {
		t.Fatalf("two accounts: %v", err)
	}
	t.Setenv(AccountEnv, "a2")
	if id, _ := c.AccountID(context.Background()); id != "a2" {
		t.Fatalf("env account: %q", id)
	}
}

func TestAccountIDFromZones(t *testing.T) {
	t.Setenv(AccountEnv, "")
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/accounts":
			_, _ = io.WriteString(w, `{"success":true,"result":[]}`)
		case "/zones":
			_, _ = io.WriteString(w, `{"success":true,"result":[{"id":"z1","name":"example.com","account":{"id":"a9","name":"Mine"}},{"id":"z2","name":"example.org","account":{"id":"a9","name":"Mine"}}]}`)
		}
	})
	if id, err := c.AccountID(context.Background()); err != nil || id != "a9" {
		t.Fatalf("account from zones: %q %v", id, err)
	}
}

func TestTokenFromEnv(t *testing.T) {
	t.Setenv(TokenEnv, " abc \n")
	tok, src, err := Token()
	if err != nil || tok != "abc" || src != "env" {
		t.Fatalf("Token() = %q %q %v", tok, src, err)
	}
}

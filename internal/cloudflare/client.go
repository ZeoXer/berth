// Package cloudflare is the small part of the Cloudflare API berth uses to
// publish local services: a Cloudflare Tunnel, DNS records and Access
// applications and policies.
//
// It talks to the REST API with net/http; berth needs a handful of
// endpoints, not the whole SDK.
package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/zalando/go-keyring"
)

// DefaultBaseURL is the Cloudflare API v4 endpoint.
const DefaultBaseURL = "https://api.cloudflare.com/client/v4"

// Keyring entry that holds the API token (macOS Keychain, Windows Credential
// Manager, Secret Service on Linux).
const (
	keyringService = "berth"
	keyringUser    = "cloudflare-api-token"
)

// TokenEnv overrides the token in the system keyring, e.g. for tests or where
// no keyring is available (WSL).
const TokenEnv = "CLOUDFLARE_API_TOKEN"

// AccountEnv picks the account when the token can see more than one.
const AccountEnv = "CLOUDFLARE_ACCOUNT_ID"

// ErrNoToken means no API token is configured.
var ErrNoToken = errors.New("no Cloudflare API token: run `berth token set` (or set " + TokenEnv + ")")

// Token returns the API token and where it came from ("env" or "keyring").
func Token() (token, source string, err error) {
	if t := strings.TrimSpace(os.Getenv(TokenEnv)); t != "" {
		return t, "env", nil
	}
	t, err := keyring.Get(keyringService, keyringUser)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", "", ErrNoToken
	}
	if err != nil {
		return "", "", fmt.Errorf("read the Cloudflare API token from the system keyring: %w", err)
	}
	return strings.TrimSpace(t), "keyring", nil
}

// SaveToken stores the API token in the system keyring.
func SaveToken(token string) error {
	return keyring.Set(keyringService, keyringUser, strings.TrimSpace(token))
}

// DeleteToken removes the API token from the system keyring.
func DeleteToken() error {
	err := keyring.Delete(keyringService, keyringUser)
	if errors.Is(err, keyring.ErrNotFound) {
		return nil
	}
	return err
}

// Client calls the Cloudflare API with one token.
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
	// Account is the account to use when CLOUDFLARE_ACCOUNT_ID is not set
	// (berth keeps the one chosen with `berth token account`).
	Account string
}

// New returns a client for the configured token.
func New() (*Client, error) {
	t, _, err := Token()
	if err != nil {
		return nil, err
	}
	return &Client{BaseURL: DefaultBaseURL, Token: t, HTTP: &http.Client{Timeout: 30 * time.Second}}, nil
}

// APIError is an error response from the API.
type APIError struct {
	Method, Path string
	Status       int
	Messages     []string
}

func (e *APIError) Error() string {
	msg := strings.Join(e.Messages, "; ")
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	hint := ""
	if e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden {
		hint = " (check that the API token has the permissions berth needs; see README)"
	}
	return fmt.Sprintf("cloudflare %s %s: %d %s%s", e.Method, e.Path, e.Status, msg, hint)
}

// NotFound reports whether err is a 404 from the API.
func NotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}

type envelope struct {
	Success  bool              `json:"success"`
	Errors   []json.RawMessage `json:"errors"`
	Result   json.RawMessage   `json:"result"`
	Messages []json.RawMessage `json:"messages"`
}

// do sends a request and decodes the envelope's result into out (if not nil).
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	u := strings.TrimRight(c.BaseURL, "/") + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("cloudflare %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	var env envelope
	_ = json.Unmarshal(raw, &env)
	if resp.StatusCode >= 300 || (len(raw) > 0 && !env.Success && env.Result == nil) {
		return &APIError{Method: method, Path: path, Status: resp.StatusCode, Messages: messages(env.Errors)}
	}
	if out != nil && len(env.Result) > 0 && string(env.Result) != "null" {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return fmt.Errorf("cloudflare %s %s: decode result: %w", method, path, err)
		}
	}
	return nil
}

func messages(errs []json.RawMessage) []string {
	var out []string
	for _, e := range errs {
		var m struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(e, &m) == nil && m.Message != "" {
			out = append(out, fmt.Sprintf("%s (code %d)", m.Message, m.Code))
		}
	}
	return out
}

// ---------------------------------------------------------------- accounts and zones

// Account is a Cloudflare account.
type Account struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// AccountID returns CLOUDFLARE_ACCOUNT_ID, or the only account the token can see.
func (c *Client) AccountID(ctx context.Context) (string, error) {
	if id := strings.TrimSpace(os.Getenv(AccountEnv)); id != "" {
		return id, nil
	}
	if c.Account != "" {
		return c.Account, nil
	}
	accts, err := c.Accounts(ctx)
	if err != nil {
		return "", err
	}
	switch len(accts) {
	case 0:
		return "", fmt.Errorf("the Cloudflare API token cannot see any account or zone; give it Zone Read on your domain (or set %s)", AccountEnv)
	case 1:
		return accts[0].ID, nil
	}
	names := make([]string, len(accts))
	for i, a := range accts {
		names[i] = a.Name + " (" + a.ID + ")"
	}
	return "", fmt.Errorf("the API token can see several accounts; pick one with `berth token account <id>`: %s", strings.Join(names, ", "))
}

// Accounts lists the accounts the token can see: through /accounts, or else
// through the zones it can read.
func (c *Client) Accounts(ctx context.Context) ([]Account, error) {
	var accts []Account
	if err := c.do(ctx, http.MethodGet, "/accounts", nil, nil, &accts); err != nil {
		return nil, err
	}
	if len(accts) > 0 {
		return accts, nil
	}
	// Listing accounts needs an account-level read permission that berth's
	// token does not otherwise need; the zones it can read name their
	// account too.
	var zones []Zone
	if err := c.do(ctx, http.MethodGet, "/zones", url.Values{"per_page": {"50"}}, nil, &zones); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, z := range zones {
		if z.Account.ID != "" && !seen[z.Account.ID] {
			seen[z.Account.ID] = true
			accts = append(accts, z.Account)
		}
	}
	return accts, nil
}

// Zone is a DNS zone (a domain on Cloudflare).
type Zone struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	Account Account `json:"account"`
}

// Zones lists the zones of an account.
func (c *Client) Zones(ctx context.Context, account string) ([]Zone, error) {
	var zones []Zone
	q := url.Values{"account.id": {account}, "per_page": {"50"}}
	err := c.do(ctx, http.MethodGet, "/zones", q, nil, &zones)
	return zones, err
}

// ---------------------------------------------------------------- tunnels

// Tunnel is a Cloudflare Tunnel.
type Tunnel struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"` // inactive, degraded, healthy, down
}

// FindTunnel returns the (not deleted) tunnel with this name, or ok=false.
func (c *Client) FindTunnel(ctx context.Context, account, name string) (Tunnel, bool, error) {
	var ts []Tunnel
	q := url.Values{"name": {name}, "is_deleted": {"false"}}
	if err := c.do(ctx, http.MethodGet, "/accounts/"+account+"/cfd_tunnel", q, nil, &ts); err != nil {
		return Tunnel{}, false, err
	}
	for _, t := range ts {
		if t.Name == name {
			return t, true, nil
		}
	}
	return Tunnel{}, false, nil
}

// GetTunnel returns a tunnel by id.
func (c *Client) GetTunnel(ctx context.Context, account, id string) (Tunnel, error) {
	var t Tunnel
	err := c.do(ctx, http.MethodGet, "/accounts/"+account+"/cfd_tunnel/"+id, nil, nil, &t)
	return t, err
}

// CreateTunnel creates a remotely managed tunnel (its routes live on Cloudflare).
func (c *Client) CreateTunnel(ctx context.Context, account, name string) (Tunnel, error) {
	var t Tunnel
	body := map[string]any{"name": name, "config_src": "cloudflare"}
	err := c.do(ctx, http.MethodPost, "/accounts/"+account+"/cfd_tunnel", nil, body, &t)
	return t, err
}

// TunnelToken returns the token cloudflared runs the tunnel with.
func (c *Client) TunnelToken(ctx context.Context, account, id string) (string, error) {
	var tok string
	err := c.do(ctx, http.MethodGet, "/accounts/"+account+"/cfd_tunnel/"+id+"/token", nil, nil, &tok)
	return tok, err
}

// IngressRule is one route of a tunnel. A rule without hostname is the
// catch-all and must come last. OriginRequest is kept as is.
type IngressRule struct {
	Hostname      string          `json:"hostname,omitempty"`
	Path          string          `json:"path,omitempty"`
	Service       string          `json:"service"`
	OriginRequest json.RawMessage `json:"originRequest,omitempty"`
}

// TunnelConfig is a tunnel's remote configuration. Fields berth does not use
// (warp-routing, originRequest defaults) are kept in Extra and written back.
type TunnelConfig struct {
	Ingress []IngressRule
	Extra   map[string]json.RawMessage
}

// GetTunnelConfig returns a tunnel's routes.
func (c *Client) GetTunnelConfig(ctx context.Context, account, id string) (TunnelConfig, error) {
	var res struct {
		Config map[string]json.RawMessage `json:"config"`
	}
	if err := c.do(ctx, http.MethodGet, "/accounts/"+account+"/cfd_tunnel/"+id+"/configurations", nil, nil, &res); err != nil {
		return TunnelConfig{}, err
	}
	cfg := TunnelConfig{Extra: map[string]json.RawMessage{}}
	for k, v := range res.Config {
		if k == "ingress" {
			if err := json.Unmarshal(v, &cfg.Ingress); err != nil {
				return cfg, fmt.Errorf("decode tunnel ingress: %w", err)
			}
			continue
		}
		cfg.Extra[k] = v
	}
	return cfg, nil
}

// PutTunnelConfig replaces a tunnel's configuration.
func (c *Client) PutTunnelConfig(ctx context.Context, account, id string, cfg TunnelConfig) error {
	m := map[string]any{}
	for k, v := range cfg.Extra {
		m[k] = v
	}
	m["ingress"] = cfg.Ingress
	return c.do(ctx, http.MethodPut, "/accounts/"+account+"/cfd_tunnel/"+id+"/configurations", nil, map[string]any{"config": m}, nil)
}

// ---------------------------------------------------------------- DNS

// DNSRecord is one DNS record.
type DNSRecord struct {
	ID      string `json:"id,omitempty"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Proxied bool   `json:"proxied"`
	TTL     int    `json:"ttl,omitempty"`
	Comment string `json:"comment,omitempty"`
}

// FindDNSRecords returns the records with exactly this name.
func (c *Client) FindDNSRecords(ctx context.Context, zone, name string) ([]DNSRecord, error) {
	var recs []DNSRecord
	err := c.do(ctx, http.MethodGet, "/zones/"+zone+"/dns_records", url.Values{"name": {name}}, nil, &recs)
	return recs, err
}

// CreateDNSRecord creates a record.
func (c *Client) CreateDNSRecord(ctx context.Context, zone string, r DNSRecord) (DNSRecord, error) {
	var out DNSRecord
	if r.TTL == 0 {
		r.TTL = 1 // automatic
	}
	err := c.do(ctx, http.MethodPost, "/zones/"+zone+"/dns_records", nil, r, &out)
	return out, err
}

// DeleteDNSRecord deletes a record; a missing record is not an error.
func (c *Client) DeleteDNSRecord(ctx context.Context, zone, id string) error {
	err := c.do(ctx, http.MethodDelete, "/zones/"+zone+"/dns_records/"+id, nil, nil, nil)
	if NotFound(err) {
		return nil
	}
	return err
}

// ---------------------------------------------------------------- Access

// AccessPolicy is a reusable Access policy.
type AccessPolicy struct {
	ID       string           `json:"id,omitempty"`
	Name     string           `json:"name"`
	Decision string           `json:"decision"`
	Include  []map[string]any `json:"include"`
}

// AccessPolicies lists the account's reusable policies.
func (c *Client) AccessPolicies(ctx context.Context, account string) ([]AccessPolicy, error) {
	var ps []AccessPolicy
	err := c.do(ctx, http.MethodGet, "/accounts/"+account+"/access/policies", url.Values{"per_page": {"100"}}, nil, &ps)
	return ps, err
}

// CreateEmailPolicy creates a reusable policy that allows these emails.
func (c *Client) CreateEmailPolicy(ctx context.Context, account, name string, emails []string) (AccessPolicy, error) {
	p := AccessPolicy{Name: name, Decision: "allow"}
	for _, e := range emails {
		p.Include = append(p.Include, map[string]any{"email": map[string]string{"email": e}})
	}
	var out AccessPolicy
	err := c.do(ctx, http.MethodPost, "/accounts/"+account+"/access/policies", nil, p, &out)
	return out, err
}

// DeleteAccessPolicy deletes a reusable policy; a missing one is not an error.
func (c *Client) DeleteAccessPolicy(ctx context.Context, account, id string) error {
	err := c.do(ctx, http.MethodDelete, "/accounts/"+account+"/access/policies/"+id, nil, nil, nil)
	if NotFound(err) {
		return nil
	}
	return err
}

// AccessApp is a self-hosted Access application.
type AccessApp struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Domain string `json:"domain"`
	AUD    string `json:"aud"`
}

// FindAccessApp returns the application protecting exactly this domain.
func (c *Client) FindAccessApp(ctx context.Context, account, domain string) (AccessApp, bool, error) {
	var apps []AccessApp
	q := url.Values{"domain": {domain}, "per_page": {"100"}}
	if err := c.do(ctx, http.MethodGet, "/accounts/"+account+"/access/apps", q, nil, &apps); err != nil {
		return AccessApp{}, false, err
	}
	for _, a := range apps {
		if strings.EqualFold(a.Domain, domain) {
			return a, true, nil
		}
	}
	return AccessApp{}, false, nil
}

// CreateAccessApp creates a self-hosted application for domain that uses the
// given reusable policies.
func (c *Client) CreateAccessApp(ctx context.Context, account, name, domain, session string, policyIDs []string) (AccessApp, error) {
	pols := make([]map[string]any, len(policyIDs))
	for i, id := range policyIDs {
		pols[i] = map[string]any{"id": id, "precedence": i + 1}
	}
	body := map[string]any{
		"name": name, "type": "self_hosted", "domain": domain,
		"session_duration": session, "app_launcher_visible": false,
		"policies": pols,
	}
	var out AccessApp
	err := c.do(ctx, http.MethodPost, "/accounts/"+account+"/access/apps", nil, body, &out)
	return out, err
}

// DeleteAccessApp deletes an application; a missing one is not an error.
func (c *Client) DeleteAccessApp(ctx context.Context, account, id string) error {
	err := c.do(ctx, http.MethodDelete, "/accounts/"+account+"/access/apps/"+id, nil, nil, nil)
	if NotFound(err) {
		return nil
	}
	return err
}

// TeamDomain returns the Zero Trust team domain, e.g. myteam.cloudflareaccess.com.
func (c *Client) TeamDomain(ctx context.Context, account string) (string, error) {
	var org struct {
		AuthDomain string `json:"auth_domain"`
	}
	err := c.do(ctx, http.MethodGet, "/accounts/"+account+"/access/organizations", nil, nil, &org)
	return org.AuthDomain, err
}

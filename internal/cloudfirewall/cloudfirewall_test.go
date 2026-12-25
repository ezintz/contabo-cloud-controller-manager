package cloudfirewall_test

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/cloudfirewall"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fakeapi"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fakeapi/fakeapitest"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/firewall"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/power"
)

func write(t *testing.T, dir, user, password string) {
	t.Helper()
	for name, value := range map[string]string{
		power.FileClientID: fakeapi.ClientID, power.FileClientSecret: fakeapi.ClientSecret, power.FileAPIUser: user, power.FileAPIPassword: password,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// start has server 1 on a firewall of somebody else.
func start(t *testing.T) (*fakeapi.Server, *cloudfirewall.FromFiles, *time.Time) {
	now := time.Now()
	fake, url := fakeapitest.Serve(t, func() time.Time { return now })
	fake.AddInstance(1, "192.0.2.1")
	fake.AddFirewall("by-hand", "by hand", []contabo.FirewallRuleRequest{fakeapi.Rule("tcp", []string{"6443"}, "198.51.100.1/32")}, 1)
	dir := t.TempDir()
	write(t, dir, fakeapi.FirewallUser, fakeapi.FirewallPassword)
	return fake, &cloudfirewall.FromFiles{Dir: dir, Timeout: 2 * time.Second, Options: contabo.Options{
		BaseURL: url, TokenURL: url + fakeapi.TokenPath, MaxAttempts: 2, Wait: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	}}, &now
}

var rules = []firewall.Rule{
	{Protocol: "tcp", Ports: []string{"443", "8443"}, Senders: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("::/0")}},
	{Protocol: "udp", Ports: []string{"443"}, Senders: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}},
}

func TestWholeLife(t *testing.T) {
	_, backend, now := start(t)
	ctx := t.Context()
	find := func() firewall.Firewall {
		t.Helper()
		all, err := backend.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range all {
			if f.Name == "ingress" {
				return f
			}
		}
		t.Fatalf("not there: %+v", all)
		return firewall.Firewall{}
	}
	if err := backend.Create(ctx, "ingress", firewall.Description("prod"), nil); err != nil {
		t.Fatal(err)
	}
	f := find()
	if !f.Active || f.Description != firewall.Description("prod") || len(f.Servers) != 0 || len(f.Rules) != 1 || f.Rules[0].Accept {
		t.Fatalf("got %+v", f)
	}
	if err := errors.Join(backend.WriteRules(ctx, f.ID, rules), backend.Assign(ctx, f.ID, 1)); err != nil {
		t.Fatal(err)
	}
	f = find()
	if len(f.Rules) != 3 || len(f.Servers) != 1 || f.Servers[0].Status != "processing" || f.Servers[0].Addresses[0].String() != "192.0.2.1" {
		t.Fatalf("got %+v", f)
	}
	*now = now.Add(4 * time.Second)
	if f = find(); f.Servers[0].Status != "ok" {
		t.Errorf("the server is %s", f.Servers[0].Status)
	}
	if err := backend.Assign(ctx, f.ID, 1); err == nil {
		t.Error("a second assignment is no error")
	}
	if err := backend.WriteRules(ctx, "nobody", rules); err == nil {
		t.Error("rules of a firewall that is not there are no error")
	}
}

// Every answer that is not complete is an error and never a shorter list.
func TestListInDoubt(t *testing.T) {
	first := func(f *fakeapi.Server) string { return f.Firewalls()[0].FirewallId }
	for name, upset := range map[string]func(*fakeapi.Server){
		"error":      func(f *fakeapi.Server) { f.Break("retrieveFirewallList", fakeapi.Fault{Status: 500}) },
		"too many":   func(f *fakeapi.Server) { f.Break("retrieveFirewallList", fakeapi.Fault{Status: 429}) },
		"slow":       func(f *fakeapi.Server) { f.Break("retrieveFirewallList", fakeapi.Fault{Delay: time.Hour}) },
		"slow login": func(f *fakeapi.Server) { f.Break("loginFirewall", fakeapi.Fault{Delay: time.Hour}) },
	} {
		t.Run(name, func(t *testing.T) {
			fake, backend, _ := start(t)
			upset(fake)
			began := time.Now()
			all, err := backend.List(t.Context())
			var login *cloudfirewall.LoginError
			if err == nil || all != nil || errors.As(err, &login) {
				t.Errorf("got %v, %v", all, err)
			}
			if took := time.Since(began); took > 20*time.Second {
				t.Errorf("it took %s", took)
			}
		})
	}
	// The stand-in reports answers that do not fit the description, so these come
	// from a server that knows nothing of it.
	fake, _, _ := start(t)
	id := first(fake)
	whole := `{"firewallId":"` + id + `","name":"x","description":"","status":"active","rules":{"inbound":[]},"instanceStatus":[],"instances":[]}`
	page := func(items string, total string) string {
		return `{"data":[` + items + `],"_pagination":{"size":100,"totalElements":` + total + `,"totalPages":1,"page":1},"_links":{}}`
	}
	for name, body := range map[string]string{
		"a web page":         "<html></html>",
		"null":               "null",
		"an empty object":    "{}",
		"half an answer":     page(whole, "1")[:60],
		"one is missing":     page(whole, "2"),
		"one is there twice": page(whole+","+whole, "2"),
		"no rules":           page(strings.Replace(whole, `"rules":{"inbound":[]},`, "", 1), "1"),
		"no servers":         page(strings.Replace(whole, `"instanceStatus":[],`, "", 1), "1"),
		"no id":              page(strings.Replace(whole, id, "", 1), "1"),
		"unknown status":     page(strings.Replace(whole, "active", "Active", 1), "1"),
		"unknown action":     page(strings.Replace(whole, `"inbound":[]`, `"inbound":[{"protocol":"tcp","destPorts":["1"],"srcCidr":{},"action":"allow","status":"active"}]`, 1), "1"),
	} {
		t.Run(name, func(t *testing.T) {
			if all, err := scripted(t, body).List(t.Context()); err == nil {
				t.Errorf("got %+v", all)
			}
		})
	}
	if all, err := scripted(t, page(whole, "1")).List(t.Context()); err != nil || len(all) != 1 {
		t.Errorf("the answer all of these are made from: %v, %v", all, err)
	}
}

type answers func(*http.Request) string

func (a answers) RoundTrip(r *http.Request) (*http.Response, error) {
	recorder := &http.Response{StatusCode: 200, Status: "200 OK", Header: http.Header{"Content-Type": {"application/json"}}, Request: r}
	recorder.Body = http.NoBody
	if body := a(r); body != "" {
		recorder.Body = readCloser{strings.NewReader(body)}
	}
	return recorder, nil
}

type readCloser struct{ *strings.Reader }

func (readCloser) Close() error { return nil }

func scripted(t *testing.T, body string) *cloudfirewall.FromFiles {
	dir := t.TempDir()
	write(t, dir, fakeapi.FirewallUser, fakeapi.FirewallPassword)
	return &cloudfirewall.FromFiles{Dir: dir, Timeout: 2 * time.Second, Options: contabo.Options{
		BaseURL: "http://contabo.invalid", TokenURL: "http://contabo.invalid/token",
		HTTPClient: &http.Client{Transport: answers(func(r *http.Request) string {
			if r.URL.Path == "/token" {
				return `{"access_token":"t","expires_in":300}`
			}
			return body
		})},
	}}
}

func TestLogin(t *testing.T) {
	var login *cloudfirewall.LoginError
	_, backend, _ := start(t)
	good := backend.Dir
	backend.Dir = filepath.Join(good, "nothing")
	if _, err := backend.List(t.Context()); !errors.As(err, &login) || !login.Missing {
		t.Errorf("no login: %v", err)
	}
	// The login that stops servers has no right to the firewalls.
	backend.Dir = t.TempDir()
	write(t, backend.Dir, fakeapi.APIUser, fakeapi.APIPassword)
	if _, err := backend.List(t.Context()); !errors.As(err, &login) || login.Missing {
		t.Errorf("a login without the right: %v", err)
	}
	write(t, backend.Dir, fakeapi.FirewallUser, "wrong-secret")
	if _, err := backend.List(t.Context()); !errors.As(err, &login) || login.Missing || strings.Contains(err.Error(), "wrong-secret") {
		t.Errorf("a wrong password: %v", err)
	}
	// Corrected files are used without a restart.
	write(t, backend.Dir, fakeapi.FirewallUser, fakeapi.FirewallPassword)
	if _, err := backend.List(t.Context()); err != nil {
		t.Error(err)
	}
}

func TestListOverSeveralPages(t *testing.T) {
	fake, backend, _ := start(t)
	for range 204 {
		fake.AddFirewall("other", "", nil)
	}
	all, err := backend.List(t.Context())
	if err != nil || len(all) != 205 || fake.Calls("retrieveFirewallList") != 3 {
		t.Errorf("%d firewalls in %d calls, %v", len(all), fake.Calls("retrieveFirewallList"), err)
	}
}

func TestCallsAreLimited(t *testing.T) {
	limit := cloudfirewall.NewLimit()
	now, passed := time.Now(), 0
	for i := range 600 { // ten minutes, ten tries a second would be the same
		if limit.AllowN(now.Add(time.Duration(i)*time.Second), 1) {
			passed++
		}
	}
	if passed < 300 || passed > 325 {
		t.Errorf("%d calls in ten minutes", passed)
	}
}

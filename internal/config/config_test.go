package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/config"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
)

const three = `
nodes:
  - {name: a, instanceId: 101, address: 192.0.2.1}
  - {name: b, instanceId: 102, address: 192.0.2.2}
  - {name: c, instanceId: 103, address: "2001:db8::3"}
`

func TestDefaults(t *testing.T) {
	c, err := config.Parse([]byte(three))
	if err != nil {
		t.Fatal(err)
	}
	if c.Fence.Enforce {
		t.Error("it acts although dryRun was not set to false")
	}
	if c.Contabo.APIURL != contabo.DefaultBaseURL || c.Contabo.LoginURL != contabo.DefaultTokenURL || c.Contabo.CallTimeout != 15*time.Second || c.Contabo.CheckEvery != time.Hour {
		t.Errorf("Contabo: %+v", c.Contabo)
	}
	if len(c.Warnings) != 0 || len(c.Fence.Servers) != 3 || c.Fence.Servers["b"].InstanceID != 102 {
		t.Errorf("got %+v", c)
	}
}

func TestEveryValueIsRead(t *testing.T) {
	c, err := config.Parse([]byte(three + `
dryRun: false
timing: {delay: 11m, confirmGap: 12s, repeatStop: 13s, stopAlert: 14m, returnReady: 15m, taintAlert: 16h, cooldown: 17h, resumeDelay: 21m, giveUpLeadingAfter: 18}
contabo: {apiURL: "https://api.example", loginURL: "https://login.example/token", callTimeout: 19s, checkEvery: 20h}
`))
	if err != nil {
		t.Fatal(err)
	}
	w := c.Fence.Timing
	if !c.Fence.Enforce || w.Delay != 11*time.Minute || w.ConfirmGap != 12*time.Second || w.RepeatStop != 13*time.Second ||
		w.StopAlert != 14*time.Minute || w.ReturnReady != 15*time.Minute || w.TaintAlert != 16*time.Hour ||
		w.Cooldown != 17*time.Hour || w.ResumeDelay != 21*time.Minute || w.GiveUpLeading != 18 {
		t.Errorf("timing: %+v", w)
	}
	if c.Contabo != (config.Contabo{APIURL: "https://api.example", LoginURL: "https://login.example/token", CallTimeout: 19 * time.Second, CheckEvery: 20 * time.Hour}) {
		t.Errorf("Contabo: %+v", c.Contabo)
	}
}

func TestRefusals(t *testing.T) {
	for name, test := range map[string]struct{ text, want string }{
		"empty file":        {"", "nodes is empty"},
		"empty list":        {"nodes: []", "nodes is empty"},
		"node twice":        {three + "  - {name: a, instanceId: 104, address: 192.0.2.4}", "node a is listed twice"},
		"server twice":      {three + "  - {name: d, instanceId: 101, address: 192.0.2.4}", "nodes a and d have the same server id 101"},
		"address twice":     {three + "  - {name: d, instanceId: 104, address: 192.0.2.1}", "nodes a and d have the same address 192.0.2.1"},
		"address mapped":    {three + "  - {name: d, instanceId: 104, address: \"::ffff:192.0.2.1\"}", "same address"},
		"no name":           {"nodes: [{instanceId: 1, address: 192.0.2.1}]", "entry 1 of nodes has no name"},
		"no server id":      {"nodes: [{name: a, address: 192.0.2.1}]", "0 is not a server id"},
		"no address":        {"nodes: [{name: a, instanceId: 1}]", `"" is not an IP address`},
		"id as a fraction":  {"nodes: [{name: a, instanceId: 1.5, address: 192.0.2.1}]", `"1.5" is not a server id`},
		"id as a power":     {"nodes: [{name: a, instanceId: 2.02345678e+08, address: 192.0.2.1}]", "is not a server id"},
		"misspelt key":      {three + "dryrun: false", "dryrun not found"},
		"number for a time": {three + "timing: {delay: 600}", "has no unit"},
		"zero cooldown":     {three + "timing: {cooldown: 0s}", "must be longer than nothing"},
		"negative time":     {three + "timing: {cooldown: -1h}", "must be longer than nothing"},
		"hasty":             {three + "timing: {delay: 10s}", "only restart"},
		"gap too long":      {three + "timing: {confirmGap: 5m}", "must be shorter"},
		"hasty checks":      {three + "contabo: {checkEvery: 10s}", "at least 1m"},
		"never gives up":    {three + "timing: {giveUpLeadingAfter: 0}", "at least 1"},
		"no address of API": {three + "contabo: {apiURL: api.contabo.com}", "contabo.apiURL is not"},
		"login in address":  {three + `contabo: {loginURL: "https://me:geheim@example.com"}`, "has a login in it"},
		"two documents":     {three + "\n---\ndryRun: false", "more than one"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse([]byte(test.text))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("got %v, want %q", err, test.want)
			}
			if strings.Contains(err.Error(), "geheim") {
				t.Error("the refusal repeats a password")
			}
		})
	}
}

func TestFirewall(t *testing.T) {
	read := func(text string) config.Config {
		t.Helper()
		c, err := config.Parse([]byte(three + text))
		if err != nil {
			t.Fatal(err)
		}
		if c.FirewallError != nil {
			t.Fatalf("%s: %v", text, c.FirewallError)
		}
		return c
	}
	for _, empty := range []string{"firewall:", "firewall: {}", "firewall: {enabled: false}", "firewall: {enabled: ~, dryRun: false}"} {
		if c := read(empty); c.Firewall != nil {
			t.Errorf("%q switches it on", empty)
		}
	}
	if c := read("firewall: {enabled: true, clusterName: prod, dryRun: }"); c.Firewall.Enforce {
		t.Error("an empty dryRun lets it act")
	}
	if c := read(""); c.Firewall != nil {
		t.Error("it is on without a word about it")
	}
	if c := read("firewall: {clusterName: prod, dryRun: false, allow: [{protocol: tcp, ports: 443}]}"); c.Firewall != nil {
		t.Error("it is on without enabled: true")
	}
	c := read("dryRun: false\nfirewall: {enabled: true, clusterName: prod}")
	if f := c.Firewall; f.Enforce || len(f.Allow) != 0 || f.Name != "contabo-ccm-prod" || f.CloseDelay != 5*time.Minute || f.CompareEvery != 5*time.Minute || len(f.Servers) != 3 {
		t.Errorf("defaults: %+v", f)
	}
	if !strings.Contains(strings.Join(c.Warnings, "\n"), "no port is opened") {
		t.Errorf("warnings: %v", c.Warnings)
	}
	c = read(`firewall: {enabled: true, clusterName: prod, name: ingress, dryRun: false, closeDelay: 1m, compareEvery: 2m,
  allow: [{protocol: TCP, ports: 443}, {protocol: udp, ports: 30000-30100}, {protocol: tcp, ports: 6000-7000}]}`)
	f := c.Firewall
	if !f.Enforce || c.Fence.Enforce || f.Name != "ingress" || f.Cluster != "prod" || f.CloseDelay != time.Minute || f.CompareEvery != 2*time.Minute ||
		len(f.Allow) != 3 || f.Allow[0].String() != "tcp 443" || f.Allow[1].String() != "udp 30000-30100" {
		t.Errorf("got %+v", f)
	}
	if got := strings.Join(c.Warnings, "\n"); !strings.Contains(got, "tcp 6443, the port of the Kubernetes API") || strings.Contains(got, "50000") {
		t.Errorf("warnings: %s", got)
	}
}

// Whatever is wrong in the firewall section, lost nodes are dealt with as the rest of
// the file says, and no port is touched.
func TestMistakesInTheFirewallSection(t *testing.T) {
	const good = "enabled: true, dryRun: false, clusterName: prod, "
	for name, test := range map[string]struct{ section, want string }{
		"unknown key":           {"{" + good + "allowed: []}", "firewall.allowed (line 8) is unknown"},
		"misspelt dry run":      {"{enabled: true, clusterName: prod, dryrun: true}", "firewall.dryrun"},
		"key twice":             {"{" + good + "dryRun: true}", "firewall.dryRun (line 8) is there twice"},
		"no section":            {"true", "firewall (line 8)"},
		"a list":                {"[" + "enabled]", "firewall (line 8)"},
		"dry run as a text":     {`{enabled: true, clusterName: prod, dryRun: "false"}`, "firewall.dryRun: line 8"},
		"dry run no":            {"{enabled: true, clusterName: prod, dryRun: no}", "firewall.dryRun"},
		"dry run off":           {"{enabled: true, clusterName: prod, dryRun: off}", "firewall.dryRun"},
		"dry run 0":             {"{enabled: true, clusterName: prod, dryRun: 0}", "firewall.dryRun"},
		"dry run a list":        {"{enabled: true, clusterName: prod, dryRun: [false]}", "firewall.dryRun"},
		"enabled yes":           {"{enabled: yes, clusterName: prod, dryRun: false}", "firewall.enabled"},
		"enabled as a text":     {`{enabled: "true", clusterName: prod, dryRun: false}`, "firewall.enabled"},
		"cluster unnamed":       {"{enabled: true, dryRun: false}", "firewall.clusterName is empty"},
		"cluster and mark":      {"{clusterName: 'a]'}", "small letters"},
		"cluster as a map":      {"{enabled: true, dryRun: false, clusterName: {a: b}}", "firewall.clusterName"},
		"long name":             {"{" + good + "name: " + strings.Repeat("x", 256) + "}", "firewall.name"},
		"allow is a port":       {"{" + good + "allow: 443}", "firewall.allow"},
		"allow has a port":      {"{" + good + "allow: [443]}", "firewall.allow[0] (line 8)"},
		"allow has a wrong key": {"{" + good + "allow: [{protocol: tcp, ports: 443}, {protocol: tcp, port: 80}]}", "firewall.allow[1].port (line 8) is unknown"},
		"allow has nothing":     {"{" + good + "allow: [~]}", "firewall.allow[0]"},
		"ports as a list":       {"{" + good + "allow: [{protocol: tcp, ports: [80, 443]}]}", "firewall.allow[0].ports"},
		"port as a word":        {"{" + good + "allow: [{protocol: tcp, ports: https}]}", "firewall.allow[0]"},
		"port too high":         {"{" + good + "allow: [{protocol: tcp, ports: 65536}]}", "firewall.allow[0]"},
		"ports backwards":       {"{" + good + "allow: [{protocol: tcp, ports: 90-80}]}", "neither a port nor a range"},
		"no protocol":           {"{" + good + "allow: [{ports: 80}]}", "neither tcp nor udp"},
		"closes in 300":         {"{" + good + "closeDelay: 300}", "firewall.closeDelay: line 8: \"300\" has no unit"},
		"closes soon":           {"{" + good + "closeDelay: soon}", "firewall.closeDelay"},
		"closes before":         {"{" + good + "closeDelay: -5m}", "firewall.closeDelay"},
		"compares too much":     {"{" + good + "compareEvery: 5s}", "at least 1m"},
		"wrong while it is off": {"{enabled: false, closeDelay: 300}", "firewall.closeDelay"},
	} {
		t.Run(name, func(t *testing.T) {
			c, err := config.Parse([]byte(three + "dryRun: false\ntiming: {delay: 11m}\nfirewall: " + test.section))
			if err != nil {
				t.Fatalf("it refuses to start: %v", err)
			}
			if !c.Fence.Enforce || c.Fence.Timing.Delay != 11*time.Minute || len(c.Fence.Servers) != 3 {
				t.Errorf("lost nodes: %+v", c.Fence)
			}
			if c.Firewall != nil {
				t.Errorf("the firewall part is on: %+v", c.Firewall)
			}
			if c.FirewallError == nil || !strings.Contains(c.FirewallError.Error(), test.want) {
				t.Errorf("got %v, want %q", c.FirewallError, test.want)
			}
		})
	}
	c, err := config.Parse([]byte(three + "firewall: {enabled: 1, closeDelay: 300, alow: []}"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range []string{"firewall.enabled", "firewall.closeDelay", "firewall.alow"} {
		if !strings.Contains(c.FirewallError.Error(), entry) {
			t.Errorf("%s is not named: %v", entry, c.FirewallError)
		}
	}
	if _, err := config.Parse([]byte(three + "dryrun: false\nfirewall: {enabled: 1}")); err == nil {
		t.Error("a mistake elsewhere is let through beside one in the firewall section")
	}
}

func TestWarnings(t *testing.T) {
	c, err := config.Parse([]byte(`
nodes: [{name: a, instanceId: 101, address: 192.0.2.1}, {name: b, instanceId: 102, address: 192.0.2.2}]
contabo: {apiURL: "http://stand-in:8080"}
timing: {resumeDelay: 61m}
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.Warnings, "\n"); !strings.Contains(got, "in the clear") || !strings.Contains(got, "nothing will ever be switched off") || !strings.Contains(got, "timing.resumeDelay is 1h1m0s") {
		t.Errorf("warnings: %s", got)
	}
}

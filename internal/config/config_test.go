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
timing: {delay: 11m, confirmGap: 12s, repeatStop: 13s, stopAlert: 14m, returnReady: 15m, taintAlert: 16h, cooldown: 17h, giveUpLeadingAfter: 18}
contabo: {apiURL: "https://api.example", loginURL: "https://login.example/token", callTimeout: 19s, checkEvery: 20h}
`))
	if err != nil {
		t.Fatal(err)
	}
	w := c.Fence.Timing
	if !c.Fence.Enforce || w.Delay != 11*time.Minute || w.ConfirmGap != 12*time.Second || w.RepeatStop != 13*time.Second ||
		w.StopAlert != 14*time.Minute || w.ReturnReady != 15*time.Minute || w.TaintAlert != 16*time.Hour ||
		w.Cooldown != 17*time.Hour || w.GiveUpLeading != 18 {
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

func TestWarnings(t *testing.T) {
	c, err := config.Parse([]byte(`
nodes: [{name: a, instanceId: 101, address: 192.0.2.1}, {name: b, instanceId: 102, address: 192.0.2.2}]
contabo: {apiURL: "http://stand-in:8080"}
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.Warnings, "\n"); !strings.Contains(got, "in the clear") || !strings.Contains(got, "nothing will ever be switched off") {
		t.Errorf("warnings: %s", got)
	}
}

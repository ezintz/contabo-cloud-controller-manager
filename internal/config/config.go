// Package config reads the controller's configuration file. Whatever could
// switch off the wrong server, or switch one off sooner than meant, is refused
// at the start.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/firewall"
)

const (
	defaultCallTimeout = 15 * time.Second
	// A node that is silent for less is usually only restarting or behind a
	// short network fault.
	shortestDelay = time.Minute
	// No alert is meant to fire during the wait after a cordon or pause.
	longResumeDelay = time.Hour

	// Of the firewall, to keep the calls to Contabo few.
	shortestCompareEvery = time.Minute

	defaultCheckEvery = time.Hour
	// Wrong logins in quick succession could get the API user locked.
	shortestCheckEvery = time.Minute
)

// Config is the file after it was checked.
type Config struct {
	Fence   fence.Config
	Contabo Contabo

	Firewall *firewall.Config // nil while that part is off
	// FirewallError is what is wrong in the firewall section, which switches that
	// part off and nothing else.
	FirewallError error

	// Warnings are for a person: the file can be used, but probably does not do
	// what was meant.
	Warnings []string
}

type Contabo struct {
	APIURL      string
	LoginURL    string
	CallTimeout time.Duration // for one reading or one stop, with all repeated tries
	CheckEvery  time.Duration // between two readings of every server that only show whether the entries are right
}

type file struct {
	DryRun  *bool       `yaml:"dryRun"`
	Nodes   []node      `yaml:"nodes"`
	Timing  timing      `yaml:"timing"`
	Contabo contaboPart `yaml:"contabo"`

	Firewall yaml.Node `yaml:"firewall"`
}

type node struct {
	Name       string   `yaml:"name"`
	InstanceID serverID `yaml:"instanceId"`
	Address    string   `yaml:"address"`
}

// serverID takes digits only. The YAML library would cut 1.5 to 1 and read 0123
// as an octal number, and either is the id of another server.
type serverID int64

func (id *serverID) UnmarshalYAML(value *yaml.Node) error {
	parsed, err := strconv.ParseInt(value.Value, 10, 64)
	if err != nil {
		return fmt.Errorf("line %d: %q is not a server id", value.Line, value.Value)
	}
	*id = serverID(parsed)
	return nil
}

type timing struct {
	Delay         *duration `yaml:"delay"`
	ConfirmGap    *duration `yaml:"confirmGap"`
	RepeatStop    *duration `yaml:"repeatStop"`
	StopAlert     *duration `yaml:"stopAlert"`
	ReturnReady   *duration `yaml:"returnReady"`
	TaintAlert    *duration `yaml:"taintAlert"`
	Cooldown      *duration `yaml:"cooldown"`
	ResumeDelay   *duration `yaml:"resumeDelay"`
	GiveUpLeading *int      `yaml:"giveUpLeadingAfter"`
}

type contaboPart struct {
	APIURL      string    `yaml:"apiURL"`
	LoginURL    string    `yaml:"loginURL"`
	CallTimeout *duration `yaml:"callTimeout"`
	CheckEvery  *duration `yaml:"checkEvery"`
}

// duration takes "10m" and refuses a bare number, which the YAML library would
// read as nanoseconds: "delay: 600" would switch servers off at once.
type duration time.Duration

func (d *duration) UnmarshalYAML(value *yaml.Node) error {
	if _, err := strconv.ParseFloat(value.Value, 64); err == nil {
		return fmt.Errorf("line %d: %q has no unit; write for example 10m or 30s", value.Line, value.Value)
	}
	parsed, err := time.ParseDuration(value.Value)
	if err != nil {
		return fmt.Errorf("line %d: %q is not a time such as 10m or 30s", value.Line, value.Value)
	}
	if parsed <= 0 {
		return fmt.Errorf("line %d: %q must be longer than nothing", value.Line, value.Value)
	}
	*d = duration(parsed)
	return nil
}

func Load(path string) (Config, error) {
	text, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("configuration: %w", err)
	}
	c, err := Parse(text)
	if err != nil {
		return Config{}, fmt.Errorf("configuration %s: %w", path, err)
	}
	return c, nil
}

func Parse(text []byte) (Config, error) {
	var f file
	decoder := yaml.NewDecoder(bytes.NewReader(text))
	// A misspelt key would silently leave its default in place.
	decoder.KnownFields(true)
	if err := decoder.Decode(&f); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return Config{}, errors.New("it has more than one YAML document")
	}

	c := Config{Contabo: Contabo{
		APIURL: f.Contabo.APIURL, LoginURL: f.Contabo.LoginURL, CallTimeout: defaultCallTimeout, CheckEvery: defaultCheckEvery,
	}}
	// Only a clear "false" lets the controller act.
	c.Fence.Enforce = f.DryRun != nil && !*f.DryRun

	if len(f.Nodes) == 0 {
		return Config{}, errors.New("nodes is empty: list every node of the cluster with its Contabo server")
	}
	c.Fence.Servers = map[string]fence.Server{}
	for i, n := range f.Nodes {
		if n.Name == "" {
			return Config{}, fmt.Errorf("entry %d of nodes has no name", i+1)
		}
		if _, twice := c.Fence.Servers[n.Name]; twice {
			return Config{}, fmt.Errorf("node %s is listed twice", n.Name)
		}
		address, err := netip.ParseAddr(n.Address)
		if err != nil {
			return Config{}, fmt.Errorf("node %s: %q is not an IP address", n.Name, n.Address)
		}
		c.Fence.Servers[n.Name] = fence.Server{InstanceID: int64(n.InstanceID), Address: address}
	}

	t := &c.Fence.Timing
	for _, one := range []struct {
		given *duration
		into  *time.Duration
	}{
		{f.Timing.Delay, &t.Delay},
		{f.Timing.ConfirmGap, &t.ConfirmGap},
		{f.Timing.RepeatStop, &t.RepeatStop},
		{f.Timing.StopAlert, &t.StopAlert},
		{f.Timing.ReturnReady, &t.ReturnReady},
		{f.Timing.TaintAlert, &t.TaintAlert},
		{f.Timing.Cooldown, &t.Cooldown},
		{f.Timing.ResumeDelay, &t.ResumeDelay},
		{f.Contabo.CallTimeout, &c.Contabo.CallTimeout},
		{f.Contabo.CheckEvery, &c.Contabo.CheckEvery},
	} {
		if one.given != nil {
			*one.into = time.Duration(*one.given)
		}
	}
	if t.Delay != 0 && t.Delay < shortestDelay {
		return Config{}, fmt.Errorf("timing.delay is %s; less than %s would switch off servers that only restart", t.Delay, shortestDelay)
	}
	if c.Contabo.CheckEvery < shortestCheckEvery {
		return Config{}, fmt.Errorf("contabo.checkEvery is %s, but must be at least %s", c.Contabo.CheckEvery, shortestCheckEvery)
	}
	if f.Timing.GiveUpLeading != nil {
		if *f.Timing.GiveUpLeading < 1 {
			return Config{}, errors.New("timing.giveUpLeadingAfter must be at least 1")
		}
		t.GiveUpLeading = *f.Timing.GiveUpLeading
	}
	if err := c.Fence.Validate(); err != nil {
		return Config{}, err
	}

	for _, one := range []struct {
		key  string
		into *string
		def  string
	}{
		{"contabo.apiURL", &c.Contabo.APIURL, contabo.DefaultBaseURL},
		{"contabo.loginURL", &c.Contabo.LoginURL, contabo.DefaultTokenURL},
	} {
		if *one.into == "" {
			*one.into = one.def
		}
		u, err := url.Parse(*one.into)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			// The address is not repeated: it may have a password in it.
			return Config{}, fmt.Errorf("%s is not an http or https address", one.key)
		}
		if u.User != nil {
			return Config{}, fmt.Errorf("%s has a login in it; the login belongs into the credentials", one.key)
		}
		if u.Scheme == "http" {
			c.Warnings = append(c.Warnings, one.key+" is not https: the login is sent in the clear. Only a stand-in for tests may be used like this.")
		}
	}

	c.Firewall, c.FirewallError = c.readFirewall(&f.Firewall)

	if t.ResumeDelay > longResumeDelay {
		c.Warnings = append(c.Warnings, fmt.Sprintf("timing.resumeDelay is %s: for that long after a cordon or pause a lost node's pods stay stuck, and no example alert says so", t.ResumeDelay))
	}
	if n := len(c.Fence.Servers); n < 3 {
		c.Warnings = append(c.Warnings, fmt.Sprintf("only %d nodes are listed: nothing will ever be switched off, because that needs two other Ready nodes and a majority", n))
	}
	return c, nil
}

package controller

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fakeapi"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fakeapi/fakeapitest"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/power"
)

// result is the one result a node has in the metrics.
func result(t *testing.T, m *Metrics, node string) CheckResult {
	t.Helper()
	if n := testutil.CollectAndCount(m, metricPrefix+"server_check"); n != len(m.checks)*len(checkResults) {
		t.Errorf("%d series for %d nodes", n, len(m.checks))
	}
	return m.checks[node]
}

func TestServerCheck(t *testing.T) {
	const id = firstID
	for name, test := range map[string]struct {
		upset func(*fakeapi.Server)
		want  CheckResult
		again time.Duration
	}{
		"all is right":     {func(*fakeapi.Server) {}, CheckOK, time.Hour},
		"stopped":          {func(f *fakeapi.Server) { f.Pass(id, fakeapi.Step{Status: contabo.InstanceStatusStopped}) }, CheckOK, time.Hour},
		"wrong address":    {func(f *fakeapi.Server) { f.AddInstance(id, "192.0.2.99") }, CheckWrongServer, time.Hour},
		"no such id":       {func(f *fakeapi.Server) { f.Break("retrieveInstance", fakeapi.Fault{Status: 404}) }, CheckNotFound, time.Hour},
		"no right to read": {func(f *fakeapi.Server) { f.Break("retrieveInstance", fakeapi.Fault{Status: 403}) }, CheckRefused, time.Hour},
		"login not taken":  {func(f *fakeapi.Server) { f.Break("retrieveInstance", fakeapi.Fault{Status: 401}) }, CheckRefused, time.Hour},
		"being installed":  {func(f *fakeapi.Server) { f.Pass(id, fakeapi.Step{Status: contabo.InstanceStatusInstalling}) }, CheckUnclear, time.Hour},
		"Contabo fails":    {func(f *fakeapi.Server) { f.Break("retrieveInstance", fakeapi.Fault{Status: 500}) }, CheckNoAnswer, checkAgain},
		"login fails":      {func(f *fakeapi.Server) { f.Break("login", fakeapi.Fault{Status: 503}) }, CheckNoAnswer, checkAgain},
	} {
		t.Run(name, func(t *testing.T) {
			fake, client := fakeapitest.Start(t, nil)
			fake.AddInstance(id, "192.0.2.1")
			test.upset(fake)
			metrics := NewMetrics(false, nil)
			check := &ServerCheck{
				Servers: map[string]fence.Server{"a": {InstanceID: id, Address: netip.MustParseAddr("192.0.2.1")}},
				Backend: &power.Contabo{Client: client}, Metrics: metrics, Every: time.Hour,
			}
			if again := check.Once(t.Context()); again != test.again {
				t.Errorf("again after %s, want %s", again, test.again)
			}
			if got := result(t, metrics, "a"); got != test.want {
				t.Errorf("got %q, want %q", got, test.want)
			}
			if fake.Calls("stop") != 0 {
				t.Error("a check stopped a server")
			}
		})
	}
}

// One bad entry hides neither the others nor its own repair.
func TestServerCheckReadsEveryServer(t *testing.T) {
	fake, client := fakeapitest.Start(t, nil)
	servers := map[string]fence.Server{
		"a": {InstanceID: 1, Address: netip.MustParseAddr("192.0.2.1")},
		"b": {InstanceID: 2, Address: netip.MustParseAddr("192.0.2.2")},
		"c": {InstanceID: 3, Address: netip.MustParseAddr("192.0.2.3")},
	}
	fake.AddInstance(2, "192.0.2.2")
	fake.AddInstance(3, "192.0.2.33")
	metrics := NewMetrics(false, nil)
	check := &ServerCheck{Servers: servers, Backend: &power.Contabo{Client: client}, Metrics: metrics, Every: 10 * time.Millisecond}
	check.Once(t.Context())
	if a, b, c := result(t, metrics, "a"), result(t, metrics, "b"), result(t, metrics, "c"); a != CheckNotFound || b != CheckOK || c != CheckWrongServer {
		t.Errorf("got %s, %s, %s", a, b, c)
	}

	fake.AddInstance(1, "192.0.2.1")
	fake.AddInstance(3, "192.0.2.3")
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	check.Run(ctx)
	if a, c := result(t, metrics, "a"), result(t, metrics, "c"); a != CheckOK || c != CheckOK {
		t.Errorf("after the repair: %s, %s", a, c)
	}
}

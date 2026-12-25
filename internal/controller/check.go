package controller

import (
	"context"
	"slices"
	"time"

	"k8s.io/klog/v2"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
)

// checkAgain is how soon servers are read again after Contabo gave no answer. A
// refused login waits for the usual time instead: repeating it could get the API
// user locked.
const checkAgain = 5 * time.Minute

// CheckResult is what reading a server showed about its entry in the
// configuration.
type CheckResult string

const (
	CheckOK          CheckResult = "ok"           // the login works, the id exists and has the address
	CheckRefused     CheckResult = "refused"      // the login, or its right to read this server
	CheckNotFound    CheckResult = "not-found"    // no server has the id
	CheckWrongServer CheckResult = "wrong-server" // the id belongs to another address
	CheckUnclear     CheckResult = "unclear"      // the server is in a state the controller would not touch
	CheckNoAnswer    CheckResult = "no-answer"
)

var checkResults = []CheckResult{CheckOK, CheckRefused, CheckNotFound, CheckWrongServer, CheckUnclear, CheckNoAnswer}

// ServerCheck reads every configured server now and then, so that a wrong login,
// id or address is known before a node is lost. It only reports.
//
// It runs on every copy, also one that does not lead, because that one may have
// to take over. Nothing it reads reaches the Controller: neither the statuses nor
// the failed calls, which would make a leader give up in a healthy cluster.
type ServerCheck struct {
	Servers map[string]fence.Server
	// Backend must not be shared with the Controller. Calls wait for a login that
	// is under way, so a slow check could use up the time a stop has.
	Backend interface {
		Status(ctx context.Context, server fence.Server) fence.PowerReport
	}
	Metrics *Metrics
	Every   time.Duration
}

func (c *ServerCheck) Run(ctx context.Context) {
	for wait(ctx, nil, c.Once(ctx)) {
	}
}

// Once reads all servers and returns when to do so again.
func (c *ServerCheck) Once(ctx context.Context) time.Duration {
	again := c.Every
	names := make([]string, 0, len(c.Servers))
	for name := range c.Servers {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		server := c.Servers[name]
		report := c.Backend.Status(ctx, server)
		if ctx.Err() != nil {
			return again
		}
		result := checked(report)
		c.Metrics.checked(name, result)
		if result == CheckOK {
			klog.InfoS("Checked the entry of a node: the login works and the server has the configured address",
				"node", name, "instance", server.InstanceID, "address", server.Address, "status", report.State)
			continue
		}
		klog.InfoS("Needs attention: the server of this node could not be switched off if the node were lost now",
			"node", name, "instance", server.InstanceID, "address", server.Address, "result", result, "detail", describeReport(report))
		if result == CheckNoAnswer {
			again = min(again, checkAgain)
		}
	}
	return again
}

func describeReport(r fence.PowerReport) string {
	if r.Detail == "" {
		return string(r.State)
	}
	return r.Detail
}

func checked(r fence.PowerReport) CheckResult {
	switch {
	case r.State == fence.PowerRunning, r.State == fence.PowerStopped:
		return CheckOK
	case r.Refused:
		return CheckRefused
	case r.State == fence.PowerNotFound:
		return CheckNotFound
	case r.State == fence.PowerWrongServer:
		return CheckWrongServer
	case r.State == fence.PowerOther:
		return CheckUnclear
	}
	return CheckNoAnswer
}

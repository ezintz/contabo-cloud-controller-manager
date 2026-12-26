package power

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
)

const defaultTimeout = 30 * time.Second

// Contabo switches servers through Contabo's API.
//
// Its "stop" is described as powering off a real server. Seen once, on one server:
// it was reported as stopped within about a minute. Not known is whether the
// virtual machine has always really ended by then.
type Contabo struct {
	Client  contabo.ClientWithResponsesInterface
	Now     func() time.Time // time.Now when nil
	Timeout time.Duration    // for one call with all its repetitions; 30 seconds when zero
}

func (c *Contabo) now() time.Time {
	if c.Now == nil {
		return time.Now()
	}
	return c.Now()
}

func (c *Contabo) limit(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.Timeout == 0 {
		return context.WithTimeout(ctx, defaultTimeout)
	}
	return context.WithTimeout(ctx, c.Timeout)
}

func (c *Contabo) Status(ctx context.Context, server fence.Server) fence.PowerReport {
	ctx, cancel := c.limit(ctx)
	defer cancel()
	report := fence.PowerReport{At: c.now()}
	var err error
	report.State, report.Detail, err = c.read(ctx, server)
	report.Refused = contabo.IsRefused(err)
	return report
}

// read also returns the error behind a call that failed.
func (c *Contabo) read(ctx context.Context, server fence.Server) (fence.PowerState, string, error) {
	reply, err := c.Client.RetrieveInstanceWithResponse(ctx, server.InstanceID, &contabo.RetrieveInstanceParams{})
	var refused *contabo.APIError
	switch {
	case contabo.IsNotFound(err):
		return fence.PowerNotFound, err.Error(), err
	case errors.As(err, &refused):
		return fence.PowerNoAnswer, err.Error(), err
	case err != nil:
		return fence.PowerNoAnswer, fmt.Sprintf("reading server %d: %v", server.InstanceID, err), err
	case reply.JSON200 == nil:
		return fence.PowerNoAnswer, "Contabo answered " + reply.Status() + " without a server", nil
	case len(reply.JSON200.Data) != 1:
		return fence.PowerOther, fmt.Sprintf("Contabo answered with %d servers instead of one", len(reply.JSON200.Data)), nil
	}

	got := reply.JSON200.Data[0]
	if got.InstanceId != server.InstanceID {
		return fence.PowerWrongServer, fmt.Sprintf("asked for server %d, got %d", server.InstanceID, got.InstanceId), nil
	}
	if !hasAddress(got, server.Address) {
		return fence.PowerWrongServer, fmt.Sprintf("server %d has the addresses %q and %q, not %s",
			got.InstanceId, got.IpConfig.V4.Ip, got.IpConfig.V6.Ip, server.Address), nil
	}
	if got.ErrorMessage != nil && *got.ErrorMessage != "" {
		return fence.PowerOther, fmt.Sprintf("status %q with the error %q", got.Status, *got.ErrorMessage), nil
	}
	switch got.Status {
	case contabo.InstanceStatusStopped:
		return fence.PowerStopped, "", nil
	case contabo.InstanceStatusRunning:
		return fence.PowerRunning, "", nil
	}
	return fence.PowerOther, fmt.Sprintf("status %q", got.Status), nil
}

// hasAddress compares parsed addresses, because one IPv6 address can be written
// in several ways.
func hasAddress(got contabo.InstanceResponse, want netip.Addr) bool {
	if !want.IsValid() {
		return false
	}
	for _, text := range []string{got.IpConfig.V4.Ip, got.IpConfig.V6.Ip} {
		if address, err := netip.ParseAddr(text); err == nil && address.Unmap() == want.Unmap() {
			return true
		}
	}
	return false
}

// Stop reads the server once more right before stopping it, so that a wrong id
// cannot switch off a stranger even if the caller did not check.
func (c *Contabo) Stop(ctx context.Context, server fence.Server) error {
	ctx, cancel := c.limit(ctx)
	defer cancel()
	switch state, detail, _ := c.read(ctx, server); state {
	case fence.PowerRunning, fence.PowerStopped:
	default:
		return fmt.Errorf("server %d is not stopped, because its status is: %s (%s)", server.InstanceID, state, detail)
	}

	reply, err := c.Client.StopWithResponse(ctx, server.InstanceID, &contabo.StopParams{})
	if err != nil {
		return fmt.Errorf("stopping server %d: %w", server.InstanceID, err)
	}
	if reply.JSON201 == nil || len(reply.JSON201.Data) != 1 {
		return fmt.Errorf("stopping server %d: Contabo answered %s without saying what it did", server.InstanceID, reply.Status())
	}
	if got := reply.JSON201.Data[0].InstanceId; got != server.InstanceID {
		return fmt.Errorf("stopping server %d: Contabo answered about server %d", server.InstanceID, got)
	}
	return nil
}

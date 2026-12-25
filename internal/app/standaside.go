package app

import (
	"context"
	"os"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ccmconfig "k8s.io/cloud-provider/app/config"
	"k8s.io/klog/v2"
)

// standAside waits when the last leader was this very pod before it restarted.
// It gave up because Contabo cannot be reached from here, or it crashed. In
// either case another copy should lead now, but without the wait the restarted
// one often takes the lease again: both try as soon as it runs out.
func standAside(ctx context.Context, c *ccmconfig.CompletedConfig) {
	host, err := os.Hostname()
	if err != nil {
		return
	}
	election := c.ComponentConfig.Generic.LeaderElection
	// A waiting copy notices the last renewal up to one retry late, and tries
	// up to one retry after the lease ran out; the third covers the framework's
	// random addition to these pauses.
	end := time.Now().Add(election.LeaseDuration.Duration + 3*election.RetryPeriod.Duration)
	told := false
	for time.Now().Before(end) {
		request, cancel := context.WithTimeout(ctx, election.RetryPeriod.Duration)
		lease, err := c.Client.CoordinationV1().Leases(election.ResourceNamespace).Get(request, election.ResourceName, metav1.GetOptions{})
		cancel()
		if err != nil {
			// Missing, or not readable; the election will find out which.
			return
		}
		// The framework names a leader after its host, "_" and a random id.
		if holder := lease.Spec.HolderIdentity; holder == nil || !strings.HasPrefix(*holder, host+"_") {
			return
		}
		if !told {
			told = true
			klog.InfoS("This pod led before it restarted and lets another copy go first", "until", end.Format(time.RFC3339))
		}
		time.Sleep(min(election.RetryPeriod.Duration, time.Until(end)))
	}
}

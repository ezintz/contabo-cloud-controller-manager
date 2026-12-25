// Package app puts the program together from the framework all cloud controller
// managers use (k8s.io/cloud-provider) and the controller for lost nodes.
package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/scheme"
	cloudprovider "k8s.io/cloud-provider"
	ccm "k8s.io/cloud-provider/app"
	ccmconfig "k8s.io/cloud-provider/app/config"
	"k8s.io/cloud-provider/names"
	"k8s.io/cloud-provider/options"
	cliflag "k8s.io/component-base/cli/flag"
	"k8s.io/component-base/metrics/legacyregistry"
	genericcm "k8s.io/controller-manager/app"
	frameworkcontroller "k8s.io/controller-manager/controller"
	"k8s.io/controller-manager/pkg/healthz"
	"k8s.io/klog/v2"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/config"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/controller"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/power"
)

// LostNodeController is the controller's name for the flag --controllers.
const LostNodeController = "lost-node-controller"

const long = `The cloud controller manager for Contabo. It switches off the server of a lost
node through Contabo's API and then marks the node as out of service, so that
Kubernetes starts its pods with volumes on another node.

It only says what it would do until "dryRun: false" is in the file given with
--cloud-config. The controllers other cloud controller managers have (nodes, node
lifecycle, load balancers, routes) are off, and do nothing when switched on.`

type settings struct {
	nodeName       string
	credentialsDir string

	config  config.Config
	backend power.Backend
	metrics *controller.Metrics
}

// Command is the whole program.
func Command() (*cobra.Command, error) {
	o, err := options.NewCloudControllerManagerOptions()
	if err != nil {
		return nil, err
	}
	o.KubeCloudShared.CloudProvider.Name = providerName
	election := &o.Generic.LeaderElection
	election.ResourceName = controller.Name
	// Longer than usual, so that a call to Contabo fits between the last moment
	// a copy may believe it leads and the first moment another one may lead.
	// Against the ten minutes a node has to be lost, a minute does not matter.
	election.LeaseDuration.Duration = 60 * time.Second
	election.RenewDeadline.Duration = 30 * time.Second
	election.RetryPeriod.Duration = 10 * time.Second

	s := &settings{nodeName: os.Getenv("NODE_NAME"), credentialsDir: "/etc/contabo"}
	flags := cliflag.NamedFlagSets{}
	own := flags.FlagSet(LostNodeController)
	own.StringVar(&s.nodeName, "node-name", s.nodeName, "The node this copy runs on, which it never switches off. Defaults to the variable NODE_NAME.")
	own.StringVar(&s.credentialsDir, "contabo-credentials-dir", s.credentialsDir, "The directory with the Contabo login in the files "+
		power.FileClientID+", "+power.FileClientSecret+", "+power.FileAPIUser+" and "+power.FileAPIPassword+". They are read again before every call.")

	controllers := map[string]ccm.ControllerInitFuncConstructor{LostNodeController: {Constructor: s.controller}}
	for name, standard := range ccm.DefaultInitFuncConstructors {
		controllers[name] = standard
		ccm.ControllersDisabledByDefault.Insert(name)
	}
	cmd := ccm.NewCloudControllerManagerCommand(o, s.cloud, controllers, names.CCMControllerAliases(), flags, wait.NeverStop)
	cmd.Use, cmd.Long = controller.Name, long
	// The framework prints its own errors.
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	return cmd, nil
}

// cloud runs once, before the framework serves metrics or takes part in the
// election. The framework gives no way to return an error from here.
func (s *settings) cloud(c *ccmconfig.CompletedConfig) cloudprovider.Interface {
	if err := s.load(c); err != nil {
		klog.ErrorS(err, "Refusing to start")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}
	// Beside the election and not part of it, so it can neither delay nor end
	// leadership.
	go (&controller.ServerCheck{
		Servers: s.config.Fence.Servers, Backend: newBackend(s.config, s.credentialsDir), Metrics: s.metrics,
		Every: s.config.Contabo.CheckEvery,
	}).Run(context.Background())
	if c.ComponentConfig.Generic.LeaderElection.LeaderElect {
		standAside(context.Background(), c)
	}
	return provider{}
}

func (s *settings) load(c *ccmconfig.CompletedConfig) error {
	path := c.ComponentConfig.KubeCloudShared.CloudProvider.CloudConfigFile
	if path == "" {
		return errors.New("--cloud-config is missing: it names the file that says which node is which Contabo server")
	}
	if s.nodeName == "" {
		return errors.New("--node-name and the variable NODE_NAME are empty: a copy that does not know its own node could switch it off")
	}
	var err error
	if s.config, err = config.Load(path); err != nil {
		return err
	}
	election := c.ComponentConfig.Generic.LeaderElection
	// A leader that cannot renew notices it one retry period plus the renew
	// deadline after its last success, and another copy may lead once the lease
	// has run out.
	room := election.LeaseDuration.Duration - election.RenewDeadline.Duration - election.RetryPeriod.Duration
	if election.LeaderElect && s.config.Contabo.CallTimeout >= room {
		return fmt.Errorf("contabo.callTimeout is %s, but must be shorter than %s, which is what --leader-elect-lease-duration leaves "+
			"after --leader-elect-renew-deadline and --leader-elect-retry-period; otherwise two copies could act at once", s.config.Contabo.CallTimeout, room)
	}
	for _, warning := range s.config.Warnings {
		klog.InfoS("Warning about the configuration", "text", warning)
	}
	if !s.config.Fence.Enforce {
		klog.InfoS("Dry run: nothing is switched off and no node is changed. Set dryRun to false in the configuration to change that")
	}
	s.backend = newBackend(s.config, s.credentialsDir)
	s.metrics = controller.NewMetrics(!s.config.Fence.Enforce, nil)
	legacyregistry.RawMustRegister(s.metrics)
	return nil
}

// controller is started by the framework once this copy leads. It never starts
// twice in one process, because the framework ends the process when leadership
// is lost.
func (s *settings) controller(_ ccm.ControllerInitContext, c *ccmconfig.CompletedConfig, _ cloudprovider.Interface) ccm.InitFunc {
	return func(ctx context.Context, _ genericcm.ControllerContext) (frameworkcontroller.Interface, bool, error) {
		events := c.EventBroadcaster.NewRecorder(scheme.Scheme, corev1.EventSource{Component: controller.Name})
		lost := controller.New(controller.Options{
			Config: s.config.Fence, Self: s.nodeName, Backend: s.backend, Metrics: s.metrics,
			Client:    c.ClientBuilder.ClientOrDie(controller.Name),
			Events:    events,
			ActWithin: s.config.Contabo.CallTimeout,
			GiveUp:    giveUp,
		})
		go func() {
			if err := lost.Watch(ctx); err != nil {
				klog.ErrorS(err, "The controller for lost nodes ended")
				klog.FlushAndExit(klog.ExitFlushTimeout, 1)
			}
		}()
		return healthy{lost}, true, nil
	}
}

// giveUp ends the process, which is the only way to give up leadership in the
// framework. Kubernetes restarts it, and standAside lets another copy go first.
func giveUp(reason string) {
	klog.InfoS("Giving up leadership and restarting", "reason", reason)
	// Events are sent in the background.
	time.Sleep(2 * time.Second)
	klog.FlushAndExit(klog.ExitFlushTimeout, 1)
}

type healthy struct{ *controller.Controller }

func (healthy) Name() string { return LostNodeController }

func (h healthy) HealthChecker() healthz.UnnamedHealthChecker { return check{h.Controller} }

type check struct{ c *controller.Controller }

func (h check) Check(*http.Request) error { return h.c.Check() }

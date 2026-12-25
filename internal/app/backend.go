package app

import (
	"k8s.io/component-base/version"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/config"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/controller"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/power"
)

// newBackend opens the one way to look at servers and to stop them.
//
// A backend for tests, such as one that stops the nodes of a local cluster, is a
// file here with a build tag, whose init function replaces this variable.
// Releases are built without tags, so they cannot have it in them.
var newBackend = func(c config.Config, credentialsDir string) power.Backend {
	return &power.FromFiles{
		Dir:     credentialsDir,
		Timeout: c.Contabo.CallTimeout,
		Options: contabo.Options{
			BaseURL: c.Contabo.APIURL, TokenURL: c.Contabo.LoginURL,
			UserAgent: controller.Name + "/" + version.Get().GitVersion,
		},
	}
}

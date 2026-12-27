package app

import cloudprovider "k8s.io/cloud-provider"

const providerName = "contabo"

// provider is what the framework asks about the cloud. It supports nothing yet,
// and the framework's own controllers refuse to start on that answer. So even
// when somebody switches them on, no node is changed or deleted.
type provider struct{}

var _ cloudprovider.Interface = provider{}

func (provider) Initialize(cloudprovider.ControllerClientBuilder, <-chan struct{}) {}

func (provider) LoadBalancer() (cloudprovider.LoadBalancer, bool) { return nil, false }
func (provider) Instances() (cloudprovider.Instances, bool)       { return nil, false }
func (provider) InstancesV2() (cloudprovider.InstancesV2, bool)   { return nil, false }
func (provider) Zones() (cloudprovider.Zones, bool)               { return nil, false } //nolint:staticcheck // deprecated, but cloudprovider.Interface still asks for it
func (provider) Clusters() (cloudprovider.Clusters, bool)         { return nil, false }
func (provider) Routes() (cloudprovider.Routes, bool)             { return nil, false }

func (provider) ProviderName() string { return providerName }

// HasClusterID is about telling the resources of several clusters in one account
// apart. The configuration names every server, so nothing has to be told apart.
func (provider) HasClusterID() bool { return true }

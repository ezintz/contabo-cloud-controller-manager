// Package api holds Contabo's own description of its HTTP API, stored unchanged
// as Contabo publishes it at https://api.contabo.com/api-v1.yaml, and the list
// of places where the real API was seen to answer differently. The copy was
// taken from github.com/ezintz/terraform-provider-contabo;
// `make update-api` fetches the current one from Contabo.
//
// The client in internal/contabo is generated from the corrected description,
// and the stand-in in internal/fakeapi checks requests and answers against it.
// The controller itself must not import this package, so that the description
// does not become part of it.
package api

import _ "embed"

//go:embed contabo-v1.yaml
var Description []byte

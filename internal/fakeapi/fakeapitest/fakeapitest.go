// Package fakeapitest starts the stand-in for Contabo inside a Go test.
package fakeapitest

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fakeapi"
)

// Start runs a stand-in until the test ends and returns it with a client that
// is logged in to it and does not sleep between repeated calls. The test fails
// when a request or an answer does not match Contabo's API description.
func Start(t testing.TB, now func() time.Time) (*fakeapi.Server, *contabo.ClientWithResponses) {
	t.Helper()
	fake, err := fakeapi.New(fakeapi.Options{
		Now:    now,
		Report: func(problem string) { t.Errorf("fake Contabo: %s", problem) },
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	client, err := contabo.New(contabo.Options{
		Credentials: contabo.Credentials{
			ClientID: fakeapi.ClientID, ClientSecret: fakeapi.ClientSecret,
			Username: fakeapi.APIUser, Password: fakeapi.APIPassword,
		},
		BaseURL:  server.URL,
		TokenURL: server.URL + fakeapi.TokenPath,
		Wait:     func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	})
	if err != nil {
		t.Fatal(err)
	}
	return fake, client
}

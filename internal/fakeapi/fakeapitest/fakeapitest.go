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

// Serve runs a stand-in until the test ends and returns it with its address. The
// test fails when a request or an answer does not match Contabo's API description.
func Serve(t testing.TB, now func() time.Time) (*fakeapi.Server, string) {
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
	return fake, server.URL
}

// Start is Serve with a client that is logged in and does not sleep between
// repeated calls.
func Start(t testing.TB, now func() time.Time) (*fakeapi.Server, *contabo.ClientWithResponses) {
	t.Helper()
	fake, url := Serve(t, now)
	client, err := contabo.New(contabo.Options{
		Credentials: contabo.Credentials{
			ClientID: fakeapi.ClientID, ClientSecret: fakeapi.ClientSecret,
			Username: fakeapi.APIUser, Password: fakeapi.APIPassword,
		},
		BaseURL:  url,
		TokenURL: url + fakeapi.TokenPath,
		Wait:     func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	})
	if err != nil {
		t.Fatal(err)
	}
	return fake, client
}

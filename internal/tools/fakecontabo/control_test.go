package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/fakeapi/fakeapitest"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/power"
)

func TestControls(t *testing.T) {
	fake, client := fakeapitest.Start(t, nil)
	control := httptest.NewServer(controls(fake))
	defer control.Close()
	server := fence.Server{InstanceID: 101, Address: netip.MustParseAddr("192.0.2.1")}
	backend := &power.Contabo{Client: client, Timeout: 300 * time.Millisecond}
	status := func() fence.PowerState { return backend.Status(t.Context(), server).State }

	order := func(method, path, body string, want int) string {
		t.Helper()
		request, _ := http.NewRequestWithContext(t.Context(), method, control.URL+path, strings.NewReader(body))
		answer, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = answer.Body.Close() }()
		text, _ := io.ReadAll(answer.Body)
		if answer.StatusCode != want {
			t.Fatalf("%s %s %s: %s: %s", method, path, body, answer.Status, text)
		}
		return string(text)
	}
	expect := func(want fence.PowerState) {
		t.Helper()
		if got := status(); got != want {
			t.Fatalf("status %q, want %q", got, want)
		}
	}

	order("POST", "/servers", `{"id":101,"address":"192.0.2.1"}`, 200)
	expect(fence.PowerRunning)
	order("PUT", "/servers/101/on-stop", `{}`, 200)
	if err := backend.Stop(t.Context(), server); err != nil {
		t.Fatal(err)
	}
	expect(fence.PowerRunning)
	order("PUT", "/servers/101/on-stop", `{"status":"stopped"}`, 200)
	if err := backend.Stop(t.Context(), server); err != nil {
		t.Fatal(err)
	}
	expect(fence.PowerStopped)
	order("PUT", "/servers/101/status", `{"status":"running"}`, 200)
	expect(fence.PowerRunning)

	order("PUT", "/faults/retrieveInstance", `{"delay":"1h"}`, 200)
	expect(fence.PowerNoAnswer)
	order("PUT", "/faults/retrieveInstance", `{"status":500}`, 200)
	expect(fence.PowerNoAnswer)
	order("DELETE", "/faults/retrieveInstance", "", 200)
	expect(fence.PowerRunning)

	var seen struct {
		Servers []struct {
			ID     int64
			Status string
		}
		Calls map[string]int
	}
	if err := json.Unmarshal([]byte(order("GET", "/servers", "", 200)), &seen); err != nil {
		t.Fatal(err)
	}
	if len(seen.Servers) != 1 || seen.Servers[0].Status != "running" || seen.Calls["stop"] != 2 {
		t.Errorf("got %+v", seen)
	}

	for _, wrong := range [][3]string{
		{"POST", "/servers", `{"id":102,"address":"here"}`},
		{"PUT", "/servers/999/status", `{"status":"stopped"}`},
		{"PUT", "/servers/101/status", `{"status":"asleep"}`},
		{"PUT", "/servers/101/status", `{}`},
		{"PUT", "/faults/reinstall", `{}`},
		{"PUT", "/faults/stop", `{"status":200}`},
		{"PUT", "/faults/stop", `{"slow":"5s"}`},
	} {
		order(wrong[0], wrong[1], wrong[2], 400)
	}
}

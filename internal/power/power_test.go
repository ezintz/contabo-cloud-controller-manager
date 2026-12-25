package power_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fakeapi"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fakeapi/fakeapitest"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/power"
)

// An id above 16,777,216, the last whole number a 32-bit float counts to
// without gaps.
const id = 203456789

var server = fence.Server{InstanceID: id, Address: netip.MustParseAddr("192.0.2.10")}

type clock struct{ time.Time }

func (c *clock) now() time.Time { return c.Time }

func start(t *testing.T) (*power.Contabo, *fakeapi.Server, *clock) {
	c := &clock{time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)}
	fake, client := fakeapitest.Start(t, c.now)
	fake.AddInstance(id, "192.0.2.10")
	fake.AddInstance(id+1, "192.0.2.11")
	return &power.Contabo{Client: client, Now: c.now}, fake, c
}

func TestBackendsCannotSwitchAServerOn(t *testing.T) {
	methods := reflect.TypeFor[power.Backend]()
	if methods.NumMethod() != 2 {
		t.Errorf("the interface has %d methods, want Status and Stop only", methods.NumMethod())
	}
	for _, backend := range []reflect.Type{reflect.TypeFor[*power.Contabo](), reflect.TypeFor[*power.FromFiles]()} {
		for method := range backend.Methods() {
			if method.Name != "Status" && method.Name != "Stop" {
				t.Errorf("%s has the unexpected method %s", backend, method.Name)
			}
		}
	}
}

func TestStopIsConfirmedByTheStatusOnly(t *testing.T) {
	backend, fake, clock := start(t)
	ctx := context.Background()
	want := func(state fence.PowerState) {
		t.Helper()
		if got := backend.Status(ctx, server); got.State != state || !got.At.Equal(clock.Time) {
			t.Errorf("status %+v, want %s", got, state)
		}
	}
	want(fence.PowerRunning)
	if err := backend.Stop(ctx, server); err != nil {
		t.Fatal(err)
	}
	want(fence.PowerRunning)
	clock.Time = clock.Add(10 * time.Second)
	want(fence.PowerStopped)
	if got := fake.Status(id + 1); got != contabo.InstanceStatusRunning {
		t.Errorf("the neighbouring server is %s", got)
	}

	if err := backend.Stop(ctx, server); err != nil {
		t.Errorf("stopping a server that is off: %v", err)
	}
	want(fence.PowerStopped)
	if fake.Calls("shutdown")+fake.Calls("start")+fake.Calls("restart") != 0 {
		t.Error("another action than stop was called")
	}
}

func TestStatusThatNeverChanges(t *testing.T) {
	backend, fake, clock := start(t)
	fake.OnStop(id)
	for range 5 {
		if err := backend.Stop(context.Background(), server); err != nil {
			t.Fatal(err)
		}
		clock.Time = clock.Add(time.Hour)
		if got := backend.Status(context.Background(), server); got.State != fence.PowerRunning {
			t.Fatalf("status %+v", got)
		}
	}
}

func TestStatusesOverTime(t *testing.T) {
	backend, fake, clock := start(t)
	fake.Pass(id,
		fakeapi.Step{After: 0, Status: contabo.InstanceStatusUnknown},
		fakeapi.Step{After: time.Minute, Status: contabo.InstanceStatusStopped},
		fakeapi.Step{After: time.Minute, Status: contabo.InstanceStatusRunning})
	for _, want := range []fence.PowerState{fence.PowerOther, fence.PowerStopped, fence.PowerRunning, fence.PowerRunning} {
		if got := backend.Status(context.Background(), server); got.State != want {
			t.Errorf("status %+v, want %s", got, want)
		}
		clock.Time = clock.Add(time.Minute)
	}
}

// Every status Contabo describes, and one it does not.
func TestOnlyStoppedCountsAsStopped(t *testing.T) {
	for status, want := range map[contabo.InstanceStatus]fence.PowerState{
		"provisioning": fence.PowerOther, "uninstalled": fence.PowerOther, "running": fence.PowerRunning,
		"stopped": fence.PowerStopped, "error": fence.PowerOther, "installing": fence.PowerOther,
		"unknown": fence.PowerOther, "manual_provisioning": fence.PowerOther, "product_not_available": fence.PowerOther,
		"verification_required": fence.PowerOther, "rescue": fence.PowerOther, "pending_payment": fence.PowerOther,
		"other": fence.PowerOther, "reset_password": fence.PowerOther,
	} {
		backend, fake, _ := start(t)
		fake.Pass(id, fakeapi.Step{Status: status})
		if got := backend.Status(context.Background(), server); got.State != want {
			t.Errorf("%s is reported as %+v, want %s", status, got, want)
		}
	}
}

// Each server here answers "stopped", and none may be believed. None may be
// stopped either.
func TestStoppedIsNotBelieved(t *testing.T) {
	for _, test := range []struct {
		name  string
		spoil func(fake *fakeapi.Server)
		want  fence.PowerState
	}{
		{"another address", func(f *fakeapi.Server) {
			f.ChangeInstance(id, func(i *contabo.InstanceResponse) { i.IpConfig.V4.Ip = "192.0.2.99" })
		}, fence.PowerWrongServer},
		{"no address", func(f *fakeapi.Server) {
			f.ChangeInstance(id, func(i *contabo.InstanceResponse) { i.IpConfig.V4.Ip, i.IpConfig.V6.Ip = "", "" })
		}, fence.PowerWrongServer},
		{"another id", func(f *fakeapi.Server) {
			f.ChangeInstance(id, func(i *contabo.InstanceResponse) { i.InstanceId++ })
		}, fence.PowerWrongServer},
		{"an error beside it", func(f *fakeapi.Server) {
			f.ChangeInstance(id, func(i *contabo.InstanceResponse) { text := "host lost"; i.ErrorMessage = &text })
		}, fence.PowerOther},
		{"404", func(f *fakeapi.Server) { f.Break("retrieveInstance", fakeapi.Fault{Status: 404}) }, fence.PowerNotFound},
		{"403", func(f *fakeapi.Server) { f.Break("retrieveInstance", fakeapi.Fault{Status: 403}) }, fence.PowerNoAnswer},
		{"429 without end", func(f *fakeapi.Server) { f.Break("retrieveInstance", fakeapi.Fault{Status: 429}) }, fence.PowerNoAnswer},
		{"500", func(f *fakeapi.Server) { f.Break("retrieveInstance", fakeapi.Fault{Status: 500}) }, fence.PowerNoAnswer},
		{"503 without end", func(f *fakeapi.Server) { f.Break("retrieveInstance", fakeapi.Fault{Status: 503}) }, fence.PowerNoAnswer},
		{"login down", func(f *fakeapi.Server) { f.Break("login", fakeapi.Fault{Status: 503}) }, fence.PowerNoAnswer},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend, fake, _ := start(t)
			fake.Pass(id, fakeapi.Step{Status: contabo.InstanceStatusStopped})
			test.spoil(fake)
			got := backend.Status(context.Background(), server)
			if got.State != test.want || got.Detail == "" {
				t.Errorf("status %+v, want %s with a detail", got, test.want)
			}
			if err := backend.Stop(context.Background(), server); err == nil {
				t.Error("the stop was not refused")
			}
			if fake.Calls("stop") != 0 {
				t.Error("a stop was sent")
			}
		})
	}
}

func TestUnknownID(t *testing.T) {
	backend, fake, _ := start(t)
	stranger := fence.Server{InstanceID: 7, Address: server.Address}
	if got := backend.Status(context.Background(), stranger); got.State != fence.PowerNotFound {
		t.Errorf("status %+v", got)
	}
	if err := backend.Stop(context.Background(), stranger); err == nil || fake.Calls("stop") != 0 {
		t.Errorf("err = %v, %d stops sent", err, fake.Calls("stop"))
	}
}

func TestIPv6AddressInAnotherSpelling(t *testing.T) {
	backend, fake, _ := start(t)
	fake.ChangeInstance(id, func(i *contabo.InstanceResponse) { i.IpConfig.V6.Ip = "2001:0DB8:0000::0010" })
	six := fence.Server{InstanceID: id, Address: netip.MustParseAddr("2001:db8::10")}
	if got := backend.Status(context.Background(), six); got.State != fence.PowerRunning {
		t.Errorf("status %+v", got)
	}
}

func TestPassingTroubleIsWaitedOut(t *testing.T) {
	for _, status := range []int{429, 502, 503, 504} {
		backend, fake, _ := start(t)
		fake.Break("retrieveInstance", fakeapi.Fault{Status: status, RetryAfter: "1", Times: 2})
		if got := backend.Status(context.Background(), server); got.State != fence.PowerRunning {
			t.Errorf("after two answers of %d: %+v", status, got)
		}
	}
}

func TestSlowAnswer(t *testing.T) {
	backend, fake, _ := start(t)
	backend.Timeout = 300 * time.Millisecond
	fake.Pass(id, fakeapi.Step{Status: contabo.InstanceStatusStopped})
	fake.Break("retrieveInstance", fakeapi.Fault{Delay: time.Minute})
	if got := backend.Status(context.Background(), server); got.State != fence.PowerNoAnswer {
		t.Errorf("status %+v", got)
	}
	fake.Break("retrieveInstance", fakeapi.Fault{})
	fake.Break("stop", fakeapi.Fault{Delay: time.Minute})
	if err := backend.Stop(context.Background(), server); err == nil {
		t.Error("a stop nobody answered was reported as accepted")
	}
}

// After a gateway error nobody knows whether the server was stopped. The call
// must fail, must not be repeated, and the status shows what happened.
func TestStopBehindAGatewayError(t *testing.T) {
	backend, fake, clock := start(t)
	fake.Break("stop", fakeapi.Fault{Status: http.StatusGatewayTimeout, Acts: true})
	if err := backend.Stop(context.Background(), server); err == nil {
		t.Error("no error")
	}
	if n := fake.Calls("stop"); n != 1 {
		t.Errorf("sent %d times, want once", n)
	}
	clock.Time = clock.Add(time.Minute)
	if got := backend.Status(context.Background(), server); got.State != fence.PowerStopped {
		t.Errorf("status %+v", got)
	}
}

func TestStopIsRepeatedWhenContaboIsBusy(t *testing.T) {
	backend, fake, _ := start(t)
	fake.Break("stop", fakeapi.Fault{Status: http.StatusTooManyRequests, Times: 2})
	if err := backend.Stop(context.Background(), server); err != nil {
		t.Error(err)
	}
	if n := fake.Calls("stop"); n != 3 {
		t.Errorf("sent %d times, want three", n)
	}
}

// Answers the stand-in cannot give, because they do not match Contabo's API
// description.
func TestAnswersThatAreNoAnswer(t *testing.T) {
	for name, answer := range map[string]struct {
		status int
		kind   string
		body   string
	}{
		"empty body":     {200, "application/json", ""},
		"empty list":     {200, "application/json", `{"data":[]}`},
		"half an answer": {200, "application/json", `{"data":[{"instanceId":203456789,"status":"stopped"`},
		"no address":     {200, "application/json", `{"data":[{"instanceId":203456789,"status":"stopped"}]}`},
		"two servers": {200, "application/json", `{"data":[{"instanceId":203456789,"status":"stopped","ipConfig":{"v4":{"ip":"192.0.2.10"}}},` +
			`{"instanceId":203456789,"status":"running","ipConfig":{"v4":{"ip":"192.0.2.10"}}}]}`},
		"web page":       {200, "text/html", "<html>stopped</html>"},
		"other success":  {202, "application/json", `{"data":[{"instanceId":203456789,"status":"stopped","ipConfig":{"v4":{"ip":"192.0.2.10"}}}]}`},
		"capital letter": {200, "application/json", `{"data":[{"instanceId":203456789,"status":"Stopped","ipConfig":{"v4":{"ip":"192.0.2.10"}}}]}`},
	} {
		t.Run(name, func(t *testing.T) {
			var stops int
			web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/token") {
					_, _ = w.Write([]byte(`{"access_token":"x","expires_in":300}`))
					return
				}
				if r.Method == http.MethodPost {
					stops++
				}
				w.Header().Set("Content-Type", answer.kind)
				w.WriteHeader(answer.status)
				_, _ = w.Write([]byte(answer.body))
			}))
			defer web.Close()
			client, err := contabo.New(contabo.Options{
				Credentials: contabo.Credentials{ClientID: "a", ClientSecret: "b", Username: "c", Password: "d"},
				BaseURL:     web.URL, TokenURL: web.URL + "/token",
				Wait: func(context.Context, time.Duration) error { return nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			backend := &power.Contabo{Client: client}
			got := backend.Status(context.Background(), server)
			if got.State == fence.PowerStopped || got.State == fence.PowerRunning {
				t.Errorf("status %+v", got)
			}
			if err := backend.Stop(context.Background(), server); err == nil || stops != 0 {
				t.Errorf("err = %v, %d stops sent", err, stops)
			}
		})
	}
}

func TestStopAnsweredForAnotherServer(t *testing.T) {
	for name, body := range map[string]string{
		"another id": `{"data":[{"instanceId":7,"action":"stop"}]}`,
		"nothing":    `{"data":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/token"):
					_, _ = w.Write([]byte(`{"access_token":"x","expires_in":300}`))
				case r.Method == http.MethodPost:
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(body))
				default:
					_, _ = w.Write([]byte(`{"data":[{"instanceId":203456789,"status":"running","ipConfig":{"v4":{"ip":"192.0.2.10"}}}]}`))
				}
			}))
			defer web.Close()
			client, err := contabo.New(contabo.Options{
				Credentials: contabo.Credentials{ClientID: "a", ClientSecret: "b", Username: "c", Password: "d"},
				BaseURL:     web.URL, TokenURL: web.URL + "/token",
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := (&power.Contabo{Client: client}).Stop(context.Background(), server); err == nil {
				t.Error("the stop was reported as accepted")
			}
		})
	}
}

func TestMemory(t *testing.T) {
	memory := &power.Memory{Now: time.Now}
	memory.Put(power.MemoryServer{Server: server, State: fence.PowerRunning})
	ctx := context.Background()

	other := fence.Server{InstanceID: id, Address: netip.MustParseAddr("192.0.2.99")}
	if memory.Stop(ctx, other) == nil || memory.Status(ctx, other).State != fence.PowerWrongServer {
		t.Error("a server with another address was accepted")
	}
	if err := memory.Stop(ctx, server); err != nil {
		t.Fatal(err)
	}
	if got := memory.Status(ctx, server); got.State != fence.PowerStopped || got.At.IsZero() {
		t.Errorf("status %+v", got)
	}
}

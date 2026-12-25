package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fakeapi"
)

// The operations that can be made to fail and are counted.
var operations = []string{"login", "retrieveInstancesList", "retrieveInstance", "start", "stop", "restart", "shutdown",
	"loginFirewall", "retrieveFirewallList", "createFirewall", "putFirewall", "patchFirewall", "assignInstanceFirewall"}

// controls answers these requests; bodies are JSON:
//
//	GET    /servers                 all servers and how often each operation was called
//	POST   /servers                 {"id": 101, "address": "192.0.2.1"}: add one that runs
//	PUT    /servers/{id}/status     {"status": "stopped", "after": "10s"}: change it, at once without "after"
//	PUT    /servers/{id}/on-stop    {"status": "stopped", "after": "10s"}: what a stop leads to; {} makes stops do nothing
//	PUT    /faults/{operation}      {"delay": "5s", "status": 503, "retryAfter": "3", "acts": true, "times": 2}
//	DELETE /faults/{operation}      make it work again
//
// A long delay without a status is a call that hangs. "acts" lets a call that is
// answered with an error take effect all the same.
func controls(fake *fakeapi.Server) http.Handler {
	mux := http.NewServeMux()
	list := func(w http.ResponseWriter) {
		type server struct {
			ID      int64                  `json:"id"`
			Address string                 `json:"address"`
			Status  contabo.InstanceStatus `json:"status"`
		}
		var answer struct {
			Servers []server       `json:"servers"`
			Calls   map[string]int `json:"calls"`
		}
		for _, i := range fake.Instances() {
			answer.Servers = append(answer.Servers, server{i.InstanceId, i.IpConfig.V4.Ip, i.Status})
		}
		answer.Calls = map[string]int{}
		for _, operation := range operations {
			answer.Calls[operation] = fake.Calls(operation)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(answer)
	}
	handle := func(pattern string, do func(r *http.Request) error) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if err := do(r); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			list(w)
		})
	}

	handle("GET /servers", func(*http.Request) error { return nil })
	handle("POST /servers", func(r *http.Request) error {
		var body struct {
			ID      int64  `json:"id"`
			Address string `json:"address"`
		}
		if err := read(r, &body); err != nil {
			return err
		}
		id, address, err := parseServer(fmt.Sprintf("%d=%s", body.ID, body.Address))
		if err != nil {
			return err
		}
		fake.AddInstance(id, address)
		return nil
	})
	handle("PUT /servers/{id}/status", func(r *http.Request) error {
		id, step, err := change(fake, r)
		if err != nil {
			return err
		}
		if step == nil {
			return fmt.Errorf("status is missing")
		}
		fake.Pass(id, *step)
		return nil
	})
	handle("PUT /servers/{id}/on-stop", func(r *http.Request) error {
		id, step, err := change(fake, r)
		if err != nil {
			return err
		}
		if step == nil {
			fake.OnStop(id)
			return nil
		}
		fake.OnStop(id, *step)
		return nil
	})
	handle("PUT /faults/{operation}", func(r *http.Request) error {
		var body struct {
			Delay      wait   `json:"delay"`
			Status     int    `json:"status"`
			RetryAfter string `json:"retryAfter"`
			Acts       bool   `json:"acts"`
			Times      int    `json:"times"`
		}
		if err := read(r, &body); err != nil {
			return err
		}
		if body.Status != 0 && (body.Status < 400 || body.Status > 599) {
			return fmt.Errorf("%d is not the status of an error", body.Status)
		}
		return breakIt(fake, r, fakeapi.Fault{Delay: time.Duration(body.Delay), Status: body.Status,
			RetryAfter: body.RetryAfter, Acts: body.Acts, Times: body.Times})
	})
	handle("DELETE /faults/{operation}", func(r *http.Request) error { return breakIt(fake, r, fakeapi.Fault{}) })
	return mux
}

func breakIt(fake *fakeapi.Server, r *http.Request, f fakeapi.Fault) error {
	operation := r.PathValue("operation")
	if !slices.Contains(operations, operation) {
		return fmt.Errorf("unknown operation %q; there are %v", operation, operations)
	}
	fake.Break(operation, f)
	return nil
}

func change(fake *fakeapi.Server, r *http.Request) (int64, *fakeapi.Step, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || !slices.ContainsFunc(fake.Instances(), func(i contabo.InstanceResponse) bool { return i.InstanceId == id }) {
		return 0, nil, fmt.Errorf("there is no server %s", r.PathValue("id"))
	}
	var body struct {
		Status contabo.InstanceStatus `json:"status"`
		After  wait                   `json:"after"`
	}
	if err := read(r, &body); err != nil {
		return 0, nil, err
	}
	if body.Status == "" {
		return id, nil, nil
	}
	if !body.Status.Valid() {
		return 0, nil, fmt.Errorf("%q is not a status Contabo knows", body.Status)
	}
	return id, &fakeapi.Step{After: time.Duration(body.After), Status: body.Status}, nil
}

func read(r *http.Request, into any) error {
	decoder := json.NewDecoder(io.LimitReader(r.Body, 1<<16))
	decoder.DisallowUnknownFields()
	return decoder.Decode(into)
}

// wait is a time such as "10s".
type wait time.Duration

func (w *wait) UnmarshalText(text []byte) error {
	d, err := time.ParseDuration(string(text))
	*w = wait(d)
	return err
}

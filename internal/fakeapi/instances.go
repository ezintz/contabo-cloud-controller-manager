package fakeapi

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
)

// Step is a status a server takes on some time after the previous one.
type Step struct {
	After  time.Duration
	Status contabo.InstanceStatus
}

type instance struct {
	contabo.InstanceResponse
	since  time.Time // when the present status began
	next   []Step    // what is still to come
	onStop []Step
}

// catchUp moves the server through the statuses whose time has come.
func (i *instance) catchUp(now time.Time) {
	for len(i.next) > 0 && !now.Before(i.since.Add(i.next[0].After)) {
		i.since = i.since.Add(i.next[0].After)
		i.Status, i.next = i.next[0].Status, i.next[1:]
	}
}

func (i *instance) begin(now time.Time, steps []Step) {
	i.since, i.next = now, steps
	i.catchUp(now)
}

// stopSteps is what follows a stop unless OnStop says otherwise. The ten
// seconds are a guess: nobody has measured the real API.
var stopSteps = []Step{{After: 10 * time.Second, Status: contabo.InstanceStatusStopped}}

// AddInstance puts a running server in place. Like a server installed from a
// custom image, it has no list of SSH keys and no application.
func (s *Server) AddInstance(id int64, ipv4 string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	image := "afecbb85-e2fc-46f0-9684-b46b1faf00bb"
	s.instances[id] = &instance{
		onStop: stopSteps,
		since:  s.now(),
		InstanceResponse: contabo.InstanceResponse{
			InstanceId: id, Name: fmt.Sprintf("vmd%d", id), DisplayName: "node",
			TenantId: tenantID, CustomerId: customerID,
			AddOns: []contabo.AddOnResponse{}, AdditionalIps: []contabo.AdditionalIp{},
			DataCenter: "European Union 2", Region: "EU", RegionName: "European Union",
			ProductId: "V153", ProductName: "Cloud VPS 4", ProductType: "ssd",
			ImageId: &image, OsType: "Linux",
			RamMb: 8192, CpuCores: 4, DiskMb: 102400, MacAddress: "00:50:56:00:00:01",
			CreatedDate: time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC), Status: contabo.InstanceStatusRunning,
			VHostId: 73395, VHostNumber: 1001, VHostName: "m1001",
			IpConfig: contabo.IpConfig2{
				V4: contabo.IpV43{Ip: ipv4, NetmaskCidr: 24, Gateway: "192.0.2.1"},
				V6: contabo.IpV6{Ip: fmt.Sprintf("2001:db8::%x", id&0xffff), NetmaskCidr: 64, Gateway: "fe80::1"},
			},
		},
	}
}

// ChangeInstance alters what the stand-in answers about a server, also in ways
// that make no sense, such as another id.
func (s *Server) ChangeInstance(id int64, change func(*contabo.InstanceResponse)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&s.instances[id].InstanceResponse)
}

// Pass sends a server through statuses from now on.
func (s *Server) Pass(id int64, steps ...Step) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.instances[id].begin(s.now(), steps)
}

// OnStop sets the statuses that follow a stop. Without any, stops are accepted
// and change nothing.
func (s *Server) OnStop(id int64, steps ...Step) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.instances[id].onStop = steps
}

// Status is the status a server has now.
func (s *Server) Status(id int64) contabo.InstanceStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.instances[id]
	i.catchUp(s.now())
	return i.Status
}

// Instances lists all servers as they are now, by id.
func (s *Server) Instances() []contabo.InstanceResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := []contabo.InstanceResponse{}
	for _, i := range s.instances {
		i.catchUp(s.now())
		all = append(all, i.InstanceResponse)
	}
	slices.SortFunc(all, func(a, b contabo.InstanceResponse) int { return int(a.InstanceId - b.InstanceId) })
	return all
}

func (s *Server) instanceRoutes() {
	handle := func(pattern string, do func(w http.ResponseWriter, r *http.Request, i *instance)) {
		s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			id, _ := strconv.ParseInt(r.PathValue("instanceId"), 10, 64)
			i, ok := s.instances[id]
			if !ok {
				writeError(w, http.StatusNotFound, fmt.Sprintf("Instance %d not found", id))
				return
			}
			i.catchUp(s.now())
			do(w, r, i)
		})
	}

	s.mux.HandleFunc("GET /v1/compute/instances", s.listInstances)
	handle("GET /v1/compute/instances/{instanceId}", func(w http.ResponseWriter, r *http.Request, i *instance) {
		writeJSON(w, http.StatusOK, wrapped(r, i.InstanceResponse))
	})

	running := contabo.InstanceStatusRunning
	for action, does := range map[string]func(i *instance){
		"stop": func(i *instance) {
			// A second stop does not start the wait anew, and one for a
			// server that is off does nothing, as Contabo describes it.
			if i.Status != contabo.InstanceStatusStopped && len(i.next) == 0 {
				i.begin(s.now(), i.onStop)
			}
		},
		"shutdown": func(i *instance) { i.begin(s.now(), i.onStop) },
		"start":    func(i *instance) { i.begin(s.now(), []Step{{Status: running}}) },
		"restart":  func(i *instance) { i.begin(s.now(), []Step{{Status: running}}) },
	} {
		handle("POST /v1/compute/instances/{instanceId}/actions/"+action, func(w http.ResponseWriter, r *http.Request, i *instance) {
			does(i)
			writeJSON(w, http.StatusCreated, wrapped(r, contabo.InstanceStopActionResponseData{
				InstanceId: i.InstanceId, Action: action, TenantId: tenantID, CustomerId: customerID,
			}))
		})
	}
}

// listInstances knows the filters by id and status only; it reports any other,
// so that no test rests on a filter that was silently ignored.
func (s *Server) listInstances(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	for name := range query {
		if !slices.Contains([]string{"page", "size", "instanceIds", "status"}, name) {
			s.report("the stand-in does not know the filter " + name)
		}
	}
	matches := func(filter, value string) bool {
		return !query.Has(filter) || slices.Contains(strings.Split(strings.ReplaceAll(query.Get(filter), " ", ""), ","), value)
	}
	found := []contabo.InstanceResponse{}
	for _, i := range s.instances {
		i.catchUp(s.now())
		if matches("instanceIds", strconv.FormatInt(i.InstanceId, 10)) && matches("status", string(i.Status)) {
			found = append(found, i.InstanceResponse)
		}
	}
	slices.SortFunc(found, func(a, b contabo.InstanceResponse) int { return int(a.InstanceId - b.InstanceId) })
	writeJSON(w, http.StatusOK, paged(r, found))
}

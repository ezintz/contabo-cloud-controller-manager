// Package fakeapi is a stand-in for Contabo that keeps its servers in memory, so
// that the controller can be tested without an account and without switching
// anything off. Every request it receives and every answer it gives is checked
// against Contabo's own API description; a mismatch is reported, which keeps
// both the client and this stand-in from drifting away from the description.
//
// The package knows nothing of Go's tests, so that it can also be built into a
// program. Tests start it through the package fakeapitest.
package fakeapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/gorillamux"

	"github.com/ezintz/contabo-cloud-controller-manager/api"
)

// The credentials the stand-in accepts. Anything else is refused the way
// Contabo's login server refuses it.
const (
	ClientID     = "DE-fake"
	ClientSecret = "fake-client-secret"
	APIUser      = "fake@example.com"
	APIPassword  = "fake-api-password"

	// TokenPath is where the stand-in answers logins.
	TokenPath = "/auth/token"

	token      = "fake-token"
	tenantID   = "DE"
	customerID = "54321"
)

type Options struct {
	// Now is the clock the servers' statuses change by; time.Now when nil.
	Now func() time.Time
	// Report is told of every request and answer that does not match the API
	// description. Nothing is reported when nil.
	Report func(problem string)
}

// Server is an http.Handler for both the API and the login.
type Server struct {
	now    func() time.Time
	report func(string)
	router routers.Router
	mux    *http.ServeMux

	// mu guards everything below. Handlers run while it is held and must not
	// call the exported methods, which take the same lock.
	mu        sync.Mutex
	calls     map[string]int
	faults    map[string]*Fault
	instances map[int64]*instance

	firewalls    []*firewallEntry
	lastFirewall int
	answers      int // about firewalls, to change their order
}

var loadDescription = sync.OnceValues(func() (*openapi3.T, error) {
	corrected, err := api.Corrected()
	if err != nil {
		return nil, err
	}
	doc, err := openapi3.NewLoader().LoadFromData(corrected)
	if err != nil {
		return nil, err
	}
	// The description names https://api.contabo.com as the only server, and
	// the router would refuse requests sent to another address.
	doc.Servers = nil
	return doc, nil
})

func New(o Options) (*Server, error) {
	doc, err := loadDescription()
	if err != nil {
		return nil, fmt.Errorf("reading Contabo's API description: %w", err)
	}
	router, err := gorillamux.NewRouter(doc)
	if err != nil {
		return nil, fmt.Errorf("routing Contabo's API description: %w", err)
	}
	s := &Server{
		now:       o.Now,
		report:    o.Report,
		router:    router,
		mux:       http.NewServeMux(),
		calls:     map[string]int{},
		faults:    map[string]*Fault{},
		instances: map[int64]*instance{},
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.report == nil {
		s.report = func(string) {}
	}
	s.instanceRoutes()
	s.firewallRoutes()
	return s, nil
}

// Fault makes an operation go wrong.
type Fault struct {
	// Delay passes before anything else happens.
	Delay time.Duration
	// Status is the error answered; zero lets the operation answer normally,
	// only later.
	Status     int
	RetryAfter string // header of that name, when not empty
	// Acts lets the operation take effect although an error is answered, as
	// when a gateway loses patience with a call that succeeds behind it.
	Acts bool
	// Times is how many calls it lasts for; zero means until it is replaced.
	Times int
}

// Break makes an operation, by its operationId in the description, "login" or, for
// the login of FirewallUser, "loginFirewall", go wrong from now on. The zero Fault repairs it.
func (s *Server) Break(operation string, f Fault) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults[operation] = &f
}

// Calls is how often an operation was called, faults included.
func (s *Server) Calls(operation string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[operation]
}

// begin counts a call and returns the fault it meets.
func (s *Server) begin(operation string) Fault {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[operation]++
	f := s.faults[operation]
	if f == nil {
		return Fault{}
	}
	now := *f
	if f.Times > 0 {
		if f.Times--; f.Times == 0 {
			delete(s.faults, operation)
		}
	}
	return now
}

// slow waits without the lock, so that other calls are answered meanwhile. It
// reports whether the caller is still there.
func slow(r *http.Request, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-r.Context().Done():
		return false
	case <-timer.C:
		return true
	}
}

func (f Fault) answer(w http.ResponseWriter) {
	if f.RetryAfter != "" {
		w.Header().Set("Retry-After", f.RetryAfter)
	}
	writeError(w, f.Status, http.StatusText(f.Status))
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == TokenPath {
		s.login(w, r)
		return
	}
	bearer, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if bearer != token && bearer != firewallToken {
		writeError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	route, pathParams, err := s.router.FindRoute(r)
	if err != nil {
		s.report(fmt.Sprintf("%s %s is not in the API description: %v", r.Method, r.URL.Path, err))
		writeError(w, http.StatusNotFound, "no such endpoint")
		return
	}
	// Read before the wait of a fault: Go notices that a caller has hung up
	// only once the body was read.
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	input := &openapi3filter.RequestValidationInput{
		Request:    r,
		PathParams: pathParams,
		Route:      route,
		Options:    &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc},
	}
	if err := openapi3filter.ValidateRequest(context.Background(), input); err != nil {
		s.report(fmt.Sprintf("request %s %s does not match the API description: %v\nbody: %s", r.Method, r.URL.Path, err, body))
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))

	fault := s.begin(route.Operation.OperationID)
	if (bearer == firewallToken) != slices.Contains(firewallOperations, route.Operation.OperationID) {
		writeError(w, http.StatusForbidden, "Forbidden resource")
		return
	}
	if !slow(r, fault.Delay) {
		return
	}
	if fault.Status != 0 && !fault.Acts {
		fault.answer(w)
		return
	}

	answer := &recorder{header: http.Header{}, code: http.StatusOK}
	s.mu.Lock()
	s.mux.ServeHTTP(answer, r)
	s.mu.Unlock()
	if fault.Status != 0 {
		fault.answer(w)
		return
	}

	// Error answers are not checked: the description declares none for these
	// operations.
	if answer.code < 400 {
		err := openapi3filter.ValidateResponse(context.Background(), &openapi3filter.ResponseValidationInput{
			RequestValidationInput: input,
			Status:                 answer.code,
			Header:                 answer.header,
			Body:                   io.NopCloser(bytes.NewReader(answer.body.Bytes())),
		})
		if err != nil {
			s.report(fmt.Sprintf("the stand-in's own answer to %s %s does not match the API description: %v\nbody: %s", r.Method, r.URL.Path, err, answer.body.String()))
		}
	}
	for name, values := range answer.header {
		w.Header()[name] = values
	}
	w.WriteHeader(answer.code)
	_, _ = w.Write(answer.body.Bytes())
}

// recorder keeps an answer until it was checked. The one in net/http/httptest
// would bring Go's test package into a program built from this one.
type recorder struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (r *recorder) Header() http.Header         { return r.header }
func (r *recorder) WriteHeader(code int)        { r.code = code }
func (r *recorder) Write(b []byte) (int, error) { return r.body.Write(b) }

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	form := r.PostForm
	user, password, granted, operation := APIUser, APIPassword, token, "login"
	if form.Get("username") == FirewallUser {
		user, password, granted, operation = FirewallUser, FirewallPassword, firewallToken, "loginFirewall"
	}
	fault := s.begin(operation)
	if !slow(r, fault.Delay) {
		return
	}
	if fault.Status != 0 {
		fault.answer(w)
		return
	}
	if form.Get("grant_type") != "password" || form.Get("client_id") != ClientID || form.Get("client_secret") != ClientSecret {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized_client", "error_description": "Invalid client or Invalid client credentials"})
		return
	}
	if form.Get("username") != user || form.Get("password") != password {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_grant", "error_description": "Invalid user credentials"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"access_token": granted, "expires_in": 300, "token_type": "Bearer"})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"statusCode": status, "message": message})
}

// wrapped is the envelope Contabo puts around one object or the result of a
// change.
func wrapped(r *http.Request, item any) map[string]any {
	return map[string]any{"_links": map[string]string{"self": r.URL.Path}, "data": []any{item}}
}

// paged cuts the page a list call asks for out of items and adds the
// pagination block.
func paged[T any](r *http.Request, items []T) map[string]any {
	query := r.URL.Query()
	size, _ := strconv.Atoi(query.Get("size"))
	if size <= 0 {
		size = 10
	}
	page, _ := strconv.Atoi(query.Get("page"))
	if page <= 0 {
		page = 1
	}
	totalPages := int(math.Ceil(float64(len(items)) / float64(size)))
	from := min((page-1)*size, len(items))
	to := min(from+size, len(items))
	link := func(n int) string { return fmt.Sprintf("%s?page=%d&size=%d", r.URL.Path, n, size) }
	return map[string]any{
		"data": append([]T{}, items[from:to]...),
		"_pagination": map[string]int{
			"size": size, "totalElements": len(items), "totalPages": totalPages, "page": page,
		},
		"_links": map[string]string{"self": link(page), "first": link(1), "last": link(max(totalPages, 1))},
	}
}

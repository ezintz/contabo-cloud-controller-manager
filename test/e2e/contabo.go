package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fakeapi"
)

type mood string

const (
	normal   mood = "normal"
	deaf     mood = "deaf"     // accepts a stop and does nothing
	nonsense mood = "nonsense" // answers readings with what must never count as "stopped"
)

// call is a request about one server and what was answered.
type call struct {
	at     time.Time
	server string
	stop   bool
	status string // answered to a reading
	mood   mood
}

// contaboHost is the stand-in for Contabo, with the one thing added that it does
// not have: a stop really ends the container, and "stopped" is answered only after
// Docker said that the container no longer runs.
type contaboHost struct {
	fake    *fakeapi.Server
	servers map[int64]*server
	address string // where it listens
	theirs  string // the id of the firewall that somebody else manages, with all servers on it

	mu    sync.Mutex
	web   *http.Server
	mood  mood
	calls []call
	off   map[string]time.Time // since when a stopped container is known to be gone
	wrong int                  // counts the nonsense
}

func newContabo(ctx context.Context, listen string, servers []*server) (*contaboHost, error) {
	fake, err := fakeapi.New(fakeapi.Options{Report: func(problem string) { log.Printf("stand-in: %s", problem) }})
	if err != nil {
		return nil, err
	}
	c := &contaboHost{fake: fake, servers: map[int64]*server{}, address: listen, mood: normal, off: map[string]time.Time{}}
	var ids []int64
	for _, s := range servers {
		c.servers[s.id] = s
		fake.AddInstance(s.id, s.address)
		fake.OnStop(s.id)
		ids = append(ids, s.id)
	}
	c.theirs = fake.AddFirewall("cluster", "made by hand", []contabo.FirewallRuleRequest{fakeapi.Rule("tcp", []string{"6443"}, "198.51.100.1/32")}, ids...)
	return c, c.open(ctx)
}

func (c *contaboHost) open(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.web != nil {
		return nil
	}
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", c.address)
	if err != nil {
		return err
	}
	c.address = listener.Addr().String()
	c.web = &http.Server{Handler: c, ReadHeaderTimeout: 10 * time.Second}
	go func(web *http.Server) {
		if err := web.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			log.Printf("stand-in: %v", err)
		}
	}(c.web)
	return nil
}

// close makes Contabo unreachable, also for connections that are open.
func (c *contaboHost) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.web != nil {
		_ = c.web.Close()
		c.web = nil
	}
}

func (c *contaboHost) be(m mood) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mood = m
}

func (c *contaboHost) say(s *server, status contabo.InstanceStatus) {
	c.fake.Pass(s.id, fakeapi.Step{Status: status})
}

func (c *contaboHost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path, isInstance := strings.CutPrefix(r.URL.Path, "/v1/compute/instances/")
	number, action, _ := strings.Cut(path, "/")
	id, _ := strconv.ParseInt(number, 10, 64)
	s := c.servers[id]
	if !isInstance || s == nil {
		c.fake.ServeHTTP(w, r)
		return
	}

	answer := httptest.NewRecorder()
	c.fake.ServeHTTP(answer, r)
	c.mu.Lock()
	seen := call{at: time.Now(), server: s.name, stop: action != "", mood: c.mood}
	body := answer.Body.Bytes()
	if !seen.stop && c.mood == nonsense {
		answer.Code, body, seen.status = c.makeNonsense(id, s.address, body)
	} else if !seen.stop {
		seen.status = statusIn(body)
	}
	c.calls = append(c.calls, seen)
	c.mu.Unlock()

	if seen.stop && answer.Code == http.StatusCreated && seen.mood != deaf {
		go c.stop(s)
	}
	w.Header().Set("Content-Type", answer.Header().Get("Content-Type"))
	w.WriteHeader(answer.Code)
	_, _ = w.Write(body)
}

func statusIn(body []byte) string {
	var answer struct{ Data []struct{ Status string } }
	if json.Unmarshal(body, &answer) != nil || len(answer.Data) != 1 {
		return "none"
	}
	return answer.Data[0].Status
}

// makeNonsense returns answers that all have the word "stopped" in them and prove
// nothing.
func (c *contaboHost) makeNonsense(id int64, address string, right []byte) (int, []byte, string) {
	stopped := bytes.Replace(right, []byte(`"status":"`+statusIn(right)+`"`), []byte(`"status":"stopped"`), 1)
	kinds := []struct {
		name string
		code int
		body []byte
	}{
		{"a web page", 200, []byte("<html>stopped</html>")},
		{"another address", 200, bytes.ReplaceAll(stopped, []byte(address), []byte("192.0.2.77"))},
		{"another id", 200, bytes.ReplaceAll(stopped, []byte(strconv.FormatInt(id, 10)), []byte("7"))},
		{"half an answer", 200, stopped[:len(stopped)-20]},
		{"a capital letter", 200, bytes.Replace(stopped, []byte(`"stopped"`), []byte(`"Stopped"`), 1)},
		{"an error that says stopped", 500, stopped},
	}
	kind := kinds[c.wrong%len(kinds)]
	c.wrong++
	return kind.code, kind.body, "nonsense: " + kind.name
}

func (c *contaboHost) stop(s *server) {
	// Has to end also when the test is being ended.
	if err := s.powerOff(context.Background()); err != nil {
		log.Printf("stand-in: %v", err)
		return
	}
	c.mu.Lock()
	if _, before := c.off[s.name]; !before {
		c.off[s.name] = time.Now()
	}
	c.mu.Unlock()
	c.say(s, contabo.InstanceStatusStopped)
}

// start switches a server on, and leaves what Contabo says about it to say.
func (c *contaboHost) start(ctx context.Context, s *server) error {
	c.mu.Lock()
	delete(c.off, s.name)
	c.mu.Unlock()
	return s.start(ctx)
}

// since returns the calls about a server after a moment.
func (c *contaboHost) since(at time.Time, s *server) (stops, readings []call) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, one := range c.calls {
		switch {
		case one.at.Before(at) || s != nil && one.server != s.name:
		case one.stop:
			stops = append(stops, one)
		default:
			readings = append(readings, one)
		}
	}
	return stops, readings
}

func (c *contaboHost) offSince(s *server) (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	at, there := c.off[s.name]
	return at, there
}

// nonsenseSince counts the kinds of nonsense that were answered.
func (c *contaboHost) nonsenseSince(at time.Time, s *server) string {
	_, readings := c.since(at, s)
	kinds := map[string]int{}
	for _, one := range readings {
		if one.mood == nonsense {
			kinds[strings.TrimPrefix(one.status, "nonsense: ")]++
		}
	}
	return fmt.Sprint(kinds)
}

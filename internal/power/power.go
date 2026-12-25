// Package power reads whether a server is on and cuts its power. It has no way
// to switch one on, on purpose: a server that was fenced comes back only when a
// person starts it.
package power

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
)

type Backend interface {
	// Status reads the server's status. It has no error: whatever goes wrong
	// is a report with a state of its own, so that a caller cannot take a
	// failure for an answer. Only a complete answer that names the expected
	// id and address may become fence.PowerStopped.
	Status(ctx context.Context, server fence.Server) fence.PowerReport

	// Stop cuts the power without a clean shutdown and returns as soon as the
	// request is accepted. Only Status tells whether the server went off. An
	// error leaves open whether the stop will still happen.
	Stop(ctx context.Context, server fence.Server) error
}

// Memory is a Backend whose servers exist only in memory. It serves tests, and
// as the example for a backend that switches local virtual machines.
type Memory struct {
	Now func() time.Time

	mu      sync.Mutex
	servers map[int64]*MemoryServer
	stops   []int64
}

// MemoryServer describes a server by what is asked and answered about it.
type MemoryServer struct {
	Server fence.Server
	State  fence.PowerState
	// Deaf accepts a stop and does nothing.
	Deaf bool
	// Down fails every call.
	Down bool
}

// Put adds a server or replaces the one with the same id.
func (m *Memory) Put(s MemoryServer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.servers == nil {
		m.servers = map[int64]*MemoryServer{}
	}
	m.servers[s.Server.InstanceID] = &s
}

// Change alters a server that was put in place before.
func (m *Memory) Change(id int64, change func(*MemoryServer)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	change(m.servers[id])
}

func (m *Memory) State(id int64) fence.PowerState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.servers[id].State
}

// Stops lists the ids of all stops accepted, in order.
func (m *Memory) Stops() []int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]int64(nil), m.stops...)
}

func (m *Memory) Status(_ context.Context, server fence.Server) fence.PowerReport {
	m.mu.Lock()
	defer m.mu.Unlock()
	report := fence.PowerReport{At: m.Now()}
	s, there := m.servers[server.InstanceID]
	switch {
	case !there:
		report.State = fence.PowerNotFound
	case s.Down:
		report.State = fence.PowerNoAnswer
	case s.Server != server:
		report.State = fence.PowerWrongServer
	default:
		report.State = s.State
	}
	return report
}

func (m *Memory) Stop(_ context.Context, server fence.Server) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, there := m.servers[server.InstanceID]
	if !there || s.Down || s.Server != server {
		return fmt.Errorf("server %d cannot be stopped", server.InstanceID)
	}
	m.stops = append(m.stops, server.InstanceID)
	if !s.Deaf && s.State == fence.PowerRunning {
		s.State = fence.PowerStopped
	}
	return nil
}

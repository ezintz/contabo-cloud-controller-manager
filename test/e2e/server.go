package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// server is a container that is a node of the cluster. For Kubernetes and for the
// stand-in it is a server at Contabo.
type server struct {
	name    string
	id      int64 // what Contabo calls it
	address string
	cut     bool // taken off the network
}

// docker runs one of its commands and returns what that printed.
func docker(ctx context.Context, args ...string) (string, error) {
	output, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return strings.TrimSpace(string(output)), nil
}

func (s *server) running(ctx context.Context) (bool, error) {
	text, err := docker(ctx, "inspect", "--format", "{{.State.Running}}", s.name)
	return text == "true", err
}

// powerOff ends everything in the container at once and returns when Docker says
// that it no longer runs.
func (s *server) powerOff(ctx context.Context) error {
	_, killed := docker(ctx, "kill", "--signal=KILL", s.name)
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if on, err := s.running(ctx); err == nil && !on {
			return nil
		}
	}
	return fmt.Errorf("%s still runs a minute after it was killed: %w", s.name, killed)
}

// cutOff takes the network away and leaves everything running.
func (s *server) cutOff(ctx context.Context) error {
	_, err := docker(ctx, "network", "disconnect", network, s.name)
	s.cut = true
	return err
}

// start brings the server back with its old address: Docker would hand out the
// next free one, and the control plane would not find its members any more.
func (s *server) start(ctx context.Context) error {
	_, _ = docker(ctx, "network", "disconnect", "--force", network, s.name)
	if _, err := docker(ctx, "network", "connect", "--ip", s.address, network, s.name); err != nil {
		return err
	}
	s.cut = false
	_, err := docker(ctx, "start", s.name)
	return err
}

func (s *server) do(ctx context.Context, script string) (string, error) {
	return docker(ctx, "exec", s.name, "sh", "-c", script)
}

// ownBootID gives the server a new boot id at every start, as a real machine has.
// The id comes from the kernel, which all containers share, so without this it
// never changes. The kubelet reads it from the file this covers.
const ownBootID = `mkdir -p /etc/systemd/system/kubelet.service.d
cat > /etc/systemd/system/kubelet.service.d/20-boot-id.conf <<'END'
[Service]
ExecStartPre=/bin/sh -c 'test -e /run/boot-id || cat /proc/sys/kernel/random/uuid > /run/boot-id; mountpoint -q /proc/sys/kernel/random/boot_id || mount --bind /run/boot-id /proc/sys/kernel/random/boot_id'
END
systemctl daemon-reload`

// clockAhead is how far the containers' clock is ahead of this computer's.
func (s *server) clockAhead(ctx context.Context) (time.Duration, error) {
	before := time.Now()
	text, err := s.do(ctx, "date +%s%N")
	if err != nil {
		return 0, err
	}
	after := time.Now()
	n, err := strconv.ParseInt(text, 10, 64)
	return time.Unix(0, n).Sub(before.Add(after.Sub(before) / 2)), err
}

// load is how many programs want a processor, for each processor there is. All
// containers see the numbers of the whole machine they run on.
func (s *server) load(ctx context.Context) (float64, error) {
	text, err := s.do(ctx, "cut -d' ' -f1 /proc/loadavg; nproc")
	if err != nil {
		return 0, err
	}
	var load, processors float64
	_, err = fmt.Sscan(text, &load, &processors)
	return load / processors, err
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

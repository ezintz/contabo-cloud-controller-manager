package main

import (
	"bytes"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// write appends a numbered line to the volume every second and goes on where the
// last writer stopped. What was safely written is noted in a second place, outside
// the volume and not over the network, so that a line that is missing later was
// lost, and a pod on a node that is cut off can still be seen writing.
func write() error {
	node, uid := os.Getenv("NODE_NAME"), os.Getenv("POD_UID")
	log, err := os.OpenFile("/data/log", os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o666)
	if err != nil {
		return err
	}
	confirmed, err := os.OpenFile("/confirmed/"+os.Getenv("VOLUME")+"."+uid, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o666)
	if err != nil {
		return err
	}
	number, err := last(log)
	if err != nil {
		return err
	}
	ended := make(chan os.Signal, 1)
	signal.Notify(ended, syscall.SIGTERM)
	for tick := time.Tick(time.Second); ; {
		number++
		line := fmt.Sprintf("%d %d %s %s\n", number, time.Now().UnixNano(), node, uid)
		if _, err := log.WriteString(line); err != nil {
			return err
		}
		if err := log.Sync(); err != nil {
			return err
		}
		if _, err := confirmed.WriteString(line); err != nil {
			return err
		}
		select {
		case <-tick:
		case <-ended:
			os.Exit(0)
		}
	}
}

func last(file *os.File) (int, error) {
	text, err := os.ReadFile(file.Name())
	if err != nil || len(text) == 0 {
		return 0, err
	}
	if !bytes.HasSuffix(text, []byte("\n")) {
		// A line that was cut short was never confirmed.
		if _, err := file.WriteString("\n"); err != nil {
			return 0, err
		}
	}
	highest := 0
	for line := range strings.Lines(string(text)) {
		first, _, _ := strings.Cut(line, " ")
		if n, err := strconv.Atoi(first); err == nil {
			highest = max(highest, n)
		}
	}
	return highest, nil
}

// Command e2e shows in a local Kubernetes that pods with volumes really move after
// this program switched a lost node's server off, and measures how long each step
// takes. It needs Docker, helm, kubectl and Go, and an hour and a half.
//
//	go run ./test/e2e                      # everything
//	go run ./test/e2e -cases cut-off,leader
//
// The nodes are containers. The stand-in for Contabo runs in this program, and a
// stop it receives kills the container. Contabo itself is never called.
//
// It uses a cluster, a network and a kubeconfig of its own and removes them at the
// end; what stays is the result file.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

func main() {
	log.SetFlags(log.Ltime)
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() (failure error) {
	var names []string
	for _, c := range allCases {
		names = append(names, c.name)
	}
	only := flag.String("cases", strings.Join(names, ","), "which cases, separated by commas")
	keep := flag.Bool("keep", false, "leave the cluster in place afterwards; the next run removes it")
	work := flag.String("work", "", "an empty or missing directory for the kubeconfig and the volumes, which the containers must be able to mount; a temporary one when empty")
	flag.Parse()
	chosen := strings.Split(*only, ",")
	for _, name := range chosen {
		if !slices.Contains(names, name) {
			return fmt.Errorf("there is no case %q; there are %v", name, names)
		}
	}
	root, err := repositoryRoot()
	if err != nil {
		return err
	}
	if *work == "" {
		if *work, err = os.MkdirTemp("", "ccm-e2e-"); err != nil {
			return err
		}
	} else if there, err := os.ReadDir(*work); err == nil && len(there) > 0 {
		// It is removed at the end with everything in it.
		return fmt.Errorf("%s is not empty", *work)
	}
	// macOS gives temporary directories through a link, which Docker does not follow.
	if err := os.MkdirAll(*work, 0o755); err != nil {
		return err
	}
	if *work, err = filepath.EvalSymlinks(*work); err != nil {
		return err
	}

	ctx, end := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer end()
	began := time.Now()
	e := &test{repository: root, work: *work, keep: *keep}
	defer func() {
		log.Print("cleaning up")
		failure = errors.Join(failure, e.tearDown())
	}()
	if err := e.setUp(ctx); err != nil {
		return err
	}

	file := filepath.Join(root, "build", "e2e", "result-"+began.Format("20060102-1504")+".md")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	failed := false
	for _, c := range allCases {
		if !slices.Contains(chosen, c.name) {
			continue
		}
		err := e.play(ctx, c)
		if err != nil {
			last := e.cases[len(e.cases)-1]
			last.check(false, "the case ended early: %v", err)
		}
		failed = failed || slices.ContainsFunc(e.cases, (*result).failed)
		// After every case, so that an aborted run leaves something too.
		text := report(began, e.facts, e.cases, e.observer.pauses)
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if err != nil {
			log.Print("healing the cluster for the next case")
			if err := e.heal(ctx); err != nil {
				return fmt.Errorf("the cluster cannot be healed, so no more cases: %w; result: %s", err, file)
			}
		}
	}
	log.Printf("result: %s", file)
	if failed {
		return errors.New("not everything was as promised")
	}
	return nil
}

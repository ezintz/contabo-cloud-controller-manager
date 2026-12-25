// Command fakecontabo runs the stand-in for Contabo as a server of its own, so
// that the controller can be tried in a real cluster without an account. It has
// two addresses: one answers like Contabo, the other lets a test change what
// the first one answers (control.go lists how).
//
//	go run ./internal/tools/fakecontabo -server 101=192.0.2.1 -server 102=192.0.2.2
//
// It is a test tool. It must not get into a release image.
package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/fakeapi"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8080", "where to answer like Contabo")
	control := flag.String("control", "127.0.0.1:8081", "where to take orders from a test; it has no login")
	servers := map[int64]string{}
	flag.Func("server", "a server as id=IPv4 address; can be repeated", func(text string) error {
		id, address, err := parseServer(text)
		if err != nil {
			return err
		}
		servers[id] = address
		return nil
	})
	flag.Parse()

	fake, err := fakeapi.New(fakeapi.Options{Report: func(problem string) { log.Printf("does not match Contabo's description: %s", problem) }})
	if err != nil {
		log.Fatal(err)
	}
	for id, address := range servers {
		fake.AddInstance(id, address)
	}

	fmt.Fprintf(os.Stderr, "Contabo's API: http://%s\nlogin:         http://%s%s\n", *listen, *listen, fakeapi.TokenPath)
	fmt.Fprintf(os.Stderr, "client-id %s, client-secret %s, api-user %s, api-password %s\n",
		fakeapi.ClientID, fakeapi.ClientSecret, fakeapi.APIUser, fakeapi.APIPassword)
	fmt.Fprintf(os.Stderr, "control:       http://%s\n", *control)

	failed := make(chan error)
	for address, handler := range map[string]http.Handler{*listen: fake, *control: controls(fake)} {
		server := &http.Server{Addr: address, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
		go func() { failed <- server.ListenAndServe() }()
	}
	log.Fatal(<-failed)
}

func parseServer(text string) (int64, string, error) {
	number, address, _ := strings.Cut(text, "=")
	id, err := strconv.ParseInt(number, 10, 64)
	if err != nil || id <= 0 {
		return 0, "", fmt.Errorf("%q is not a server id", number)
	}
	if ip, err := netip.ParseAddr(address); err != nil || !ip.Is4() {
		return 0, "", errors.New("write a server as id=IPv4 address, for example 101=192.0.2.1")
	}
	return id, address, nil
}

package power

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
)

// The files FromFiles reads, which are the keys of the Kubernetes Secret.
const (
	FileClientID     = "client-id"
	FileClientSecret = "client-secret"
	FileAPIUser      = "api-user"
	FileAPIPassword  = "api-password"
)

// FromFiles is Contabo with a login that is read from a directory again before
// every call, so that a changed Secret needs no restart. Files that are missing
// or empty make a call fail like any other trouble with Contabo.
//
// It also keeps the login out of every text it returns, because these end up in
// logs and events.
type FromFiles struct {
	Dir     string
	Options contabo.Options // everything but the credentials
	Now     func() time.Time
	Timeout time.Duration

	mu     sync.Mutex
	used   contabo.Credentials
	client contabo.ClientWithResponsesInterface
}

func (f *FromFiles) Status(ctx context.Context, server fence.Server) fence.PowerReport {
	backend, login, err := f.open()
	if err != nil {
		return fence.PowerReport{At: backend.now(), State: fence.PowerNoAnswer, Detail: err.Error(), Refused: true}
	}
	report := backend.Status(ctx, server)
	report.Detail = WithoutSecrets(report.Detail, login)
	return report
}

func (f *FromFiles) Stop(ctx context.Context, server fence.Server) error {
	backend, login, err := f.open()
	if err != nil {
		return err
	}
	if err := backend.Stop(ctx, server); err != nil {
		return errors.New(WithoutSecrets(err.Error(), login))
	}
	return nil
}

// open returns a backend with the login as it is on disk. The client, and with
// it Contabo's token, is kept until the login changes.
func (f *FromFiles) open() (*Contabo, contabo.Credentials, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	backend := &Contabo{Now: f.Now, Timeout: f.Timeout}
	login, err := ReadLogin(f.Dir)
	if err != nil {
		return backend, login, err
	}
	if f.client == nil || login != f.used {
		options := f.Options
		options.Credentials = login
		client, err := contabo.New(options)
		if err != nil {
			return backend, login, err
		}
		f.client, f.used = client, login
	}
	backend.Client = f.client
	return backend, login, nil
}

// ReadLogin fails when a file is missing or empty.
func ReadLogin(dir string) (contabo.Credentials, error) {
	var c contabo.Credentials
	// Kubernetes replaces a mounted Secret by pointing the link ..data at
	// another directory. Following it once keeps old and new values from being
	// mixed.
	if now, err := filepath.EvalSymlinks(filepath.Join(dir, "..data")); err == nil {
		dir = now
	}
	for _, one := range []struct {
		name string
		into *string
	}{
		{FileClientID, &c.ClientID},
		{FileClientSecret, &c.ClientSecret},
		{FileAPIUser, &c.Username},
		{FileAPIPassword, &c.Password},
	} {
		text, err := os.ReadFile(filepath.Join(dir, one.name))
		if err != nil {
			return c, fmt.Errorf("the Contabo login cannot be read: %w", err)
		}
		// Files written by hand usually end with a line break.
		if *one.into = strings.TrimSpace(string(text)); *one.into == "" {
			return c, fmt.Errorf("the Contabo login is incomplete: %s is empty", one.name)
		}
	}
	return c, nil
}

var bearer = regexp.MustCompile(`(?i)bearer\s+\S+`)

// WithoutSecrets takes a login and tokens out of a text for logs and events.
func WithoutSecrets(text string, login contabo.Credentials) string {
	for _, secret := range []string{login.Password, login.ClientSecret, login.Username, login.ClientID} {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[removed]")
		}
	}
	return bearer.ReplaceAllString(text, "[removed]")
}

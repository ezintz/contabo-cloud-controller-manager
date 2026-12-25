package power_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/contabo"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fakeapi"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/fence"
	"github.com/ezintz/contabo-cloud-controller-manager/internal/power"
)

// mountedSecret writes the login the way the kubelet does: files that are links
// through ..data into a directory that is replaced as a whole.
func mountedSecret(t *testing.T, dir string, generation int, password string) {
	t.Helper()
	data := filepath.Join(dir, fmt.Sprintf("..generation-%d", generation))
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Mkdir(data, 0o700))
	for name, value := range map[string]string{
		power.FileClientID: fakeapi.ClientID, power.FileClientSecret: fakeapi.ClientSecret,
		power.FileAPIUser: fakeapi.APIUser + "\n", power.FileAPIPassword: password,
	} {
		must(os.WriteFile(filepath.Join(data, name), []byte(value), 0o600))
		_ = os.Symlink(filepath.Join("..data", name), filepath.Join(dir, name))
	}
	link := filepath.Join(dir, "..new")
	must(os.Symlink(filepath.Base(data), link))
	must(os.Rename(link, filepath.Join(dir, "..data")))
}

func TestCredentialsChangedOnDisk(t *testing.T) {
	fake, err := fakeapi.New(fakeapi.Options{Report: func(problem string) { t.Error(problem) }})
	if err != nil {
		t.Fatal(err)
	}
	fake.AddInstance(server.InstanceID, server.Address.String())
	web := httptest.NewServer(fake)
	defer web.Close()
	dir := t.TempDir()
	backend := &power.FromFiles{Dir: dir, Timeout: 5 * time.Second,
		Options: contabo.Options{BaseURL: web.URL, TokenURL: web.URL + fakeapi.TokenPath}}
	ctx := context.Background()

	if got := backend.Status(ctx, server); got.State != fence.PowerNoAnswer || got.At.IsZero() || !strings.Contains(got.Detail, "cannot be read") {
		t.Errorf("without files: %+v", got)
	}

	mountedSecret(t, dir, 1, "an-old-password")
	got := backend.Status(ctx, server)
	if got.State != fence.PowerNoAnswer || !got.Refused || !strings.Contains(got.Detail, "login refused") || strings.Contains(got.Detail, "an-old-password") {
		t.Errorf("with a wrong password: %+v", got)
	}
	if err := backend.Stop(ctx, server); err == nil || fake.Calls("stop") != 0 {
		t.Errorf("with a wrong password: stop said %v", err)
	}

	mountedSecret(t, dir, 2, fakeapi.APIPassword)
	for range 3 {
		if got := backend.Status(ctx, server); got.State != fence.PowerRunning {
			t.Errorf("with the right password: %+v", got)
		}
	}
	if err := backend.Stop(ctx, server); err != nil {
		t.Error(err)
	}
	// Two refused ones and one that is kept as long as the files stay the same.
	if logins := fake.Calls("login"); logins != 3 {
		t.Errorf("%d logins, want 3", logins)
	}

	mountedSecret(t, dir, 3, "")
	if got := backend.Status(ctx, server); got.State != fence.PowerNoAnswer || !strings.Contains(got.Detail, "api-password is empty") {
		t.Errorf("with an empty password: %+v", got)
	}
}

// An answer that repeats what was sent, as a badly set up proxy may do.
func TestSecretsAreTakenOutOfAnswers(t *testing.T) {
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == fakeapi.TokenPath {
			fmt.Fprint(w, `{"access_token":"the-token","expires_in":300}`)
			return
		}
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, "refused: Authorization: %s, user %s, password %s", r.Header.Get("Authorization"), fakeapi.APIUser, fakeapi.APIPassword)
	}))
	defer web.Close()
	dir := t.TempDir()
	mountedSecret(t, dir, 1, fakeapi.APIPassword)
	backend := &power.FromFiles{Dir: dir, Options: contabo.Options{BaseURL: web.URL, TokenURL: web.URL + fakeapi.TokenPath}}
	texts := backend.Status(context.Background(), server).Detail
	if err := backend.Stop(context.Background(), server); err != nil {
		texts += err.Error()
	}
	if !strings.Contains(texts, "refused") {
		t.Errorf("the reason is gone: %s", texts)
	}
	for _, secret := range []string{"the-token", fakeapi.APIUser, fakeapi.APIPassword, fakeapi.ClientSecret} {
		if strings.Contains(texts, secret) {
			t.Errorf("%q is in %q", secret, texts)
		}
	}
}

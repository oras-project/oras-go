/*
Copyright The ORAS Authors.
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/oras-project/oras-go/v3/registry/remote/credentials"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
)

// testAuth is an auths entry for "podman:pass".
const testAuth = `{"auth":"cG9kbWFuOnBhc3M="}`

// newSourceOrderStore writes the given files and returns a store in the default
// order, with the paths of the auth.json files.
func newSourceOrderStore(t *testing.T, docker string, auths ...string) (credentials.Store, []string) {
	t.Helper()
	load := func(name, body string) *Config {
		path := filepath.Join(t.TempDir(), name)
		writeFile(t, path, body)
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	configs := &Configs{}
	if docker != "" {
		configs.DockerConfig = load("config.json", docker)
	}
	var paths []string
	for _, body := range auths {
		cfg := load("auth.json", body)
		configs.ContainersAuthConfigs = append(configs.ContainersAuthConfigs, cfg)
		paths = append(paths, cfg.Path())
	}
	store, err := configs.CredentialStore(credentials.StoreOptions{AllowPlaintextPut: true, IgnoreDefaultNativeStore: true})
	if err != nil {
		t.Fatal(err)
	}
	return store, paths
}

func TestConfigs_CredentialStore_SourceOrder_LogoutRemaining(t *testing.T) {
	const host = "reg.example.com"
	entry := func(keys ...string) string {
		var entries []string
		for _, key := range keys {
			entries = append(entries, `"`+key+`":`+testAuth)
		}
		return `{"auths":{` + strings.Join(entries, ",") + `}}`
	}
	tests := []struct {
		name     string
		docker   string
		auths    []string
		resource properties.Resource
		// remain lists the indexes of the auth.json files to be reported.
		remain []int
	}{
		{"in both files", entry(host), []string{entry(host)}, properties.Resource{Registry: host}, []int{0}},
		{"only in auth.json", entry(), []string{entry(host)}, properties.Resource{Registry: host}, []int{0}},
		{"only in docker config", entry(host), []string{entry()}, properties.Resource{Registry: host}, nil},
		{"namespace in both files", entry(host + "/ns"), []string{entry(host + "/ns")}, properties.Resource{Registry: host, Path: "ns"}, []int{0}},
		{"parent only", entry(host + "/ns"), []string{entry(host)}, properties.Resource{Registry: host, Path: "ns"}, nil},
		{"child only", entry(host), []string{entry(host + "/ns")}, properties.Resource{Registry: host}, nil},
		{"unused legacy key", entry(host), []string{entry("https://" + host)}, properties.Resource{Registry: host}, nil},
		{"docker hub as docker.io", entry(), []string{entry("docker.io")}, properties.Resource{Registry: "docker.io"}, []int{0}},
		{"docker hub as server address", entry(), []string{entry("https://index.docker.io/v1/")}, properties.Resource{Registry: "docker.io"}, []int{0}},
		{"docker hub namespace only", entry(), []string{entry("docker.io/library")}, properties.Resource{Registry: "docker.io"}, nil},
		{"second auth.json", entry(host), []string{entry(), entry(host)}, properties.Resource{Registry: host}, []int{1}},
		{"every auth.json", entry(host), []string{entry(host), entry(host)}, properties.Resource{Registry: host}, []int{0, 1}},
		{"no docker config", "", []string{entry(host), entry()}, properties.Resource{Registry: host}, nil},
		{"no docker config, second auth.json", "", []string{entry(host), entry(host)}, properties.Resource{Registry: host}, []int{1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, paths := newSourceOrderStore(t, tt.docker, tt.auths...)
			err := remote.Logout(context.Background(), store, tt.resource)
			if got, want := errors.Is(err, credentials.ErrCredentialsRemain), len(tt.remain) > 0; got != want {
				t.Fatalf("Logout() error = %v, want ErrCredentialsRemain = %v", err, want)
			}
			if len(tt.remain) == 0 {
				if err != nil {
					t.Fatalf("Logout() error = %v, want nil", err)
				}
				return
			}
			for i, path := range paths {
				want := false
				for _, r := range tt.remain {
					want = want || r == i
				}
				if got := strings.Contains(err.Error(), path); got != want {
					t.Errorf("Logout() error = %v, names auth.json %d = %v, want %v", err, i, got, want)
				}
				if !want {
					continue
				}
				body, readErr := os.ReadFile(path)
				if readErr != nil {
					t.Fatal(readErr)
				}
				if string(body) != tt.auths[i] {
					t.Errorf("Logout() changed auth.json %d to %s", i, body)
				}
			}
			for _, secret := range []string{"podman", "cG9kbWFuOnBhc3M="} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("Logout() error = %v, contains %q", err, secret)
				}
			}
		})
	}
}

func TestConfigs_CredentialStore_SourceOrder_LogoutHelper(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test credential helpers are shell scripts")
	}
	const host = "reg.example.com"
	dir := t.TempDir()
	saved := filepath.Join(dir, "saved")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEST_HELPER_SAVED", saved)
	// The shared helper holds one credential until it is erased.
	shared := `#!/bin/sh
cat >/dev/null
case "$1" in
get)
	if [ -f "$TEST_HELPER_SAVED" ]; then
		echo '{"ServerURL":"reg.example.com","Username":"user","Secret":"pass"}'
	else
		echo "credentials not found in native keychain"
		exit 1
	fi ;;
erase) rm -f "$TEST_HELPER_SAVED" ;;
esac
`
	failing := "#!/bin/sh\ncat >/dev/null\necho 'helper is broken'\nexit 1\n"
	for name, script := range map[string]string{"oras-test-shared": shared, "oras-test-failing": failing} {
		if err := os.WriteFile(filepath.Join(dir, "docker-credential-"+name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	resource := properties.Resource{Registry: host}

	t.Run("shared helper", func(t *testing.T) {
		writeFile(t, saved, "")
		body := `{"credsStore":"oras-test-shared"}`
		store, _ := newSourceOrderStore(t, body, body)
		if err := remote.Logout(context.Background(), store, resource); err != nil {
			t.Fatalf("Logout() error = %v, want nil", err)
		}
		if _, err := os.Stat(saved); !os.IsNotExist(err) {
			t.Errorf("Logout() left the credential in the helper: %v", err)
		}
	})

	t.Run("failing helper in auth.json", func(t *testing.T) {
		store, paths := newSourceOrderStore(t, `{"auths":{"`+host+`":`+testAuth+`}}`, `{"credHelpers":{"`+host+`":"oras-test-failing"}}`)
		err := remote.Logout(context.Background(), store, resource)
		if err == nil || errors.Is(err, credentials.ErrCredentialsRemain) {
			t.Fatalf("Logout() error = %v, want a helper error", err)
		}
		if !strings.Contains(err.Error(), paths[0]) {
			t.Errorf("Logout() error = %v, want it to name %s", err, paths[0])
		}
	})

	t.Run("failing helper in docker config", func(t *testing.T) {
		store, _ := newSourceOrderStore(t, `{"credHelpers":{"`+host+`":"oras-test-failing"}}`, `{"auths":{"`+host+`":`+testAuth+`}}`)
		err := remote.Logout(context.Background(), store, resource)
		if err == nil || errors.Is(err, credentials.ErrCredentialsRemain) {
			t.Fatalf("Logout() error = %v, want the delete error", err)
		}
	})
}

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

package credentials

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/oras-project/oras-go/v3/registry/remote/internal/configfile"
	"github.com/oras-project/oras-go/v3/registry/remote/internal/configtest"
)

// Interface assertions
var (
	_ Store            = (*DynamicStore)(nil)
	_ Store            = (*storeWithFallbacks)(nil)
	_ NamespaceMatcher = (*DynamicStore)(nil)
	_ NamespaceMatcher = (*storeWithFallbacks)(nil)
	_ NamespaceMatcher = (*FileStore)(nil)
)

// testStore implements the Store interface, used for testing purpose.
type testStore struct {
	storage map[string]Credential
}

func (t *testStore) Get(ctx context.Context, serverAddress string) (Credential, error) {
	return t.storage[serverAddress], nil
}

func (t *testStore) Put(ctx context.Context, serverAddress string, cred Credential) error {
	if len(t.storage) == 0 {
		t.storage = make(map[string]Credential)
	}
	t.storage[serverAddress] = cred
	return nil
}

func (t *testStore) Delete(ctx context.Context, serverAddress string) error {
	delete(t.storage, serverAddress)
	return nil
}

type badStore struct{}

type contextErrorStore struct{ Store }

func (contextErrorStore) Get(ctx context.Context, _ string) (Credential, error) {
	return EmptyCredential, ctx.Err()
}

var errBadStore = errors.New("bad store!")

// Get retrieves credentials from the store for the given server address.
func (s *badStore) Get(ctx context.Context, serverAddress string) (Credential, error) {
	return EmptyCredential, errBadStore
}

// Put saves credentials into the store for the given server address.
func (s *badStore) Put(ctx context.Context, serverAddress string, cred Credential) error {
	return errBadStore
}

// Delete removes credentials from the store for the given server address.
func (s *badStore) Delete(ctx context.Context, serverAddress string) error {
	return errBadStore
}

func Test_DynamicStore_IsAuthConfigured(t *testing.T) {
	tempDir := t.TempDir()

	tests := []struct {
		name             string
		fileName         string
		shouldCreateFile bool
		cfg              configtest.Config
		want             bool
	}{
		{
			name:             "not existing file",
			fileName:         "config.json",
			shouldCreateFile: false,
			cfg:              configtest.Config{},
			want:             false,
		},
		{
			name:             "no auth",
			fileName:         "config.json",
			shouldCreateFile: true,
			cfg: configtest.Config{
				SomeConfigField: 123,
			},
			want: false,
		},
		{
			name:             "empty auths exist",
			fileName:         "empty_auths.json",
			shouldCreateFile: true,
			cfg: configtest.Config{
				AuthConfigs: map[string]configtest.AuthConfig{},
			},
			want: false,
		},
		{
			name:             "auths exist, but no credential",
			fileName:         "no_cred_auths.json",
			shouldCreateFile: true,
			cfg: configtest.Config{
				AuthConfigs: map[string]configtest.AuthConfig{
					"test.example.com": {},
				},
			},
			want: true,
		},
		{
			name:             "auths exist",
			fileName:         "auths.json",
			shouldCreateFile: true,
			cfg: configtest.Config{
				AuthConfigs: map[string]configtest.AuthConfig{
					"test.example.com": {
						Auth: "dXNlcm5hbWU6cGFzc3dvcmQ=",
					},
				},
			},
			want: true,
		},
		{
			name:             "credsStore exists",
			fileName:         "credsStore.json",
			shouldCreateFile: true,
			cfg: configtest.Config{
				CredentialsStore: "teststore",
			},
			want: true,
		},
		{
			name:             "empty credHelpers exist",
			fileName:         "empty_credsStore.json",
			shouldCreateFile: true,
			cfg: configtest.Config{
				CredentialHelpers: map[string]string{},
			},
			want: false,
		},
		{
			name:             "credHelpers exist",
			fileName:         "credsStore.json",
			shouldCreateFile: true,
			cfg: configtest.Config{
				CredentialHelpers: map[string]string{
					"test.example.com": "testhelper",
				},
			},
			want: true,
		},
		{
			name:             "all exist",
			fileName:         "credsStore.json",
			shouldCreateFile: true,
			cfg: configtest.Config{
				SomeConfigField: 123,
				AuthConfigs: map[string]configtest.AuthConfig{
					"test.example.com": {},
				},
				CredentialsStore: "teststore",
				CredentialHelpers: map[string]string{
					"test.example.com": "testhelper",
				},
			},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// prepare test content
			configPath := filepath.Join(tempDir, tt.fileName)
			if tt.shouldCreateFile {
				jsonStr, err := json.Marshal(tt.cfg)
				if err != nil {
					t.Fatalf("failed to marshal config: %v", err)
				}
				if err := os.WriteFile(configPath, jsonStr, 0666); err != nil {
					t.Fatalf("failed to write config file: %v", err)
				}
			}

			ds, err := NewStore(configPath, StoreOptions{})
			if err != nil {
				t.Fatal("newStore() error =", err)
			}
			if got := ds.IsAuthConfigured(); got != tt.want {
				t.Errorf("DynamicStore.IsAuthConfigured() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_DynamicStore_authConfigured(t *testing.T) {
	// prepare test content
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "auth_configured.json")
	config := configtest.Config{
		AuthConfigs: map[string]configtest.AuthConfig{
			"xxx": {},
		},
		SomeConfigField: 123,
	}
	jsonStr, err := json.Marshal(config)
	if err != nil {
		t.Fatalf("failed to marshal config: %v", err)
	}
	if err := os.WriteFile(configPath, jsonStr, 0666); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}

	ds, err := NewStore(configPath, StoreOptions{AllowPlaintextPut: true})
	if err != nil {
		t.Fatal("NewStore() error =", err)
	}

	// test IsAuthConfigured
	authConfigured := ds.IsAuthConfigured()
	if want := true; authConfigured != want {
		t.Errorf("DynamicStore.IsAuthConfigured() = %v, want %v", authConfigured, want)
	}

	serverAddr := "test.example.com"
	cred := Credential{
		Username: "username",
		Password: "password",
	}
	ctx := context.Background()

	// test put
	if err := ds.Put(ctx, serverAddr, cred); err != nil {
		t.Fatal("DynamicStore.Get() error =", err)
	}
	// Put() should not set detected store back to config
	if got := ds.detectedCredsStore; got != "" {
		t.Errorf("ds.detectedCredsStore = %v, want empty", got)
	}
	if got := ds.config.CredentialsStore(); got != "" {
		t.Errorf("ds.config.CredentialsStore() = %v, want empty", got)
	}

	// test get
	got, err := ds.Get(ctx, serverAddr)
	if err != nil {
		t.Fatal("DynamicStore.Get() error =", err)
	}
	if want := cred; got != want {
		t.Errorf("DynamicStore.Get() = %v, want %v", got, want)
	}

	// test delete
	err = ds.Delete(ctx, serverAddr)
	if err != nil {
		t.Fatal("DynamicStore.Delete() error =", err)
	}

	// verify delete
	got, err = ds.Get(ctx, serverAddr)
	if err != nil {
		t.Fatal("DynamicStore.Get() error =", err)
	}
	if want := EmptyCredential; got != want {
		t.Errorf("DynamicStore.Get() = %v, want %v", got, want)
	}
}

func Test_DynamicStore_authConfigured_IgnoreDefaultNativeStore(t *testing.T) {
	// prepare test content
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "auth_configured.json")
	config := configtest.Config{
		AuthConfigs: map[string]configtest.AuthConfig{
			"xxx": {},
		},
		SomeConfigField: 123,
	}
	jsonStr, err := json.Marshal(config)
	if err != nil {
		t.Fatalf("failed to marshal config: %v", err)
	}
	if err := os.WriteFile(configPath, jsonStr, 0666); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}

	opts := StoreOptions{
		AllowPlaintextPut:        true,
		IgnoreDefaultNativeStore: true,
	}
	ds, err := NewStore(configPath, opts)
	if err != nil {
		t.Fatal("NewStore() error =", err)
	}

	// test IsAuthConfigured
	authConfigured := ds.IsAuthConfigured()
	if want := true; authConfigured != want {
		t.Errorf("DynamicStore.IsAuthConfigured() = %v, want %v", authConfigured, want)
	}

	serverAddr := "test.example.com"
	cred := Credential{
		Username: "username",
		Password: "password",
	}
	ctx := context.Background()

	// test put
	if err := ds.Put(ctx, serverAddr, cred); err != nil {
		t.Fatal("DynamicStore.Get() error =", err)
	}
	// Put() should not set detected store back to config
	if got := ds.detectedCredsStore; got != "" {
		t.Errorf("ds.detectedCredsStore = %v, want empty", got)
	}
	if got := ds.config.CredentialsStore(); got != "" {
		t.Errorf("ds.config.CredentialsStore() = %v, want empty", got)
	}

	// test get
	got, err := ds.Get(ctx, serverAddr)
	if err != nil {
		t.Fatal("DynamicStore.Get() error =", err)
	}
	if want := cred; got != want {
		t.Errorf("DynamicStore.Get() = %v, want %v", got, want)
	}

	// test delete
	err = ds.Delete(ctx, serverAddr)
	if err != nil {
		t.Fatal("DynamicStore.Delete() error =", err)
	}

	// verify delete
	got, err = ds.Get(ctx, serverAddr)
	if err != nil {
		t.Fatal("DynamicStore.Get() error =", err)
	}
	if want := EmptyCredential; got != want {
		t.Errorf("DynamicStore.Get() = %v, want %v", got, want)
	}
}

func Test_DynamicStore_noAuthConfigured_IgnoreDefaultNativeStore(t *testing.T) {
	// prepare test content
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "no_auth_configured.json")
	cfg := configtest.Config{
		SomeConfigField: 123,
	}
	jsonStr, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("failed to marshal config: %v", err)
	}
	if err := os.WriteFile(configPath, jsonStr, 0666); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}

	ds, err := NewStore(configPath, StoreOptions{
		AllowPlaintextPut:        true,
		IgnoreDefaultNativeStore: true,
	})
	if err != nil {
		t.Fatal("NewStore() error =", err)
	}

	// test IsAuthConfigured
	authConfigured := ds.IsAuthConfigured()
	if want := false; authConfigured != want {
		t.Errorf("DynamicStore.IsAuthConfigured() = %v, want %v", authConfigured, want)
	}

	serverAddr := "test.example.com"
	cred := Credential{
		Username: "username",
		Password: "password",
	}
	ctx := context.Background()

	// Get() should not set detected store back to config
	if _, err := ds.Get(ctx, serverAddr); err != nil {
		t.Fatal("DynamicStore.Get() error =", err)
	}

	// test put
	if err := ds.Put(ctx, serverAddr, cred); err != nil {
		t.Fatal("DynamicStore.Put() error =", err)
	}
	// Put() should not set detected store back to config
	if got := ds.detectedCredsStore; got != "" {
		t.Errorf("ds.detectedCredsStore = %v, want empty", got)
	}
	if got := ds.config.CredentialsStore(); got != "" {
		t.Errorf("ds.config.CredentialsStore() = %v, want empty", got)
	}

	// test get
	got, err := ds.Get(ctx, serverAddr)
	if err != nil {
		t.Fatal("DynamicStore.Get() error =", err)
	}
	if want := cred; got != want {
		t.Errorf("DynamicStore.Get() = %v, want %v", got, want)
	}

	// test delete
	err = ds.Delete(ctx, serverAddr)
	if err != nil {
		t.Fatal("DynamicStore.Delete() error =", err)
	}

	// verify delete
	got, err = ds.Get(ctx, serverAddr)
	if err != nil {
		t.Fatal("DynamicStore.Get() error =", err)
	}
	if want := EmptyCredential; got != want {
		t.Errorf("DynamicStore.Get() = %v, want %v", got, want)
	}
}

func Test_DynamicStore_noAuthConfigured(t *testing.T) {
	// prepare test content
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "no_auth_configured.json")
	cfg := configtest.Config{
		SomeConfigField: 123,
	}
	jsonStr, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("failed to marshal config: %v", err)
	}
	if err := os.WriteFile(configPath, jsonStr, 0666); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}

	ds, err := NewStore(configPath, StoreOptions{AllowPlaintextPut: true})
	if err != nil {
		t.Fatal("NewStore() error =", err)
	}

	// test IsAuthConfigured
	authConfigured := ds.IsAuthConfigured()
	if want := false; authConfigured != want {
		t.Errorf("DynamicStore.IsAuthConfigured() = %v, want %v", authConfigured, want)
	}

	serverAddr := "test.example.com"
	cred := Credential{
		Username: "username",
		Password: "password",
	}
	ctx := context.Background()

	// Get() should set detectedCredsStore only, but should not save it back to config
	if _, err := ds.Get(ctx, serverAddr); err != nil {
		t.Fatal("DynamicStore.Get() error =", err)
	}
	if defaultStore := getDefaultHelperSuffix(); defaultStore != "" {
		if got := ds.detectedCredsStore; got != defaultStore {
			t.Errorf("ds.detectedCredsStore = %v, want %v", got, defaultStore)
		}
	}
	if got := ds.config.CredentialsStore(); got != "" {
		t.Errorf("ds.config.CredentialsStore() = %v, want empty", got)
	}

	// test put
	if err := ds.Put(ctx, serverAddr, cred); err != nil {
		t.Fatal("DynamicStore.Put() error =", err)
	}

	// Put() must not write the detected store back to the config file. The
	// detected value governs this store's own behaviour only; persisting it
	// would edit a file shared with the Docker CLI and change its behaviour
	// too, as a side effect of saving one credential.
	if got := ds.config.CredentialsStore(); got != "" {
		t.Errorf("ds.config.CredentialsStore() = %v, want empty (Put must not persist the detected store)", got)
	}
	configAfter, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("failed to read config file: %v", err)
	}
	if bytes.Contains(configAfter, []byte("credsStore")) {
		t.Errorf("config file gained a credsStore entry after Put: %s", configAfter)
	}

	// test get
	got, err := ds.Get(ctx, serverAddr)
	if err != nil {
		t.Fatal("DynamicStore.Get() error =", err)
	}
	if want := cred; got != want {
		t.Errorf("DynamicStore.Get() = %v, want %v", got, want)
	}

	// test delete
	err = ds.Delete(ctx, serverAddr)
	if err != nil {
		t.Fatal("DynamicStore.Delete() error =", err)
	}

	// verify delete
	got, err = ds.Get(ctx, serverAddr)
	if err != nil {
		t.Fatal("DynamicStore.Get() error =", err)
	}
	if want := EmptyCredential; got != want {
		t.Errorf("DynamicStore.Get() = %v, want %v", got, want)
	}
}

func Test_DynamicStore_fileStore_AllowPlainTextPut(t *testing.T) {
	// prepare test content
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.json")
	serverAddr := "newtest.example.com"
	cred := Credential{
		Username: "username",
		Password: "password",
	}
	ctx := context.Background()

	cfg := configtest.Config{
		AuthConfigs: map[string]configtest.AuthConfig{
			"test.example.com": {},
		},
		SomeConfigField: 123,
	}
	jsonStr, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("failed to marshal config: %v", err)
	}
	if err := os.WriteFile(configPath, jsonStr, 0666); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}

	// test default option
	ds, err := NewStore(configPath, StoreOptions{})
	if err != nil {
		t.Fatal("NewStore() error =", err)
	}
	err = ds.Put(ctx, serverAddr, cred)
	if wantErr := ErrPlaintextPutDisabled; !errors.Is(err, wantErr) {
		t.Errorf("DynamicStore.Put() error = %v, wantErr %v", err, wantErr)
	}

	// test AllowPlainTextPut = true
	ds, err = NewStore(configPath, StoreOptions{AllowPlaintextPut: true})
	if err != nil {
		t.Fatal("NewStore() error =", err)
	}
	if err := ds.Put(ctx, serverAddr, cred); err != nil {
		t.Error("DynamicStore.Put() error =", err)
	}

	// verify config file
	configFile, err := os.Open(configPath)
	if err != nil {
		t.Fatalf("failed to open config file: %v", err)
	}
	defer configFile.Close()
	var gotCfg configtest.Config
	if err := json.NewDecoder(configFile).Decode(&gotCfg); err != nil {
		t.Fatalf("failed to decode config file: %v", err)
	}
	wantCfg := configtest.Config{
		AuthConfigs: map[string]configtest.AuthConfig{
			"test.example.com": {},
			serverAddr: {
				Auth: "dXNlcm5hbWU6cGFzc3dvcmQ=",
			},
		},
		SomeConfigField: cfg.SomeConfigField,
	}
	if !reflect.DeepEqual(gotCfg, wantCfg) {
		t.Errorf("Decoded config = %v, want %v", gotCfg, wantCfg)
	}
}

func Test_DynamicStore_Delete_nativeStore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake credential helper is a shell script")
	}
	const (
		serverAddr    = "test.example.com"
		otherAddr     = "other.example.com"
		auth          = "dXNlcjpwYXNz"
		erase         = "#!/bin/sh\ncat >/dev/null\n"
		eraseFails    = "#!/bin/sh\ncat >/dev/null\necho 'erase failed'\nexit 1\n"
		eraseNotFound = "#!/bin/sh\ncat >/dev/null\necho 'credentials not found in native keychain'\nexit 1\n"
	)
	tests := []struct {
		name          string
		helper        string
		cfg           configtest.Config
		wantErr       bool
		wantCfg       configtest.Config
		wantUnchanged bool
	}{
		{
			name:   "credsStore removes the plain-text entry",
			helper: erase,
			cfg: configtest.Config{
				AuthConfigs: map[string]configtest.AuthConfig{
					serverAddr: {Auth: auth},
					otherAddr:  {Auth: auth},
				},
				CredentialsStore: "teststore",
				SomeConfigField:  123,
			},
			wantCfg: configtest.Config{
				AuthConfigs:      map[string]configtest.AuthConfig{otherAddr: {Auth: auth}},
				CredentialsStore: "teststore",
				SomeConfigField:  123,
			},
		},
		{
			name:   "credHelpers removes the plain-text entry",
			helper: erase,
			cfg: configtest.Config{
				AuthConfigs:       map[string]configtest.AuthConfig{serverAddr: {Auth: auth}},
				CredentialHelpers: map[string]string{serverAddr: "teststore"},
			},
			wantCfg: configtest.Config{
				AuthConfigs:       map[string]configtest.AuthConfig{},
				CredentialHelpers: map[string]string{serverAddr: "teststore"},
			},
		},
		{
			name:   "no plain-text entry leaves the file as is",
			helper: erase,
			cfg: configtest.Config{
				AuthConfigs:      map[string]configtest.AuthConfig{otherAddr: {Auth: auth}},
				CredentialsStore: "teststore",
			},
			wantUnchanged: true,
		},
		{
			name:   "failed helper keeps the plain-text entry",
			helper: eraseFails,
			cfg: configtest.Config{
				AuthConfigs:      map[string]configtest.AuthConfig{serverAddr: {Auth: auth}},
				CredentialsStore: "teststore",
			},
			wantErr:       true,
			wantUnchanged: true,
		},
		{
			name:   "native miss still clears plaintext auth",
			helper: eraseNotFound,
			cfg: configtest.Config{
				AuthConfigs:      map[string]configtest.AuthConfig{serverAddr: {Auth: auth}},
				CredentialsStore: "teststore",
			},
			wantCfg: configtest.Config{
				AuthConfigs:      map[string]configtest.AuthConfig{},
				CredentialsStore: "teststore",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			binDir := t.TempDir()
			helperPath := filepath.Join(binDir, "docker-credential-teststore")
			if err := os.WriteFile(helperPath, []byte(tt.helper), 0700); err != nil {
				t.Fatalf("failed to write credential helper: %v", err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			configPath := filepath.Join(t.TempDir(), "config.json")
			jsonStr, err := json.Marshal(tt.cfg)
			if err != nil {
				t.Fatalf("failed to marshal config: %v", err)
			}
			if err := os.WriteFile(configPath, jsonStr, 0666); err != nil {
				t.Fatalf("failed to write config file: %v", err)
			}
			ds, err := NewStore(configPath, StoreOptions{})
			if err != nil {
				t.Fatal("NewStore() error =", err)
			}

			err = ds.Delete(context.Background(), serverAddr)
			if (err != nil) != tt.wantErr {
				t.Errorf("DynamicStore.Delete() error = %v, wantErr %v", err, tt.wantErr)
			}

			gotBytes, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatalf("failed to read config file: %v", err)
			}
			if tt.wantUnchanged {
				if !bytes.Equal(gotBytes, jsonStr) {
					t.Errorf("config file = %s, want it unchanged: %s", gotBytes, jsonStr)
				}
				return
			}
			var gotCfg configtest.Config
			if err := json.Unmarshal(gotBytes, &gotCfg); err != nil {
				t.Fatalf("failed to decode config file: %v", err)
			}
			if !reflect.DeepEqual(gotCfg, tt.wantCfg) {
				t.Errorf("Decoded config = %v, want %v", gotCfg, tt.wantCfg)
			}
		})
	}
}

func Test_DynamicStore_Delete_dockerHub(t *testing.T) {
	const (
		serverAddr = "https://index.docker.io/v1/"
		otherAddr  = "docker.io/library"
		auth       = "dXNlcjpwYXNz"
	)
	tests := []struct {
		name         string
		hierarchical bool
		credsStore   string
		wantAuths    map[string]configtest.AuthConfig
	}{
		{
			name:         "hierarchical removes docker.io",
			hierarchical: true,
			wantAuths:    map[string]configtest.AuthConfig{otherAddr: {Auth: auth}},
		},
		{
			name:         "hierarchical with credsStore removes docker.io",
			hierarchical: true,
			credsStore:   "teststore",
			wantAuths:    map[string]configtest.AuthConfig{otherAddr: {Auth: auth}},
		},
		{
			name:      "not hierarchical keeps docker.io",
			wantAuths: map[string]configtest.AuthConfig{"docker.io": {Auth: auth}, otherAddr: {Auth: auth}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.credsStore != "" {
				if runtime.GOOS == "windows" {
					t.Skip("the fake credential helper is a shell script")
				}
				binDir := t.TempDir()
				helperPath := filepath.Join(binDir, "docker-credential-"+tt.credsStore)
				if err := os.WriteFile(helperPath, []byte("#!/bin/sh\ncat >/dev/null\n"), 0700); err != nil {
					t.Fatalf("failed to write credential helper: %v", err)
				}
				t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			}

			configPath := filepath.Join(t.TempDir(), "auth.json")
			jsonStr, err := json.Marshal(configtest.Config{
				AuthConfigs: map[string]configtest.AuthConfig{
					serverAddr:  {Auth: auth},
					"docker.io": {Auth: auth},
					otherAddr:   {Auth: auth},
				},
				CredentialsStore: tt.credsStore,
			})
			if err != nil {
				t.Fatalf("failed to marshal config: %v", err)
			}
			if err := os.WriteFile(configPath, jsonStr, 0666); err != nil {
				t.Fatalf("failed to write config file: %v", err)
			}
			ds, err := NewStore(configPath, StoreOptions{Hierarchical: tt.hierarchical})
			if err != nil {
				t.Fatal("NewStore() error =", err)
			}

			if err := ds.Delete(context.Background(), serverAddr); err != nil {
				t.Fatal("DynamicStore.Delete() error =", err)
			}

			gotBytes, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatalf("failed to read config file: %v", err)
			}
			var gotCfg configtest.Config
			if err := json.Unmarshal(gotBytes, &gotCfg); err != nil {
				t.Fatalf("failed to decode config file: %v", err)
			}
			if !reflect.DeepEqual(gotCfg.AuthConfigs, tt.wantAuths) {
				t.Errorf("auths = %v, want %v", gotCfg.AuthConfigs, tt.wantAuths)
			}
		})
	}
}

// failingDeleteConfig is a ConfigFile that allows only a number of deletions.
type failingDeleteConfig struct {
	ConfigFile
	allowed int
	err     error
}

func (c *failingDeleteConfig) DeleteAuthConfig(serverAddress string) error {
	if c.allowed == 0 {
		return c.err
	}
	c.allowed--
	return c.ConfigFile.DeleteAuthConfig(serverAddress)
}

func Test_FileStore_Delete_dockerHub_error(t *testing.T) {
	const serverAddr = "https://index.docker.io/v1/"
	ctx := context.Background()
	want := Credential{Username: "oras", Password: "pass"}
	for allowed := range 2 {
		t.Run(fmt.Sprintf("after %d deletions", allowed), func(t *testing.T) {
			cfg := configfile.NewConfig()
			fs := newFileStore(cfg)
			fs.Hierarchical = true
			if err := cfg.PutAuthConfig(serverAddr, NewAuthConfig("podman", "pass", "", "")); err != nil {
				t.Fatal("PutAuthConfig() error =", err)
			}
			if err := cfg.PutAuthConfig("docker.io", NewAuthConfig(want.Username, want.Password, "", "")); err != nil {
				t.Fatal("PutAuthConfig() error =", err)
			}

			wantErr := errors.New("save failed")
			fs.config = &failingDeleteConfig{ConfigFile: cfg, allowed: allowed, err: wantErr}
			if err := fs.Delete(ctx, serverAddr); !errors.Is(err, wantErr) {
				t.Errorf("FileStore.Delete() error = %v, want %v", err, wantErr)
			}
			if got, err := fs.Get(ctx, serverAddr); err != nil || got != want {
				t.Errorf("FileStore.Get() = %v, %v, want %v", got, err, want)
			}
		})
	}
}

func Test_FileStore_Get_dockerHub(t *testing.T) {
	const serverAddr = "https://index.docker.io/v1/"
	address := NewAuthConfig("address", "pass", "", "")
	alias := NewAuthConfig("alias", "pass", "", "")
	addressCred := Credential{Username: "address", Password: "pass"}
	aliasCred := Credential{Username: "alias", Password: "pass"}
	tests := []struct {
		name  string
		auths map[string]configfile.AuthConfig
		// want is the credential with Hierarchical set, wantExact without.
		want      Credential
		wantExact Credential
	}{
		{
			name:  "docker.io",
			auths: map[string]configfile.AuthConfig{"docker.io": alias},
			want:  aliasCred,
		},
		{
			name:  "docker.io with a scheme",
			auths: map[string]configfile.AuthConfig{"https://docker.io/": alias},
			want:  aliasCred,
		},
		{
			name:      "server address",
			auths:     map[string]configfile.AuthConfig{serverAddr: address},
			want:      addressCred,
			wantExact: addressCred,
		},
		{
			name:      "docker.io wins over server address",
			auths:     map[string]configfile.AuthConfig{serverAddr: address, "docker.io": alias},
			want:      aliasCred,
			wantExact: addressCred,
		},
		{
			name:      "empty docker.io falls back to server address",
			auths:     map[string]configfile.AuthConfig{serverAddr: address, "docker.io": {}},
			want:      addressCred,
			wantExact: addressCred,
		},
		{
			name:  "parent of the server address",
			auths: map[string]configfile.AuthConfig{"https://index.docker.io": address},
			want:  addressCred,
		},
		{
			name:  "docker.io namespace does not match",
			auths: map[string]configfile.AuthConfig{"docker.io/library": alias},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := configfile.NewConfig()
			for addr, authCfg := range tt.auths {
				if err := cfg.SetAuthConfig(addr, authCfg); err != nil {
					t.Fatal("SetAuthConfig() error =", err)
				}
			}
			fs := newFileStore(cfg)
			for hierarchical, want := range map[bool]Credential{true: tt.want, false: tt.wantExact} {
				fs.Hierarchical = hierarchical
				got, err := fs.Get(context.Background(), serverAddr)
				if err != nil {
					t.Fatalf("FileStore.Get() with Hierarchical = %v error = %v", hierarchical, err)
				}
				if got != want {
					t.Errorf("FileStore.Get() with Hierarchical = %v = %v, want %v", hierarchical, got, want)
				}
			}
		})
	}
}

func Test_FileStore_Get_dockerHub_error(t *testing.T) {
	for _, entry := range []string{`"not an object"`, `{"auth":"not base64"}`} {
		configPath := filepath.Join(t.TempDir(), "auth.json")
		content := `{"auths":{"docker.io":` + entry + `,"https://index.docker.io/v1/":{"auth":"dXNlcjpwYXNz"}}}`
		if err := os.WriteFile(configPath, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		fs, err := NewFileStore(configPath)
		if err != nil {
			t.Fatal("NewFileStore() error =", err)
		}
		fs.Hierarchical = true
		if got, err := fs.Get(context.Background(), "https://index.docker.io/v1/"); err == nil {
			t.Errorf("FileStore.Get() with docker.io entry %s = %v, want an error", entry, got)
		}
	}
}

func Test_FileStore_Put_dockerHub(t *testing.T) {
	const serverAddr = "https://index.docker.io/v1/"
	ctx := context.Background()
	oldAuth := configtest.AuthConfig{Auth: "b2xkOnBhc3M="} // old:pass
	newAuth := configtest.AuthConfig{Auth: "bmV3OnBhc3M="} // new:pass
	newCred := Credential{Username: "new", Password: "pass"}
	tests := []struct {
		name         string
		hierarchical bool
		auths        map[string]configtest.AuthConfig
		wantAuths    map[string]configtest.AuthConfig
	}{
		{
			name:         "hierarchical, no entry",
			hierarchical: true,
			wantAuths:    map[string]configtest.AuthConfig{"docker.io": newAuth},
		},
		{
			name:         "hierarchical, server address",
			hierarchical: true,
			auths:        map[string]configtest.AuthConfig{serverAddr: oldAuth},
			wantAuths:    map[string]configtest.AuthConfig{"docker.io": newAuth},
		},
		{
			name:         "hierarchical, docker.io",
			hierarchical: true,
			auths:        map[string]configtest.AuthConfig{"docker.io": oldAuth},
			wantAuths:    map[string]configtest.AuthConfig{"docker.io": newAuth},
		},
		{
			name:         "hierarchical, both keys and others",
			hierarchical: true,
			auths:        map[string]configtest.AuthConfig{serverAddr: oldAuth, "docker.io": oldAuth, "docker.io/library": oldAuth, "quay.io": oldAuth},
			wantAuths:    map[string]configtest.AuthConfig{"docker.io": newAuth, "docker.io/library": oldAuth, "quay.io": oldAuth},
		},
		{
			name:      "not hierarchical, both keys",
			auths:     map[string]configtest.AuthConfig{serverAddr: oldAuth, "docker.io": oldAuth},
			wantAuths: map[string]configtest.AuthConfig{serverAddr: newAuth, "docker.io": oldAuth},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "auth.json")
			jsonBytes, err := json.Marshal(configtest.Config{AuthConfigs: tt.auths})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(configPath, jsonBytes, 0600); err != nil {
				t.Fatal(err)
			}
			fs, err := NewFileStore(configPath)
			if err != nil {
				t.Fatal("NewFileStore() error =", err)
			}
			fs.Hierarchical = tt.hierarchical

			if err := fs.Put(ctx, serverAddr, newCred); err != nil {
				t.Fatal("FileStore.Put() error =", err)
			}
			if got, err := fs.Get(ctx, serverAddr); err != nil || got != newCred {
				t.Errorf("FileStore.Get() = %v, %v, want %v", got, err, newCred)
			}
			gotBytes, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			var gotCfg configtest.Config
			if err := json.Unmarshal(gotBytes, &gotCfg); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotCfg.AuthConfigs, tt.wantAuths) {
				t.Errorf("auths = %v, want %v", gotCfg.AuthConfigs, tt.wantAuths)
			}
		})
	}
}

func Test_FileStore_Put_dockerHub_error(t *testing.T) {
	const serverAddr = "https://index.docker.io/v1/"
	ctx := context.Background()
	cfg := configfile.NewConfig()
	if err := cfg.PutAuthConfig(serverAddr, NewAuthConfig("old", "pass", "", "")); err != nil {
		t.Fatal("PutAuthConfig() error =", err)
	}
	wantErr := errors.New("save failed")
	fs := newFileStore(&failingDeleteConfig{ConfigFile: cfg, err: wantErr})
	fs.Hierarchical = true

	want := Credential{Username: "new", Password: "pass"}
	if err := fs.Put(ctx, serverAddr, want); !errors.Is(err, wantErr) {
		t.Errorf("FileStore.Put() error = %v, want %v", err, wantErr)
	}
	if got, err := fs.Get(ctx, serverAddr); err != nil || got != want {
		t.Errorf("FileStore.Get() = %v, %v, want %v", got, err, want)
	}
}

func Test_DynamicStore_getHelperSuffix(t *testing.T) {
	tests := []struct {
		name          string
		configPath    string
		serverAddress string
		want          string
		wantExact     bool
	}{
		{
			name:          "Get cred helper: registry_helper1",
			configPath:    "testdata/credHelpers_config.json",
			serverAddress: "registry1.example.com",
			want:          "registry1-helper",
			wantExact:     true,
		},
		{
			name:          "Get cred helper: registry_helper2",
			configPath:    "testdata/credHelpers_config.json",
			serverAddress: "registry2.example.com",
			want:          "registry2-helper",
			wantExact:     true,
		},
		{
			name:          "Empty cred helper configured",
			configPath:    "testdata/credHelpers_config.json",
			serverAddress: "registry3.example.com",
			want:          "",
			wantExact:     true,
		},
		{
			name:          "No cred helper and creds store configured",
			configPath:    "testdata/credHelpers_config.json",
			serverAddress: "whatever.example.com",
			want:          "",
			wantExact:     true,
		},
		{
			name:          "Choose cred helper over creds store",
			configPath:    "testdata/credsStore_config.json",
			serverAddress: "test.example.com",
			want:          "test-helper",
			wantExact:     true,
		},
		{
			name:          "No cred helper configured, choose cred store",
			configPath:    "testdata/credsStore_config.json",
			serverAddress: "whatever.example.com",
			want:          "teststore",
			wantExact:     true,
		},
		{
			name:          "Empty cred helper configured overrides creds store",
			configPath:    "testdata/credsStore_config.json",
			serverAddress: "empty.example.com",
			want:          "",
			wantExact:     true,
		},
		{
			name:          "Namespaced address with an empty cred helper for its host overrides creds store",
			configPath:    "testdata/credsStore_config.json",
			serverAddress: "empty.example.com/team/app",
			want:          "",
			wantExact:     false,
		},
		{
			name:          "Namespaced address uses the cred helper of its host",
			configPath:    "testdata/credHelpers_config.json",
			serverAddress: "registry1.example.com/team/app",
			want:          "registry1-helper",
			wantExact:     false,
		},
		{
			name:          "Namespaced address with an empty cred helper for its host",
			configPath:    "testdata/credHelpers_config.json",
			serverAddress: "registry3.example.com/team/app",
			want:          "",
			wantExact:     false,
		},
		{
			name:          "Namespaced address without a cred helper falls back to creds store",
			configPath:    "testdata/credsStore_config.json",
			serverAddress: "whatever.example.com/team/app",
			want:          "teststore",
			wantExact:     false,
		},
		{
			name:          "Namespaced address prefers its host's cred helper over creds store",
			configPath:    "testdata/credsStore_config.json",
			serverAddress: "test.example.com/team/app",
			want:          "test-helper",
			wantExact:     false,
		},
		{
			name:          "Host is not matched by prefix",
			configPath:    "testdata/credHelpers_config.json",
			serverAddress: "registry1.example.com.evil/team",
			want:          "",
			wantExact:     false,
		},
		{
			name:          "Docker sentinel with creds store is exact",
			configPath:    "testdata/credsStore_config.json",
			serverAddress: "https://index.docker.io/v1/",
			want:          "teststore",
			wantExact:     true,
		},
		{
			name:          "Docker sentinel without trailing slash with creds store is exact",
			configPath:    "testdata/credsStore_config.json",
			serverAddress: "https://index.docker.io/v1",
			want:          "teststore",
			wantExact:     true,
		},
		{
			name:          "Docker sentinel without scheme with creds store is exact",
			configPath:    "testdata/credsStore_config.json",
			serverAddress: "index.docker.io/v1",
			want:          "teststore",
			wantExact:     true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ds, err := NewStore(tt.configPath, StoreOptions{})
			if err != nil {
				t.Fatal("NewStore() error =", err)
			}
			got, gotExact := ds.getHelperSuffix(tt.serverAddress)
			if got != tt.want {
				t.Errorf("DynamicStore.getHelperSuffix() suffix = %v, want %v", got, tt.want)
			}
			if gotExact != tt.wantExact {
				t.Errorf("DynamicStore.getHelperSuffix() exact = %v, want %v", gotExact, tt.wantExact)
			}
		})
	}
}

func Test_isNamespaced(t *testing.T) {
	tests := []struct {
		address string
		want    bool
	}{
		{"example.com", false},
		{"example.com:5000", false},
		{"localhost", false},
		{"localhost:5000", false},
		{"127.0.0.1:5000", false},
		{"http://localhost:5000/", false},
		{"https://example.com/", false},
		{"https://index.docker.io/v1/", false},
		{"https://index.docker.io/v1", false},
		{"index.docker.io/v1", false},
		{"index.docker.io/v1/", false},
		{"http://index.docker.io/v1/", false},
		{"example.com/team/app", true},
		{"example.com/team", true},
		{"localhost:5000/repo", true},
		{"http://localhost:5000/repo", true},
		{"https://index.docker.io/v1/library/ubuntu", true},
		{"index.docker.io/v1/library/ubuntu", true},
		// only the exact spelling of the Docker Hub key is a host-level key
		{"https://INDEX.DOCKER.IO/v1/", true},
		{"https://index.docker.io/v1//", true},
		{"https://index.docker.io/v2/", true},
		{"index.docker.io", false},
		{"docker.io/library", true},
	}
	for _, tt := range tests {
		t.Run(tt.address, func(t *testing.T) {
			if got := isNamespaced(tt.address); got != tt.want {
				t.Errorf("isNamespaced(%q) = %v, want %v", tt.address, got, tt.want)
			}
		})
	}
}

func Test_DynamicStore_ConfigPath(t *testing.T) {
	path := "testdata/credsStore_config.json"
	var err error
	store, err := NewStore(path, StoreOptions{})
	if err != nil {
		t.Fatal("NewFileStore() error =", err)
	}
	got := store.ConfigPath()
	if got != path {
		t.Errorf("Config.GetPath() = %v, want %v", got, path)
	}
}

func Test_DynamicStore_getStore_nativeStore(t *testing.T) {
	tests := []struct {
		name          string
		configPath    string
		serverAddress string
		wantInherited bool
	}{
		{
			name:          "Cred helper configured for registry1.example.com",
			configPath:    "testdata/credHelpers_config.json",
			serverAddress: "registry1.example.com",
			wantInherited: false,
		},
		{
			name:          "Cred helper configured for registry2.example.com",
			configPath:    "testdata/credHelpers_config.json",
			serverAddress: "registry2.example.com",
			wantInherited: false,
		},
		{
			name:          "Cred helper configured for test.example.com",
			configPath:    "testdata/credsStore_config.json",
			serverAddress: "test.example.com",
			wantInherited: false,
		},
		{
			name:          "No cred helper configured, use creds store",
			configPath:    "testdata/credsStore_config.json",
			serverAddress: "whaterver.example.com",
			wantInherited: false,
		},
		{
			name:          "Cred helper configured for the host of a namespaced address",
			configPath:    "testdata/credHelpers_config.json",
			serverAddress: "registry1.example.com/team/app",
			wantInherited: true,
		},
		{
			name:          "Creds store for a namespaced address",
			configPath:    "testdata/credsStore_config.json",
			serverAddress: "whatever.example.com/team/app",
			wantInherited: true,
		},
		{
			name:          "Docker sentinel with creds store is not inherited",
			configPath:    "testdata/credsStore_config.json",
			serverAddress: "https://index.docker.io/v1/",
			wantInherited: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ds, err := NewStore(tt.configPath, StoreOptions{})
			if err != nil {
				t.Fatal("NewStore() error =", err)
			}
			gotStore := ds.getStore(tt.serverAddress)
			_, isInherited := gotStore.(inheritedHelperStore)
			if isInherited != tt.wantInherited {
				t.Errorf("gotStore inherited = %v, want %v", isInherited, tt.wantInherited)
			}
			if inherited, ok := gotStore.(inheritedHelperStore); ok {
				gotStore = inherited.Store
			}
			if _, ok := gotStore.(*nativeStore); !ok {
				t.Errorf("gotStore is not a native store")
			}
		})
	}
}

func Test_DynamicStore_getStore_fileStore(t *testing.T) {
	tests := []struct {
		name          string
		configPath    string
		serverAddress string
	}{
		{
			name:          "Empty cred helper configured for registry3.example.com",
			configPath:    "testdata/credHelpers_config.json",
			serverAddress: "registry3.example.com",
		},
		{
			name:          "Empty cred helper configured for empty.example.com overrides creds store",
			configPath:    "testdata/credsStore_config.json",
			serverAddress: "empty.example.com",
		},
		{
			name:          "Namespaced address with an empty cred helper for its host overrides creds store",
			configPath:    "testdata/credsStore_config.json",
			serverAddress: "empty.example.com/team/app",
		},
		{
			name:          "No cred helper configured",
			configPath:    "testdata/credHelpers_config.json",
			serverAddress: "whatever.example.com",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ds, err := NewStore(tt.configPath, StoreOptions{})
			if err != nil {
				t.Fatal("NewStore() error =", err)
			}
			gotStore := ds.getStore(tt.serverAddress)
			gotFS1, ok := gotStore.(*FileStore)
			if !ok {
				t.Fatalf("gotStore is not a file store")
			}

			// get again, the two file stores should be based on the same config instance
			gotStore = ds.getStore(tt.serverAddress)
			gotFS2, ok := gotStore.(*FileStore)
			if !ok {
				t.Fatalf("gotStore is not a file store")
			}
			if gotFS1.config != gotFS2.config {
				t.Errorf("gotFS1 and gotFS2 are not based on the same config")
			}
		})
	}
}

func Test_storeWithFallbacks_Get(t *testing.T) {
	// prepare test content
	server1 := "foo.registry.com"
	cred1 := Credential{
		Username: "username",
		Password: "password",
	}
	server2 := "bar.registry.com"
	cred2 := Credential{
		RefreshToken: "identity_token",
	}

	primaryStore := &testStore{}
	fallbackStore1 := &testStore{
		storage: map[string]Credential{
			server1: cred1,
		},
	}
	fallbackStore2 := &testStore{
		storage: map[string]Credential{
			server2: cred2,
		},
	}
	sf := NewStoreWithFallbacks(primaryStore, fallbackStore1, fallbackStore2)
	ctx := context.Background()

	// test Get()
	got1, err := sf.Get(ctx, server1)
	if err != nil {
		t.Fatalf("storeWithFallbacks.Get(%s) error = %v", server1, err)
	}
	if want := cred1; got1 != cred1 {
		t.Errorf("storeWithFallbacks.Get(%s) = %v, want %v", server1, got1, want)
	}
	got2, err := sf.Get(ctx, server2)
	if err != nil {
		t.Fatalf("storeWithFallbacks.Get(%s) error = %v", server2, err)
	}
	if want := cred2; got2 != cred2 {
		t.Errorf("storeWithFallbacks.Get(%s) = %v, want %v", server2, got2, want)
	}

	// test Get(): no credential found
	got, err := sf.Get(ctx, "whaterver")
	if err != nil {
		t.Fatal("storeWithFallbacks.Get() error =", err)
	}
	if want := EmptyCredential; got != want {
		t.Errorf("storeWithFallbacks.Get() = %v, want %v", got, want)
	}
}

func Test_storeWithFallbacks_Get_throwError(t *testing.T) {
	badStore := &badStore{}
	goodStore := &testStore{}
	sf := NewStoreWithFallbacks(badStore, goodStore)
	ctx := context.Background()

	// test Get(): should throw error
	_, err := sf.Get(ctx, "whatever")
	if wantErr := errBadStore; !errors.Is(err, wantErr) {
		t.Errorf("storeWithFallback.Get() error = %v, wantErr %v", err, wantErr)
	}
}

func Test_storeWithFallbacks_Put(t *testing.T) {
	// prepare test content
	cfg := configtest.Config{
		SomeConfigField: 123,
	}
	jsonStr, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("failed to marshal config: %v", err)
	}
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "no_auth_configured.json")
	if err := os.WriteFile(configPath, jsonStr, 0666); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}
	opts := StoreOptions{
		AllowPlaintextPut: true,
	}
	primaryStore, err := NewStore(configPath, opts) // plaintext enabled
	if err != nil {
		t.Fatalf("NewStore(%s) error = %v", configPath, err)
	}
	badStore := &badStore{} // bad store
	sf := NewStoreWithFallbacks(primaryStore, badStore)
	ctx := context.Background()

	server := "example.registry.com"
	cred := Credential{
		Username: "username",
		Password: "password",
	}
	// test Put()
	if err := sf.Put(ctx, server, cred); err != nil {
		t.Fatal("storeWithFallbacks.Put() error =", err)
	}
	// verify Get()
	got, err := sf.Get(ctx, server)
	if err != nil {
		t.Fatal("storeWithFallbacks.Get() error =", err)
	}
	if want := cred; got != want {
		t.Errorf("storeWithFallbacks.Get() = %v, want %v", got, want)
	}
}

func Test_storeWithFallbacks_Put_throwError(t *testing.T) {
	badStore := &badStore{}
	goodStore := &testStore{}
	sf := NewStoreWithFallbacks(badStore, goodStore)
	ctx := context.Background()

	// test Put(): should thrown error
	err := sf.Put(ctx, "whatever", Credential{})
	if wantErr := errBadStore; !errors.Is(err, wantErr) {
		t.Errorf("storeWithFallback.Put() error = %v, wantErr %v", err, wantErr)
	}
}

func Test_storeWithFallbacks_Delete(t *testing.T) {
	// prepare test content
	server1 := "foo.registry.com"
	cred1 := Credential{
		Username: "username",
		Password: "password",
	}
	server2 := "bar.registry.com"
	cred2 := Credential{
		RefreshToken: "identity_token",
	}

	primaryStore := &testStore{
		storage: map[string]Credential{
			server1: cred1,
			server2: cred2,
		},
	}
	badStore := &badStore{}
	sf := NewStoreWithFallbacks(primaryStore, badStore)
	ctx := context.Background()

	// test Delete(): server1
	if err := sf.Delete(ctx, server1); err != nil {
		t.Fatal("storeWithFallback.Delete()")
	}
	// verify primary store
	if want := map[string]Credential{server2: cred2}; !reflect.DeepEqual(primaryStore.storage, want) {
		t.Errorf("primaryStore.storage = %v, want %v", primaryStore.storage, want)
	}

	// test Delete(): server2
	if err := sf.Delete(ctx, server2); err != nil {
		t.Fatal("storeWithFallback.Delete()")
	}
	// verify primary store
	if want := map[string]Credential{}; !reflect.DeepEqual(primaryStore.storage, want) {
		t.Errorf("primaryStore.storage = %v, want %v", primaryStore.storage, want)
	}
}

func Test_storeWithFallbacks_Delete_throwError(t *testing.T) {
	badStore := &badStore{}
	goodStore := &testStore{}
	sf := NewStoreWithFallbacks(badStore, goodStore)
	ctx := context.Background()

	// test Delete(): should throw error
	err := sf.Delete(ctx, "whatever")
	if wantErr := errBadStore; !errors.Is(err, wantErr) {
		t.Errorf("storeWithFallback.Delete() error = %v, wantErr %v", err, wantErr)
	}
}

func Test_getDockerConfigPath_env(t *testing.T) {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal("os.Getwd() error =", err)
	}
	t.Setenv("DOCKER_CONFIG", dir)

	got, err := getDockerConfigPath()
	if err != nil {
		t.Fatal("getDockerConfigPath() error =", err)
	}
	if want := filepath.Join(dir, "config.json"); got != want {
		t.Errorf("getDockerConfigPath() = %v, want %v", got, want)
	}
}

func Test_getDockerConfigPath_homeDir(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", "")

	got, err := getDockerConfigPath()
	if err != nil {
		t.Fatal("getDockerConfigPath() error =", err)
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatal("os.UserHomeDir()")
	}
	if want := filepath.Join(homeDir, ".docker", "config.json"); got != want {
		t.Errorf("getDockerConfigPath() = %v, want %v", got, want)
	}
}

func TestNewStoreFromDocker(t *testing.T) {
	// prepare test content
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.json")
	t.Setenv("DOCKER_CONFIG", tempDir)

	serverAddr1 := "test.example.com"
	cred1 := Credential{
		Username: "foo",
		Password: "bar",
	}
	config := configtest.Config{
		AuthConfigs: map[string]configtest.AuthConfig{
			serverAddr1: {
				Auth: "Zm9vOmJhcg==",
			},
		},
		SomeConfigField: 123,
	}
	jsonStr, err := json.Marshal(config)
	if err != nil {
		t.Fatalf("failed to marshal config: %v", err)
	}
	if err := os.WriteFile(configPath, jsonStr, 0666); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}

	ctx := context.Background()

	ds, err := NewStoreFromDocker(StoreOptions{AllowPlaintextPut: true})
	if err != nil {
		t.Fatal("NewStoreFromDocker() error =", err)
	}

	// test getting an existing credential
	got, err := ds.Get(ctx, serverAddr1)
	if err != nil {
		t.Fatal("DynamicStore.Get() error =", err)
	}
	if want := cred1; got != want {
		t.Errorf("DynamicStore.Get() = %v, want %v", got, want)
	}

	// test putting a new credential
	serverAddr2 := "newtest.example.com"
	cred2 := Credential{
		Username: "username",
		Password: "password",
	}
	if err := ds.Put(ctx, serverAddr2, cred2); err != nil {
		t.Fatal("DynamicStore.Get() error =", err)
	}

	// test getting the new credential
	got, err = ds.Get(ctx, serverAddr2)
	if err != nil {
		t.Fatal("DynamicStore.Get() error =", err)
	}
	if want := cred2; got != want {
		t.Errorf("DynamicStore.Get() = %v, want %v", got, want)
	}

	// test deleting the old credential
	err = ds.Delete(ctx, serverAddr1)
	if err != nil {
		t.Fatal("DynamicStore.Delete() error =", err)
	}

	// verify delete
	got, err = ds.Get(ctx, serverAddr1)
	if err != nil {
		t.Fatal("DynamicStore.Get() error =", err)
	}
	if want := EmptyCredential; got != want {
		t.Errorf("DynamicStore.Get() = %v, want %v", got, want)
	}
}

func TestDynamicStore_MatchesNamespace(t *testing.T) {
	tests := []struct {
		name string
		cfg  configtest.Config
		opts StoreOptions
		want bool
	}{
		{
			name: "hierarchical file store matches namespaces",
			cfg: configtest.Config{
				AuthConfigs: map[string]configtest.AuthConfig{
					"test.example.com": {},
				},
			},
			opts: StoreOptions{Hierarchical: true},
			want: true,
		},
		{
			name: "file store without Hierarchical does not match namespaces",
			cfg: configtest.Config{
				AuthConfigs: map[string]configtest.AuthConfig{
					"test.example.com": {},
				},
			},
			opts: StoreOptions{},
			want: false,
		},
		{
			// A native store is always keyed by the exact server address, so
			// Hierarchical cannot make it match namespaces.
			name: "native store does not match namespaces even when Hierarchical",
			cfg: configtest.Config{
				CredentialsStore: "teststore",
			},
			opts: StoreOptions{Hierarchical: true},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "config.json")
			jsonStr, err := json.Marshal(tt.cfg)
			if err != nil {
				t.Fatalf("failed to marshal config: %v", err)
			}
			if err := os.WriteFile(configPath, jsonStr, 0666); err != nil {
				t.Fatalf("failed to write config file: %v", err)
			}

			ds, err := NewStore(configPath, tt.opts)
			if err != nil {
				t.Fatal("NewStore() error =", err)
			}
			if got := ds.MatchesNamespace("test.example.com/team/app"); got != tt.want {
				t.Errorf("DynamicStore.MatchesNamespace() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestStoreWithFallbacks_MatchesNamespace(t *testing.T) {
	matching := &FileStore{Hierarchical: true}
	nonMatching := &FileStore{}

	tests := []struct {
		name      string
		primary   Store
		fallbacks []Store
		want      bool
	}{
		{
			name:      "all stores match namespaces",
			primary:   matching,
			fallbacks: []Store{matching},
			want:      true,
		},
		{
			name:      "a fallback that does not match disables matching",
			primary:   matching,
			fallbacks: []Store{nonMatching},
			want:      false,
		},
		{
			// A store that does not implement NamespaceMatcher at all is
			// treated as not matching.
			name:      "a store that is not a NamespaceMatcher disables matching",
			primary:   matching,
			fallbacks: []Store{&testStore{}},
			want:      false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewStoreWithFallbacks(tt.primary, tt.fallbacks...)
			matcher, ok := s.(NamespaceMatcher)
			if !ok {
				t.Fatal("NewStoreWithFallbacks() does not implement NamespaceMatcher")
			}
			if got := matcher.MatchesNamespace("test.example.com/team/app"); got != tt.want {
				t.Errorf("MatchesNamespace() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_inheritedHelperStore_Get_helperError(t *testing.T) {
	store := inheritedHelperStore{&nativeStore{&testExecuter{}}}
	got, err := store.Get(context.Background(), exeErrorHost)
	if err != nil {
		t.Fatal("inheritedHelperStore.Get() error =", err)
	}
	if got != EmptyCredential {
		t.Errorf("inheritedHelperStore.Get() = %v, want %v", got, EmptyCredential)
	}
}

func Test_inheritedHelperStore_Get_success(t *testing.T) {
	address := "example.com/team/app"
	want := Credential{Username: "username", Password: "password"}
	store := inheritedHelperStore{&testStore{storage: map[string]Credential{address: want}}}
	got, err := store.Get(context.Background(), address)
	if err != nil {
		t.Fatal("inheritedHelperStore.Get() error =", err)
	}
	if got != want {
		t.Errorf("inheritedHelperStore.Get() = %v, want %v", got, want)
	}
}

func Test_inheritedHelperStore_Get_contextError(t *testing.T) {
	store := inheritedHelperStore{contextErrorStore{}}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	deadline, stop := context.WithTimeout(context.Background(), 0)
	defer stop()

	for _, ctx := range []context.Context{canceled, deadline} {
		got, err := store.Get(ctx, "example.com/team/app")
		if !errors.Is(err, ctx.Err()) {
			t.Errorf("inheritedHelperStore.Get() error = %v, want %v", err, ctx.Err())
		}
		if got != EmptyCredential {
			t.Errorf("inheritedHelperStore.Get() = %v, want %v", got, EmptyCredential)
		}
	}
}

func Test_inheritedHelperStore_Put_helperError(t *testing.T) {
	store := inheritedHelperStore{&nativeStore{&testExecuter{}}}
	if err := store.Put(context.Background(), "localhost:500/unknown", Credential{}); err == nil {
		t.Error("inheritedHelperStore.Put() error = nil, want error")
	}
}

func Test_FileStore_Get_dockerHubForms(t *testing.T) {
	ctx := context.Background()
	alias := Credential{Username: "podman", Password: "pass"}
	tests := []struct {
		serverAddress string
		want          Credential
	}{
		{"https://index.docker.io/v1/", alias},
		// only the exact key also reads docker.io
		{"https://index.docker.io/v1", EmptyCredential},
		{"http://index.docker.io/v1/", EmptyCredential},
		{"index.docker.io/v1/", EmptyCredential},
		{"https://INDEX.DOCKER.IO/v1/", EmptyCredential},
		{"registry-1.docker.io", EmptyCredential},
	}
	for _, tt := range tests {
		t.Run(tt.serverAddress, func(t *testing.T) {
			fs := newFileStore(configfile.NewConfig())
			fs.Hierarchical = true
			if err := fs.Put(ctx, "docker.io", alias); err != nil {
				t.Fatal("FileStore.Put() error =", err)
			}
			got, err := fs.Get(ctx, tt.serverAddress)
			if err != nil {
				t.Fatal("FileStore.Get() error =", err)
			}
			if got != tt.want {
				t.Errorf("FileStore.Get() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_FileStore_Delete_dockerHubForms(t *testing.T) {
	ctx := context.Background()
	want := Credential{Username: "podman", Password: "pass"}
	tests := []struct {
		serverAddress string
		deleted       bool
	}{
		{"https://index.docker.io/v1/", true},
		// only the exact key also deletes docker.io
		{"https://index.docker.io/v1", false},
		{"http://index.docker.io/v1/", false},
		{"index.docker.io/v1/", false},
		{"https://INDEX.DOCKER.IO/v1/", false},
		{"registry-1.docker.io", false},
	}
	for _, tt := range tests {
		t.Run(tt.serverAddress, func(t *testing.T) {
			fs := newFileStore(configfile.NewConfig())
			fs.Hierarchical = true
			if err := fs.Put(ctx, "docker.io", want); err != nil {
				t.Fatal("FileStore.Put() error =", err)
			}
			if err := fs.Delete(ctx, tt.serverAddress); err != nil {
				t.Fatal("FileStore.Delete() error =", err)
			}
			got, err := fs.Get(ctx, "docker.io")
			if err != nil {
				t.Fatal("FileStore.Get() error =", err)
			}
			if deleted := got == EmptyCredential; deleted != tt.deleted {
				t.Errorf("docker.io deleted = %v, want %v", deleted, tt.deleted)
			}
		})
	}
}

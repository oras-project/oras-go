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

package configfile

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/oras-project/oras-go/v3/registry/remote/internal/configtest"
)

func TestLoad_badPath(t *testing.T) {
	tempDir := t.TempDir()

	tests := []struct {
		name       string
		configPath string
		wantErr    bool
	}{
		{
			name:       "Path is a directory",
			configPath: tempDir,
			wantErr:    true,
		},
		{
			name:       "Empty file name",
			configPath: filepath.Join(tempDir, ""),
			wantErr:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(tt.configPath)
			if (err != nil) != tt.wantErr {
				t.Errorf("Load() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
		})
	}
}

func TestLoad_badFormat(t *testing.T) {
	tests := []struct {
		name       string
		configPath string
		wantErr    bool
	}{
		{
			name:       "Bad JSON format",
			configPath: "./testdata/bad_config",
			wantErr:    true,
		},
		{
			name:       "Invalid auths format",
			configPath: "./testdata/invalid_auths_config.json",
			wantErr:    true,
		},
		{
			name:       "No auths field",
			configPath: "./testdata/no_auths_config.json",
			wantErr:    false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(tt.configPath)
			if (err != nil) != tt.wantErr {
				t.Errorf("Load() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
		})
	}
}

func TestConfig_GetAuthConfig_validConfig(t *testing.T) {
	cfg, err := Load("./testdata/valid_auths_config.json")
	if err != nil {
		t.Fatal("Load() error =", err)
	}

	tests := []struct {
		name          string
		serverAddress string
		want          AuthConfig
		wantErr       bool
	}{
		{
			name:          "Username and password",
			serverAddress: "registry1.example.com",
			want: AuthConfig{
				Auth: "dXNlcm5hbWU6cGFzc3dvcmQ=",
			},
		},
		{
			name:          "Identity token",
			serverAddress: "registry2.example.com",
			want: AuthConfig{
				IdentityToken: "identity_token",
			},
		},
		{
			name:          "Registry token",
			serverAddress: "registry3.example.com",
			want: AuthConfig{
				RegistryToken: "registry_token",
			},
		},
		{
			name:          "Username and password, identity token and registry token",
			serverAddress: "registry4.example.com",
			want: AuthConfig{
				Auth:          "dXNlcm5hbWU6cGFzc3dvcmQ=",
				IdentityToken: "identity_token",
				RegistryToken: "registry_token",
			},
		},
		{
			name:          "Empty credential",
			serverAddress: "registry5.example.com",
			want:          AuthConfig{},
		},
		{
			name:          "Username and password, no auth",
			serverAddress: "registry6.example.com",
			want: AuthConfig{
				Username: "username",
				Password: "password",
			},
		},
		{
			name:          "Auth overriding Username and password",
			serverAddress: "registry7.example.com",
			want: AuthConfig{
				Auth:     "dXNlcm5hbWU6cGFzc3dvcmQ=",
				Username: "foo",
				Password: "bar",
			},
		},
		{
			name:          "Not in auths",
			serverAddress: "foo.example.com",
			want:          AuthConfig{},
		},
		{
			name:          "No record",
			serverAddress: "registry999.example.com",
			want:          AuthConfig{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := cfg.GetAuthConfig(tt.serverAddress)
			if (err != nil) != tt.wantErr {
				t.Errorf("Config.GetAuthConfig() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Config.GetAuthConfig() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestConfig_GetAuthConfig_caseInsensitive(t *testing.T) {
	cfg := NewConfig()

	server := "localhost:5020"
	authCfg := AuthConfig{
		Username: "CASEUSER",
		Password: "CASEPASS",
	}

	if err := cfg.SetAuthConfig(server, authCfg); err != nil {
		t.Fatalf("SetAuthConfig() error = %v", err)
	}

	got, err := cfg.GetAuthConfig("LOCALHOST:5020")
	if err != nil {
		t.Fatalf("GetAuthConfig() error = %v", err)
	}

	if !reflect.DeepEqual(got, authCfg) {
		t.Errorf("GetAuthConfig() = %v, want %v", got, authCfg)
	}
}

func TestConfig_SetAuthConfig_prefersExactMatch(t *testing.T) {
	cfg := NewConfig()

	oldAuth, err := json.Marshal(AuthConfig{Username: "OLD"})
	if err != nil {
		t.Fatal("json.Marshal() error =", err)
	}
	variantAuth, err := json.Marshal(AuthConfig{Username: "VARIANT"})
	if err != nil {
		t.Fatal("json.Marshal() error =", err)
	}

	cfg.authsCache["localhost:5020"] = oldAuth
	cfg.authsCache["LOCALHOST:5020"] = variantAuth

	newAuth := AuthConfig{Username: "NEW"}
	if err := cfg.SetAuthConfig("localhost:5020", newAuth); err != nil {
		t.Fatalf("SetAuthConfig() error = %v", err)
	}

	got, err := cfg.GetAuthConfig("localhost:5020")
	if err != nil {
		t.Fatalf("GetAuthConfig() error = %v", err)
	}

	if !reflect.DeepEqual(got, newAuth) {
		t.Errorf("GetAuthConfig() = %v, want %v", got, newAuth)
	}

	if _, ok := cfg.authsCache["LOCALHOST:5020"]; ok {
		t.Error("case-variant auth entry was not removed")
	}

	if _, ok := cfg.authsCache["localhost:5020"]; !ok {
		t.Error("exact auth entry was removed")
	}
}

func TestConfig_GetAuthConfig_prefersExactMatch(t *testing.T) {
	cfg := NewConfig()

	exact, err := json.Marshal(AuthConfig{Username: "EXACT"})
	if err != nil {
		t.Fatal("json.Marshal() error =", err)
	}
	upper, err := json.Marshal(AuthConfig{Username: "UPPER"})
	if err != nil {
		t.Fatal("json.Marshal() error =", err)
	}

	cfg.authsCache["localhost:5020"] = exact
	cfg.authsCache["LOCALHOST:5020"] = upper

	got, err := cfg.GetAuthConfig("localhost:5020")
	if err != nil {
		t.Fatalf("GetAuthConfig() error = %v", err)
	}

	want := AuthConfig{Username: "EXACT"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("GetAuthConfig() = %v, want %v", got, want)
	}
}

func TestConfig_GetAuthConfig_caseVariants(t *testing.T) {
	cfg := NewConfig()

	upper, err := json.Marshal(AuthConfig{Username: "UPPER"})
	if err != nil {
		t.Fatal("json.Marshal() error =", err)
	}

	mixed, err := json.Marshal(AuthConfig{Username: "MIXED"})
	if err != nil {
		t.Fatal("json.Marshal() error =", err)
	}

	cfg.authsCache["LOCALHOST:5020"] = upper
	cfg.authsCache["LocalHost:5020"] = mixed

	got, err := cfg.GetAuthConfig("localhost:5020")
	if err != nil {
		t.Fatalf("GetAuthConfig() error = %v", err)
	}

	want := AuthConfig{Username: "UPPER"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("GetAuthConfig() = %v, want %v", got, want)
	}
}

func TestConfig_GetAuthConfig_legacyConfig(t *testing.T) {
	cfg, err := Load("./testdata/legacy_auths_config.json")
	if err != nil {
		t.Fatal("Load() error =", err)
	}

	tests := []struct {
		name          string
		serverAddress string
		want          AuthConfig
		wantErr       bool
	}{
		{
			name:          "Regular address matched",
			serverAddress: "registry1.example.com",
			want: AuthConfig{
				Auth: "dXNlcm5hbWUxOnBhc3N3b3JkMQ==",
			},
		},
		{
			name:          "Another entry for the same address matched",
			serverAddress: "https://registry1.example.com/",
			want: AuthConfig{
				Auth: "Zm9vOmJhcg==",
			},
		},
		{
			name:          "Address with different scheme unmached",
			serverAddress: "http://registry1.example.com/",
			want:          AuthConfig{},
		},
		{
			name:          "Address with http prefix matched",
			serverAddress: "registry2.example.com",
			want: AuthConfig{
				Auth: "dXNlcm5hbWUyOnBhc3N3b3JkMg==",
			},
		},
		{
			name:          "Address with https prefix matched",
			serverAddress: "registry3.example.com",
			want: AuthConfig{
				Auth: "dXNlcm5hbWUzOnBhc3N3b3JkMw==",
			},
		},
		{
			name:          "Address with http prefix and / suffix matched",
			serverAddress: "registry4.example.com",
			want: AuthConfig{
				Auth: "dXNlcm5hbWU0OnBhc3N3b3JkNA==",
			},
		},
		{
			name:          "Address with https prefix and / suffix matched",
			serverAddress: "registry5.example.com",
			want: AuthConfig{
				Auth: "dXNlcm5hbWU1OnBhc3N3b3JkNQ==",
			},
		},
		{
			name:          "Address with https prefix and path suffix unmatched",
			serverAddress: "registry6.example.com",
			want:          AuthConfig{},
		},
		{
			name:          "Address with path matched exactly",
			serverAddress: "https://registry6.example.com/path/",
			want: AuthConfig{
				Auth: "dXNlcm5hbWU2OnBhc3N3b3JkNg==",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := cfg.GetAuthConfig(tt.serverAddress)
			if (err != nil) != tt.wantErr {
				t.Errorf("Config.GetAuthConfig() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Config.GetAuthConfig() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestConfig_GetAuthConfig_invalidConfig(t *testing.T) {
	cfg, err := Load("./testdata/invalid_auths_entry_config.json")
	if err != nil {
		t.Fatal("Load() error =", err)
	}

	tests := []struct {
		name          string
		serverAddress string
		want          AuthConfig
		wantErr       bool
	}{
		{
			name:          "Invalid auth encode",
			serverAddress: "registry1.example.com",
			want: AuthConfig{
				Auth: "username:password",
			},
			wantErr: false,
		},
		{
			name:          "Invalid auths format",
			serverAddress: "registry2.example.com",
			want:          AuthConfig{},
			wantErr:       true,
		},
		{
			name:          "Invalid type",
			serverAddress: "registry3.example.com",
			want:          AuthConfig{},
			wantErr:       true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := cfg.GetAuthConfig(tt.serverAddress)
			if (err != nil) != tt.wantErr {
				t.Errorf("Config.GetAuthConfig() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr && !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Config.GetAuthConfig() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestConfig_GetAuthConfig_empty(t *testing.T) {
	cfg, err := Load("./testdata/empty.json")
	if err != nil {
		t.Fatal("Load() error =", err)
	}

	tests := []struct {
		name          string
		serverAddress string
		want          AuthConfig
		wantErr       error
	}{
		{
			name:          "Not found",
			serverAddress: "registry.example.com",
			want:          AuthConfig{},
			wantErr:       nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := cfg.GetAuthConfig(tt.serverAddress)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("Config.GetAuthConfig() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Config.GetAuthConfig() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestConfig_GetAuthConfig_whiteSpace(t *testing.T) {
	cfg, err := Load("./testdata/whitespace.json")
	if err != nil {
		t.Fatal("Load() error =", err)
	}

	tests := []struct {
		name          string
		serverAddress string
		want          AuthConfig
		wantErr       error
	}{
		{
			name:          "Not found",
			serverAddress: "registry.example.com",
			want:          AuthConfig{},
			wantErr:       nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := cfg.GetAuthConfig(tt.serverAddress)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("Config.GetAuthConfig() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Config.GetAuthConfig() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestConfig_GetAuthConfig_notExistConfig(t *testing.T) {
	cfg, err := Load("whatever")
	if err != nil {
		t.Fatal("Load() error =", err)
	}

	tests := []struct {
		name          string
		serverAddress string
		want          AuthConfig
		wantErr       error
	}{
		{
			name:          "Not found",
			serverAddress: "registry.example.com",
			want:          AuthConfig{},
			wantErr:       nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := cfg.GetAuthConfig(tt.serverAddress)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("Config.GetAuthConfig() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Config.GetAuthConfig() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestConfig_PutAuthConfig_notExistConfig(t *testing.T) {
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.json")

	cfg, err := Load(configPath)
	if err != nil {
		t.Fatal("Load() error =", err)
	}

	server := "test.example.com"
	authCfg := AuthConfig{
		Auth:          "dXNlcm5hbWU6cGFzc3dvcmQ=",
		IdentityToken: "refresh_token",
		RegistryToken: "access_token",
	}

	// test put
	if err := cfg.PutAuthConfig(server, authCfg); err != nil {
		t.Fatalf("Config.PutAuthConfig() error = %v", err)
	}

	// verify config file
	configFile, err := os.Open(configPath)
	if err != nil {
		t.Fatalf("failed to open config file: %v", err)
	}
	defer configFile.Close()

	var testCfg configtest.Config
	if err := json.NewDecoder(configFile).Decode(&testCfg); err != nil {
		t.Fatalf("failed to decode config file: %v", err)
	}
	want := configtest.Config{
		AuthConfigs: map[string]configtest.AuthConfig{
			server: {
				Auth:          "dXNlcm5hbWU6cGFzc3dvcmQ=",
				IdentityToken: "refresh_token",
				RegistryToken: "access_token",
			},
		},
	}
	if !reflect.DeepEqual(testCfg, want) {
		t.Errorf("Decoded config = %v, want %v", testCfg, want)
	}

	// verify get
	got, err := cfg.GetAuthConfig(server)
	if err != nil {
		t.Fatalf("Config.GetAuthConfig() error = %v", err)
	}
	if !reflect.DeepEqual(got, authCfg) {
		t.Errorf("Config.GetAuthConfig() = %v, want %v", got, authCfg)
	}
}

func TestConfig_PutAuthConfig_symlinkedConfig(t *testing.T) {
	tempDir := t.TempDir()
	targetPath := filepath.Join(tempDir, "target", "config.json")
	linkPath := filepath.Join(tempDir, "link", "config.json")
	for _, path := range []string{targetPath, linkPath} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatalf("failed to make directory: %v", err)
		}
	}
	if err := os.WriteFile(targetPath, []byte(`{"auths":{}}`), 0600); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}
	// the link target is relative to the directory of the link
	if err := os.Symlink(filepath.Join("..", "target", "config.json"), linkPath); err != nil {
		t.Skip("symlinks not available:", err)
	}

	cfg, err := Load(linkPath)
	if err != nil {
		t.Fatal("Load() error =", err)
	}

	server := "test.example.com"
	authCfg := AuthConfig{
		Auth: "dXNlcm5hbWU6cGFzc3dvcmQ=",
	}
	if err := cfg.PutAuthConfig(server, authCfg); err != nil {
		t.Fatalf("Config.PutAuthConfig() error = %v", err)
	}

	// verify the config path is still a symlink
	fi, err := os.Lstat(linkPath)
	if err != nil {
		t.Fatalf("failed to stat config path: %v", err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("config path mode = %v, want a symlink", fi.Mode())
	}

	// verify the symlink target holds the credential
	targetFile, err := os.Open(targetPath)
	if err != nil {
		t.Fatalf("failed to open symlink target: %v", err)
	}
	defer targetFile.Close()

	var testCfg configtest.Config
	if err := json.NewDecoder(targetFile).Decode(&testCfg); err != nil {
		t.Fatalf("failed to decode symlink target: %v", err)
	}
	want := configtest.Config{
		AuthConfigs: map[string]configtest.AuthConfig{
			server: {
				Auth: "dXNlcm5hbWU6cGFzc3dvcmQ=",
			},
		},
	}
	if !reflect.DeepEqual(testCfg, want) {
		t.Errorf("Decoded symlink target = %v, want %v", testCfg, want)
	}
}

func TestConfig_PutAuthConfig_nullConfig(t *testing.T) {
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.json")
	if err := os.WriteFile(configPath, []byte("null"), 0600); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}

	cfg, err := Load(configPath)
	if err != nil {
		t.Fatal("Load() error =", err)
	}

	server := "test.example.com"
	authCfg := AuthConfig{
		Auth: "dXNlcm5hbWU6cGFzc3dvcmQ=",
	}
	if err := cfg.PutAuthConfig(server, authCfg); err != nil {
		t.Fatalf("Config.PutAuthConfig() error = %v", err)
	}

	// verify config file
	configFile, err := os.Open(configPath)
	if err != nil {
		t.Fatalf("failed to open config file: %v", err)
	}
	defer configFile.Close()

	var testCfg configtest.Config
	if err := json.NewDecoder(configFile).Decode(&testCfg); err != nil {
		t.Fatalf("failed to decode config file: %v", err)
	}
	want := configtest.Config{
		AuthConfigs: map[string]configtest.AuthConfig{
			server: {
				Auth: "dXNlcm5hbWU6cGFzc3dvcmQ=",
			},
		},
	}
	if !reflect.DeepEqual(testCfg, want) {
		t.Errorf("Decoded config = %v, want %v", testCfg, want)
	}
}

func TestConfig_PutAuthConfig_addNew(t *testing.T) {
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.json")
	// prepare test content
	server1 := "registry1.example.com"
	authCfg1 := AuthConfig{
		Auth:          "dXNlcm5hbWU6cGFzc3dvcmQ=",
		IdentityToken: "refresh_token",
		RegistryToken: "access_token",
	}

	testCfg := configtest.Config{
		AuthConfigs: map[string]configtest.AuthConfig{
			server1: {
				SomeAuthField: "whatever",
				Auth:          "dXNlcm5hbWU6cGFzc3dvcmQ=",
				IdentityToken: "refresh_token",
				RegistryToken: "access_token",
			},
		},
		SomeConfigField: 123,
	}
	jsonStr, err := json.Marshal(testCfg)
	if err != nil {
		t.Fatalf("failed to marshal config: %v", err)
	}
	if err := os.WriteFile(configPath, jsonStr, 0666); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}

	// test put
	cfg, err := Load(configPath)
	if err != nil {
		t.Fatal("Load() error =", err)
	}
	server2 := "registry2.example.com"
	authCfg2 := AuthConfig{
		Auth:          "dXNlcm5hbWVfMjpwYXNzd29yZF8y",
		IdentityToken: "refresh_token_2",
		RegistryToken: "access_token_2",
	}
	if err := cfg.PutAuthConfig(server2, authCfg2); err != nil {
		t.Fatalf("Config.PutAuthConfig() error = %v", err)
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
	wantTestCfg := configtest.Config{
		AuthConfigs: map[string]configtest.AuthConfig{
			server1: {
				SomeAuthField: "whatever",
				Auth:          "dXNlcm5hbWU6cGFzc3dvcmQ=",
				IdentityToken: "refresh_token",
				RegistryToken: "access_token",
			},
			server2: {
				Auth:          "dXNlcm5hbWVfMjpwYXNzd29yZF8y",
				IdentityToken: "refresh_token_2",
				RegistryToken: "access_token_2",
			},
		},
		SomeConfigField: testCfg.SomeConfigField,
	}
	if !reflect.DeepEqual(gotCfg, wantTestCfg) {
		t.Errorf("Decoded config = %v, want %v", gotCfg, wantTestCfg)
	}

	// verify get
	got, err := cfg.GetAuthConfig(server1)
	if err != nil {
		t.Fatalf("Config.GetAuthConfig() error = %v", err)
	}
	if !reflect.DeepEqual(got, authCfg1) {
		t.Errorf("Config.GetAuthConfig(%s) = %v, want %v", server1, got, authCfg1)
	}

	got, err = cfg.GetAuthConfig(server2)
	if err != nil {
		t.Fatalf("Config.GetAuthConfig() error = %v", err)
	}
	if !reflect.DeepEqual(got, authCfg2) {
		t.Errorf("Config.GetAuthConfig(%s) = %v, want %v", server2, got, authCfg2)
	}
}

func TestConfig_PutAuthConfig_updateOld(t *testing.T) {
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.json")

	// prepare test content
	server := "registry.example.com"
	testCfg := configtest.Config{
		AuthConfigs: map[string]configtest.AuthConfig{
			server: {
				SomeAuthField: "whatever",
				Username:      "foo",
				Password:      "bar",
				IdentityToken: "refresh_token",
			},
		},
		SomeConfigField: 123,
	}
	jsonStr, err := json.Marshal(testCfg)
	if err != nil {
		t.Fatalf("failed to marshal config: %v", err)
	}
	if err := os.WriteFile(configPath, jsonStr, 0666); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}

	// test put
	cfg, err := Load(configPath)
	if err != nil {
		t.Fatal("Load() error =", err)
	}
	authCfg := AuthConfig{
		Auth:          "dXNlcm5hbWU6cGFzc3dvcmQ=",
		RegistryToken: "access_token",
	}
	if err := cfg.PutAuthConfig(server, authCfg); err != nil {
		t.Fatalf("Config.PutAuthConfig() error = %v", err)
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
			server: {
				Auth:          "dXNlcm5hbWU6cGFzc3dvcmQ=",
				RegistryToken: "access_token",
			},
		},
		SomeConfigField: testCfg.SomeConfigField,
	}
	if !reflect.DeepEqual(gotCfg, wantCfg) {
		t.Errorf("Decoded config = %v, want %v", gotCfg, wantCfg)
	}

	// verify get
	got, err := cfg.GetAuthConfig(server)
	if err != nil {
		t.Fatalf("Config.GetAuthConfig() error = %v", err)
	}
	if !reflect.DeepEqual(got, authCfg) {
		t.Errorf("Config.GetAuthConfig(%s).Credential() = %v, want %v", server, got, authCfg)
	}
}

func TestConfig_PutAuthConfig_caseInsensitive(t *testing.T) {
	cfg := NewConfig()

	authCfg := AuthConfig{
		Username: "testuser",
		Password: "testpass",
	}

	if err := cfg.PutAuthConfig("registry.example.com", authCfg); err != nil {
		t.Fatalf("PutAuthConfig() error = %v", err)
	}

	if err := cfg.PutAuthConfig("REGISTRY.EXAMPLE.COM", authCfg); err != nil {
		t.Fatalf("PutAuthConfig() error = %v", err)
	}

	if len(cfg.authsCache) != 1 {
		t.Errorf("len(authsCache) = %d, want 1", len(cfg.authsCache))
	}
}

func TestConfig_PutAuthConfig_prefersExactMatch(t *testing.T) {
	cfg := NewConfig()

	oldAuth, err := json.Marshal(AuthConfig{Username: "OLD"})
	if err != nil {
		t.Fatal("json.Marshal() error =", err)
	}
	variantAuth, err := json.Marshal(AuthConfig{Username: "VARIANT"})
	if err != nil {
		t.Fatal("json.Marshal() error =", err)
	}

	cfg.authsCache["registry.example.com"] = oldAuth
	cfg.authsCache["REGISTRY.EXAMPLE.COM"] = variantAuth

	newAuth := AuthConfig{Username: "NEW"}
	if err := cfg.PutAuthConfig("registry.example.com", newAuth); err != nil {
		t.Fatalf("PutAuthConfig() error = %v", err)
	}

	got, err := cfg.GetAuthConfig("registry.example.com")
	if err != nil {
		t.Fatalf("GetAuthConfig() error = %v", err)
	}

	if !reflect.DeepEqual(got, newAuth) {
		t.Errorf("GetAuthConfig() = %v, want %v", got, newAuth)
	}

	if _, ok := cfg.authsCache["REGISTRY.EXAMPLE.COM"]; ok {
		t.Error("case-variant auth entry was not removed")
	}

	if _, ok := cfg.authsCache["registry.example.com"]; !ok {
		t.Error("exact auth entry was removed")
	}
}

func TestConfig_DeleteAuthConfig(t *testing.T) {
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.json")

	// prepare test content
	server1 := "registry1.example.com"
	cred1 := AuthConfig{
		Auth:          "dXNlcm5hbWU6cGFzc3dvcmQ=",
		IdentityToken: "refresh_token",
		RegistryToken: "access_token",
	}
	server2 := "registry2.example.com"
	cred2 := AuthConfig{
		Auth:          "dXNlcm5hbWVfMjpwYXNzd29yZF8y",
		IdentityToken: "refresh_token_2",
		RegistryToken: "access_token_2",
	}

	testCfg := configtest.Config{
		AuthConfigs: map[string]configtest.AuthConfig{
			server1: {
				Auth:          "dXNlcm5hbWU6cGFzc3dvcmQ=",
				IdentityToken: cred1.IdentityToken,
				RegistryToken: cred1.RegistryToken,
			},
			server2: {
				Auth:          "dXNlcm5hbWVfMjpwYXNzd29yZF8y",
				IdentityToken: "refresh_token_2",
				RegistryToken: "access_token_2",
			},
		},
		SomeConfigField: 123,
	}
	jsonStr, err := json.Marshal(testCfg)
	if err != nil {
		t.Fatalf("failed to marshal config: %v", err)
	}
	if err := os.WriteFile(configPath, jsonStr, 0666); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}

	cfg, err := Load(configPath)
	if err != nil {
		t.Fatal("Load() error =", err)
	}
	// test get
	got, err := cfg.GetAuthConfig(server1)
	if err != nil {
		t.Fatalf("FileStore.GetAuthConfig() error = %v", err)
	}

	if want := cred1; !reflect.DeepEqual(got, want) {
		t.Errorf("FileStore.GetAuthConfig(%s).Credential() = %v, want %v", server1, got, want)
	}
	got, err = cfg.GetAuthConfig(server2)
	if err != nil {
		t.Fatalf("FileStore.GetAuthConfig() error = %v", err)
	}

	if want := cred2; !reflect.DeepEqual(got, want) {
		t.Errorf("FileStore.GetAuthConfig(%s).Credential() = %v, want %v", server2, got, want)
	}

	// test delete
	if err := cfg.DeleteAuthConfig(server1); err != nil {
		t.Fatalf("Config.DeleteAuthConfig() error = %v", err)
	}

	// verify config file
	configFile, err := os.Open(configPath)
	if err != nil {
		t.Fatalf("failed to open config file: %v", err)
	}
	defer configFile.Close()
	var gotTestCfg configtest.Config
	if err := json.NewDecoder(configFile).Decode(&gotTestCfg); err != nil {
		t.Fatalf("failed to decode config file: %v", err)
	}
	wantTestCfg := configtest.Config{
		AuthConfigs: map[string]configtest.AuthConfig{
			server2: testCfg.AuthConfigs[server2],
		},
		SomeConfigField: testCfg.SomeConfigField,
	}
	if !reflect.DeepEqual(gotTestCfg, wantTestCfg) {
		t.Errorf("Decoded config = %v, want %v", gotTestCfg, wantTestCfg)
	}

	// test get again
	got, err = cfg.GetAuthConfig(server1)
	if err != nil {
		t.Fatalf("Config.GetAuthConfig() error = %v", err)
	}

	want := AuthConfig{}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Config.GetAuthConfig(%s).Credential() = %v, want %v", server1, got, want)
	}
	got, err = cfg.GetAuthConfig(server2)
	if err != nil {
		t.Fatalf("Config.GetAuthConfig() error = %v", err)
	}

	if want := cred2; !reflect.DeepEqual(got, want) {
		t.Errorf("Config.GetAuthConfig(%s).Credential() = %v, want %v", server2, got, want)
	}
}

func TestConfig_DeleteAuthConfig_caseVariants(t *testing.T) {
	cfg := NewConfig()

	authCfg := AuthConfig{
		Username: "CASEUSER",
		Password: "CASEPASS",
	}

	if err := cfg.SetAuthConfig("localhost:5020", authCfg); err != nil {
		t.Fatalf("SetAuthConfig() error = %v", err)
	}

	// Simulate legacy duplicate entries with different casing.
	cfg.authsCache["LOCALHOST:5020"] = cfg.authsCache["localhost:5020"]

	if err := cfg.DeleteAuthConfig("LocalHost:5020"); err != nil {
		t.Fatalf("DeleteAuthConfig() error = %v", err)
	}

	if len(cfg.authsCache) != 0 {
		t.Errorf("len(authsCache) = %d, want 0", len(cfg.authsCache))
	}

	got, err := cfg.GetAuthConfig("localhost:5020")
	if err != nil {
		t.Fatalf("GetAuthConfig() error = %v", err)
	}

	if !reflect.DeepEqual(got, AuthConfig{}) {
		t.Errorf("GetAuthConfig() = %v, want empty", got)
	}
}

func TestConfig_DeleteAuthConfig_saveError(t *testing.T) {
	const addr = "registry.example.com"
	authCfg := AuthConfig{Auth: "dXNlcjpwYXNz"}
	cfg := NewConfig()
	if err := cfg.SetAuthConfig(addr, authCfg); err != nil {
		t.Fatalf("SetAuthConfig() error = %v", err)
	}
	// the config file cannot be saved, since its directory is a file
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	cfg.SetPath(filepath.Join(notDir, "config.json"))

	for i := range 2 {
		if err := cfg.DeleteAuthConfig(addr); err == nil {
			t.Errorf("DeleteAuthConfig() call %d error = nil, want an error", i+1)
		}
		if got, err := cfg.GetAuthConfig(addr); err != nil || got != authCfg {
			t.Errorf("GetAuthConfig() after call %d = %v, %v, want %v", i+1, got, err, authCfg)
		}
	}
}

func TestConfig_DeleteAuthConfig_lastConfig(t *testing.T) {
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.json")

	// prepare test content
	server := "registry1.example.com"
	cred := AuthConfig{
		Auth:          "dXNlcm5hbWU6cGFzc3dvcmQ=",
		IdentityToken: "refresh_token",
		RegistryToken: "access_token",
	}

	testCfg := configtest.Config{
		AuthConfigs: map[string]configtest.AuthConfig{
			server: {
				Auth:          "dXNlcm5hbWU6cGFzc3dvcmQ=",
				IdentityToken: cred.IdentityToken,
				RegistryToken: cred.RegistryToken,
			},
		},
		SomeConfigField: 123,
	}
	jsonStr, err := json.Marshal(testCfg)
	if err != nil {
		t.Fatalf("failed to marshal config: %v", err)
	}
	if err := os.WriteFile(configPath, jsonStr, 0666); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}

	cfg, err := Load(configPath)
	if err != nil {
		t.Fatal("Load() error =", err)
	}
	// test get
	got, err := cfg.GetAuthConfig(server)
	if err != nil {
		t.Fatalf("Config.GetAuthConfig() error = %v", err)
	}
	if want := cred; !reflect.DeepEqual(got, want) {
		t.Errorf("Config.GetAuthConfig(%s).Credential() = %v, want %v", server, got, want)
	}

	// test delete
	if err := cfg.DeleteAuthConfig(server); err != nil {
		t.Fatalf("Config.DeleteAuthConfig() error = %v", err)
	}

	// verify config file
	configFile, err := os.Open(configPath)
	if err != nil {
		t.Fatalf("failed to open config file: %v", err)
	}
	defer configFile.Close()
	var gotTestCfg configtest.Config
	if err := json.NewDecoder(configFile).Decode(&gotTestCfg); err != nil {
		t.Fatalf("failed to decode config file: %v", err)
	}
	wantTestCfg := configtest.Config{
		AuthConfigs:     map[string]configtest.AuthConfig{},
		SomeConfigField: testCfg.SomeConfigField,
	}
	if !reflect.DeepEqual(gotTestCfg, wantTestCfg) {
		t.Errorf("Decoded config = %v, want %v", gotTestCfg, wantTestCfg)
	}

	// test get again
	got, err = cfg.GetAuthConfig(server)
	if err != nil {
		t.Fatalf("Config.GetAuthConfig() error = %v", err)
	}
	want := AuthConfig{}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Config.GetAuthConfig(%s).Credential() = %v, want %v", server, got, want)
	}
}

func TestConfig_DeleteAuthConfig_notExistRecord(t *testing.T) {
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.json")

	// prepare test content
	server := "registry1.example.com"
	cred := AuthConfig{
		Auth:          "dXNlcm5hbWU6cGFzc3dvcmQ=",
		IdentityToken: "refresh_token",
		RegistryToken: "access_token",
	}
	testCfg := configtest.Config{
		AuthConfigs: map[string]configtest.AuthConfig{
			server: {
				Auth:          "dXNlcm5hbWU6cGFzc3dvcmQ=",
				IdentityToken: cred.IdentityToken,
				RegistryToken: cred.RegistryToken,
			},
		},
		SomeConfigField: 123,
	}
	jsonStr, err := json.Marshal(testCfg)
	if err != nil {
		t.Fatalf("failed to marshal config: %v", err)
	}
	if err := os.WriteFile(configPath, jsonStr, 0666); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}

	cfg, err := Load(configPath)
	if err != nil {
		t.Fatal("Load() error =", err)
	}
	// test get
	got, err := cfg.GetAuthConfig(server)
	if err != nil {
		t.Fatalf("Config.GetAuthConfig() error = %v", err)
	}
	if want := cred; !reflect.DeepEqual(got, want) {
		t.Errorf("Config.GetAuthConfig(%s).Credential() = %v, want %v", server, got, want)
	}

	// test delete
	if err := cfg.DeleteAuthConfig("test.example.com"); err != nil {
		t.Fatalf("Config.DeleteAuthConfig() error = %v", err)
	}

	// verify config file
	configFile, err := os.Open(configPath)
	if err != nil {
		t.Fatalf("failed to open config file: %v", err)
	}
	defer configFile.Close()
	var gotTestCfg configtest.Config
	if err := json.NewDecoder(configFile).Decode(&gotTestCfg); err != nil {
		t.Fatalf("failed to decode config file: %v", err)
	}
	wantTestCfg := configtest.Config{
		AuthConfigs: map[string]configtest.AuthConfig{
			server: testCfg.AuthConfigs[server],
		},
		SomeConfigField: testCfg.SomeConfigField,
	}
	if !reflect.DeepEqual(gotTestCfg, wantTestCfg) {
		t.Errorf("Decoded config = %v, want %v", gotTestCfg, wantTestCfg)
	}

	// test get again
	got, err = cfg.GetAuthConfig(server)
	if err != nil {
		t.Fatalf("Config.GetAuthConfig() error = %v", err)
	}
	if want := cred; !reflect.DeepEqual(got, want) {
		t.Errorf("Config.GetAuthConfig(%s).Credential() = %v, want %v", server, got, want)
	}
}

func TestConfig_DeleteAuthConfig_notExistConfig(t *testing.T) {
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.json")

	cfg, err := Load(configPath)
	if err != nil {
		t.Fatal("Load() error =", err)
	}

	server := "test.example.com"
	// test delete
	if err := cfg.DeleteAuthConfig(server); err != nil {
		t.Fatalf("Config.DeleteAuthConfig() error = %v", err)
	}

	// verify config file is not created
	_, err = os.Stat(configPath)
	if wantErr := os.ErrNotExist; !errors.Is(err, wantErr) {
		t.Errorf("Stat(%s) error = %v, wantErr %v", configPath, err, wantErr)
	}
}

func TestConfig_GetCredentialHelper(t *testing.T) {
	cfg, err := Load("./testdata/credHelpers_config.json")
	if err != nil {
		t.Fatal("Load() error =", err)
	}

	tests := []struct {
		name          string
		serverAddress string
		want          string
		wantFound     bool
	}{
		{
			name:          "Get cred helper: registry_helper1",
			serverAddress: "registry1.example.com",
			want:          "registry1-helper",
			wantFound:     true,
		},
		{
			name:          "Get cred helper: registry_helper2",
			serverAddress: "registry2.example.com",
			want:          "registry2-helper",
			wantFound:     true,
		},
		{
			name:          "Empty cred helper configured",
			serverAddress: "registry3.example.com",
			want:          "",
			wantFound:     true,
		},
		{
			name:          "No cred helper configured",
			serverAddress: "whatever.example.com",
			want:          "",
			wantFound:     false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, found := cfg.GetCredentialHelper(tt.serverAddress)
			if got != tt.want {
				t.Errorf("Config.GetCredentialHelper() = %v, want %v", got, tt.want)
			}
			if found != tt.wantFound {
				t.Errorf("Config.GetCredentialHelper() found = %v, want %v", found, tt.wantFound)
			}
		})
	}
}

func TestConfig_GetCredentialHelper_caseInsensitive(t *testing.T) {
	cfg := NewConfig()

	cfg.credentialHelpers["LOCALHOST:5020"] = "test-helper"

	got, _ := cfg.GetCredentialHelper("localhost:5020")
	want := "test-helper"

	if got != want {
		t.Errorf("GetCredentialHelper() = %v, want %v", got, want)
	}
}

func TestConfig_GetCredentialHelper_normalizesStoredKey(t *testing.T) {
	cfg := NewConfig()

	cfg.credentialHelpers["https://LOCALHOST:5020/"] = "test-helper"

	got, _ := cfg.GetCredentialHelper("localhost:5020")
	want := "test-helper"

	if got != want {
		t.Errorf("GetCredentialHelper() = %v, want %v", got, want)
	}
}

func TestConfig_GetCredentialHelper_emptyEntryNormalizesStoredKey(t *testing.T) {
	cfg := NewConfig()

	cfg.credentialHelpers["https://LOCALHOST:5020/"] = ""

	got, found := cfg.GetCredentialHelper("localhost:5020")
	if got != "" || !found {
		t.Errorf("GetCredentialHelper() = (%q, %v), want (\"\", true)", got, found)
	}
}

func TestConfig_GetCredentialHelper_pathCaseSensitive(t *testing.T) {
	cfg := NewConfig()

	cfg.credentialHelpers["registry.example.com/Foo"] = "test-helper"

	if got, _ := cfg.GetCredentialHelper("REGISTRY.EXAMPLE.COM/Foo"); got != "test-helper" {
		t.Errorf("GetCredentialHelper() = %v, want %v", got, "test-helper")
	}

	if got, _ := cfg.GetCredentialHelper("registry.example.com/foo"); got != "" {
		t.Errorf("GetCredentialHelper() = %v, want empty", got)
	}
}

func TestConfig_CredentialsStore(t *testing.T) {
	tests := []struct {
		name       string
		configPath string
		want       string
	}{
		{
			name:       "creds store configured",
			configPath: "./testdata/credsStore_config.json",
			want:       "teststore",
		},
		{
			name:       "No creds store configured",
			configPath: "./testdata/credsHelpers_config.json",
			want:       "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Load(tt.configPath)
			if err != nil {
				t.Fatal("Load() error =", err)
			}
			if got := cfg.CredentialsStore(); got != tt.want {
				t.Errorf("Config.CredentialsStore() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestConfig_SetCredentialsStore(t *testing.T) {
	// prepare test content
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.json")
	testCfg := configtest.Config{
		SomeConfigField: 123,
	}
	jsonStr, err := json.Marshal(testCfg)
	if err != nil {
		t.Fatalf("failed to marshal config: %v", err)
	}
	if err := os.WriteFile(configPath, jsonStr, 0666); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}

	// test SetCredentialsStore
	cfg, err := Load(configPath)
	if err != nil {
		t.Fatal("Load() error =", err)
	}
	credsStore := "testStore"
	cfg.SetCredentialsStore(credsStore)
	if err := cfg.Save(); err != nil {
		t.Fatal("Config.Save() error =", err)
	}

	// verify
	if got := cfg.CredentialsStore(); got != credsStore {
		t.Errorf("Config.CredentialsStore() = %v, want %v", got, credsStore)
	}
	// verify config file
	configFile, err := os.Open(configPath)
	if err != nil {
		t.Fatalf("failed to open config file: %v", err)
	}
	var gotTestCfg1 configtest.Config
	if err := json.NewDecoder(configFile).Decode(&gotTestCfg1); err != nil {
		t.Fatalf("failed to decode config file: %v", err)
	}
	if err := configFile.Close(); err != nil {
		t.Fatal("failed to close config file:", err)
	}

	wantTestCfg1 := configtest.Config{
		AuthConfigs:      make(map[string]configtest.AuthConfig),
		CredentialsStore: credsStore,
		SomeConfigField:  testCfg.SomeConfigField,
	}
	if !reflect.DeepEqual(gotTestCfg1, wantTestCfg1) {
		t.Errorf("Decoded config = %v, want %v", gotTestCfg1, wantTestCfg1)
	}

	// test SetCredentialsStore: set as empty
	cfg.SetCredentialsStore("")
	if err := cfg.Save(); err != nil {
		t.Fatal("Config.Save() error =", err)
	}
	// verify
	if got := cfg.CredentialsStore(); got != "" {
		t.Errorf("Config.CredentialsStore() = %v, want empty", got)
	}
	// verify config file
	configFile, err = os.Open(configPath)
	if err != nil {
		t.Fatalf("failed to open config file: %v", err)
	}
	var gotTestCfg2 configtest.Config
	if err := json.NewDecoder(configFile).Decode(&gotTestCfg2); err != nil {
		t.Fatalf("failed to decode config file: %v", err)
	}
	if err := configFile.Close(); err != nil {
		t.Fatal("failed to close config file:", err)
	}

	wantTestCfg2 := configtest.Config{
		AuthConfigs:     make(map[string]configtest.AuthConfig),
		SomeConfigField: testCfg.SomeConfigField,
	}
	if !reflect.DeepEqual(gotTestCfg2, wantTestCfg2) {
		t.Errorf("Decoded config = %v, want %v", gotTestCfg2, wantTestCfg2)
	}
}

func TestConfig_IsAuthConfigured(t *testing.T) {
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

			cfg, err := Load(configPath)
			if err != nil {
				t.Fatal("Load() error =", err)
			}
			if got := cfg.IsAuthConfigured(); got != tt.want {
				t.Errorf("IsAuthConfigured() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestConfig_GetAuthConfigHierarchical(t *testing.T) {
	cfg, err := Load("./testdata/hierarchical_auths_config.json")
	if err != nil {
		t.Fatal("Load() error =", err)
	}

	tests := []struct {
		name          string
		serverAddress string
		want          AuthConfig
	}{
		{
			name:          "Exact match on registry",
			serverAddress: "registry.example.com",
			want: AuthConfig{
				Auth: "cmVnaXN0cnk6cGFzcw==",
			},
		},
		{
			name:          "Exact match on namespace",
			serverAddress: "registry.example.com/namespace",
			want: AuthConfig{
				Auth: "bmFtZXNwYWNlOnBhc3M=",
			},
		},
		{
			name:          "Case-insensitive hostname match",
			serverAddress: "REGISTRY.EXAMPLE.COM/namespace",
			want: AuthConfig{
				Auth: "bmFtZXNwYWNlOnBhc3M=",
			},
		},
		{
			name:          "Exact match on repo",
			serverAddress: "registry.example.com/namespace/repo",
			want: AuthConfig{
				Auth: "cmVwbzpwYXNz",
			},
		},
		{
			name:          "Prefix match falls to namespace",
			serverAddress: "registry.example.com/namespace/other",
			want: AuthConfig{
				Auth: "bmFtZXNwYWNlOnBhc3M=",
			},
		},
		{
			name:          "Prefix match falls to registry",
			serverAddress: "registry.example.com/other-ns/repo",
			want: AuthConfig{
				Auth: "cmVnaXN0cnk6cGFzcw==",
			},
		},
		{
			name:          "Deep path matches namespace repo",
			serverAddress: "registry.example.com/namespace/repo/tag",
			want: AuthConfig{
				Auth: "cmVwbzpwYXNz",
			},
		},
		{
			name:          "No match returns empty",
			serverAddress: "unknown.example.com",
			want:          AuthConfig{},
		},
		{
			name:          "Partial hostname does not match",
			serverAddress: "registry.example.com.evil.com",
			want:          AuthConfig{},
		},
		{
			name:          "Other registry exact match",
			serverAddress: "other.example.com",
			want: AuthConfig{
				Auth: "b3RoZXI6cGFzcw==",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := cfg.GetAuthConfigHierarchical(tt.serverAddress)
			if err != nil {
				t.Fatalf("GetAuthConfigHierarchical() error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("GetAuthConfigHierarchical() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestConfig_GetAuthConfigHierarchical_dockerHub(t *testing.T) {
	address := AuthConfig{Auth: "YWRkcmVzczpwYXNz"}
	alias := AuthConfig{Auth: "YWxpYXM6cGFzcw=="}
	tests := []struct {
		name  string
		auths map[string]AuthConfig
		want  AuthConfig
	}{
		{
			name:  "docker.io",
			auths: map[string]AuthConfig{"docker.io": alias},
			want:  alias,
		},
		{
			name:  "server address wins over docker.io",
			auths: map[string]AuthConfig{"https://index.docker.io/v1/": address, "docker.io": alias},
			want:  address,
		},
		{
			name:  "empty server address wins over docker.io",
			auths: map[string]AuthConfig{"https://index.docker.io/v1/": {}, "docker.io": alias},
			want:  AuthConfig{},
		},
		{
			name:  "parent of the server address wins over docker.io",
			auths: map[string]AuthConfig{"https://index.docker.io": address, "docker.io": alias},
			want:  address,
		},
		{
			name:  "docker.io namespace does not match",
			auths: map[string]AuthConfig{"docker.io/library": alias},
			want:  AuthConfig{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := NewConfig()
			for addr, authCfg := range tt.auths {
				if err := cfg.SetAuthConfig(addr, authCfg); err != nil {
					t.Fatalf("SetAuthConfig() error = %v", err)
				}
			}
			got, err := cfg.GetAuthConfigHierarchical("https://index.docker.io/v1/")
			if err != nil {
				t.Fatalf("GetAuthConfigHierarchical() error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("GetAuthConfigHierarchical() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestConfig_GetAuthConfigHierarchical_empty(t *testing.T) {
	cfg, err := Load("./testdata/empty.json")
	if err != nil {
		t.Fatal("Load() error =", err)
	}

	got, err := cfg.GetAuthConfigHierarchical("registry.example.com")
	if err != nil {
		t.Fatalf("GetAuthConfigHierarchical() error = %v", err)
	}
	if !reflect.DeepEqual(got, AuthConfig{}) {
		t.Errorf("GetAuthConfigHierarchical() = %v, want empty", got)
	}
}

func Test_toHostname(t *testing.T) {
	tests := []struct {
		name string
		addr string
		want string
	}{
		{
			addr: "http://test.example.com",
			want: "test.example.com",
		},
		{
			addr: "http://test.example.com/",
			want: "test.example.com",
		},
		{
			addr: "http://test.example.com/foo/bar",
			want: "test.example.com",
		},
		{
			addr: "https://test.example.com",
			want: "test.example.com",
		},
		{
			addr: "https://test.example.com/",
			want: "test.example.com",
		},
		{
			addr: "http://test.example.com/foo/bar",
			want: "test.example.com",
		},
		{
			addr: "test.example.com",
			want: "test.example.com",
		},
		{
			addr: "test.example.com/foo/bar/",
			want: "test.example.com",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ToHostname(tt.addr); got != tt.want {
				t.Errorf("toHostname() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestConfig_Path(t *testing.T) {
	mockedPath := "testdata/valid_auths_config.json"
	config, err := Load(mockedPath)
	if err != nil {
		t.Fatal("Load() error =", err)
	}
	if got := config.Path(); got != mockedPath {
		t.Errorf("Config.Path() = %v, want %v", got, mockedPath)
	}
}

func TestNewConfig(t *testing.T) {
	cfg := NewConfig()
	if cfg == nil {
		t.Fatal("NewConfig() returned nil")
	}
	if cfg.Path() != "" {
		t.Errorf("NewConfig().Path() = %v, want empty", cfg.Path())
	}
	if cfg.IsAuthConfigured() {
		t.Error("NewConfig().IsAuthConfigured() = true, want false")
	}
}

func TestNewConfigWithPath(t *testing.T) {
	path := "/tmp/test-config.json"
	cfg := NewConfigWithPath(path)
	if cfg == nil {
		t.Fatal("NewConfigWithPath() returned nil")
	}
	if cfg.Path() != path {
		t.Errorf("NewConfigWithPath().Path() = %v, want %v", cfg.Path(), path)
	}
}

func TestConfig_SetAuthConfig(t *testing.T) {
	cfg := NewConfig()

	serverAddress := "registry.example.com"
	authCfg := AuthConfig{
		Username: "testuser",
		Password: "testpass",
	}

	// SetAuthConfig should not return error
	if err := cfg.SetAuthConfig(serverAddress, authCfg); err != nil {
		t.Fatalf("SetAuthConfig() error = %v", err)
	}

	// Verify it was set
	got, err := cfg.GetAuthConfig(serverAddress)
	if err != nil {
		t.Fatalf("GetAuthConfig() error = %v", err)
	}
	if got.Username != authCfg.Username || got.Password != authCfg.Password {
		t.Errorf("GetAuthConfig() = %v, want %v", got, authCfg)
	}

	// Verify no file operations happened (no path configured)
	if cfg.Path() != "" {
		t.Error("Config should have no path")
	}
}

func TestConfig_SetCredentialHelper(t *testing.T) {
	cfg := NewConfig()

	serverAddress := "registry.example.com"
	helper := "docker-credential-test"

	cfg.SetCredentialHelper(serverAddress, helper)

	got, _ := cfg.GetCredentialHelper(serverAddress)
	if got != helper {
		t.Errorf("GetCredentialHelper() = %v, want %v", got, helper)
	}

	// Verify CredentialHelpers returns a copy
	helpers := cfg.CredentialHelpers()
	if helpers[serverAddress] != helper {
		t.Errorf("CredentialHelpers()[%s] = %v, want %v", serverAddress, helpers[serverAddress], helper)
	}
}

func TestConfig_SetCredentialHelper_Save(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(configPath, []byte(`{"credHelpers":{"gcr.io":"gcr"}}`), 0600); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}
	cfg, err := Load(configPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	cfg.SetCredentialHelper("registry.example.com", "docker-credential-test")
	if err := cfg.Save(); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	loaded, err := Load(configPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	want := map[string]string{
		"gcr.io":               "gcr",
		"registry.example.com": "docker-credential-test",
	}
	if got := loaded.CredentialHelpers(); !reflect.DeepEqual(got, want) {
		t.Errorf("CredentialHelpers() after Save() = %v, want %v", got, want)
	}
}

func TestConfig_RemoveAuthConfig_caseVariants(t *testing.T) {
	cfg := NewConfig()

	authCfg := AuthConfig{
		Username: "CASEUSER",
		Password: "CASEPASS",
	}

	if err := cfg.SetAuthConfig("localhost:5020", authCfg); err != nil {
		t.Fatalf("SetAuthConfig() error = %v", err)
	}

	// Simulate legacy duplicate entries with different casing.
	cfg.authsCache["LOCALHOST:5020"] = cfg.authsCache["localhost:5020"]

	cfg.RemoveAuthConfig("LocalHost:5020")

	if len(cfg.authsCache) != 0 {
		t.Errorf("len(authsCache) = %d, want 0", len(cfg.authsCache))
	}

	got, err := cfg.GetAuthConfig("localhost:5020")
	if err != nil {
		t.Fatalf("GetAuthConfig() error = %v", err)
	}

	if !reflect.DeepEqual(got, AuthConfig{}) {
		t.Errorf("GetAuthConfig() = %v, want empty", got)
	}
}

func TestConfig_Save_NoPath(t *testing.T) {
	cfg := NewConfig()

	err := cfg.Save()
	if !errors.Is(err, ErrNoConfigPath) {
		t.Errorf("Save() error = %v, want %v", err, ErrNoConfigPath)
	}
}

func TestConfig_SetPath_AndSave(t *testing.T) {
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.json")

	cfg := NewConfig()

	// Set some auth
	serverAddress := "registry.example.com"
	authCfg := AuthConfig{
		Username: "testuser",
		Password: "testpass",
	}
	if err := cfg.SetAuthConfig(serverAddress, authCfg); err != nil {
		t.Fatalf("SetAuthConfig() error = %v", err)
	}

	// Set path and save
	cfg.SetPath(configPath)
	if err := cfg.Save(); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	// Verify file was created and can be loaded
	loaded, err := Load(configPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	got, err := loaded.GetAuthConfig(serverAddress)
	if err != nil {
		t.Fatalf("GetAuthConfig() error = %v", err)
	}
	if got.Username != authCfg.Username || got.Password != authCfg.Password {
		t.Errorf("Loaded GetAuthConfig() = %v, want %v", got, authCfg)
	}
}

func TestConfig_ProgrammaticConfig_NoFileIO(t *testing.T) {
	// This test demonstrates creating a config entirely in memory
	// without any file I/O - useful for CLI tools
	cfg := NewConfig()

	// Configure multiple registries
	registries := map[string]AuthConfig{
		"registry1.example.com": {Username: "user1", Password: "pass1"},
		"registry2.example.com": {Username: "user2", Password: "pass2"},
		"registry3.example.com": {IdentityToken: "token123"},
	}

	for addr, auth := range registries {
		if err := cfg.SetAuthConfig(addr, auth); err != nil {
			t.Fatalf("SetAuthConfig(%s) error = %v", addr, err)
		}
	}

	// Set credential helpers
	cfg.SetCredentialHelper("gcr.io", "docker-credential-gcr")
	cfg.SetCredentialHelper("123456789.dkr.ecr.us-west-2.amazonaws.com", "docker-credential-ecr-login")

	// Set credentials store
	cfg.SetCredentialsStore("osxkeychain")

	// Verify all settings
	if !cfg.IsAuthConfigured() {
		t.Error("IsAuthConfigured() = false, want true")
	}

	for addr, want := range registries {
		got, err := cfg.GetAuthConfig(addr)
		if err != nil {
			t.Errorf("GetAuthConfig(%s) error = %v", addr, err)
			continue
		}
		if got.Username != want.Username || got.Password != want.Password || got.IdentityToken != want.IdentityToken {
			t.Errorf("GetAuthConfig(%s) = %v, want %v", addr, got, want)
		}
	}

	if got, _ := cfg.GetCredentialHelper("gcr.io"); got != "docker-credential-gcr" {
		t.Errorf("GetCredentialHelper(gcr.io) = %v, want docker-credential-gcr", got)
	}

	if got := cfg.CredentialsStore(); got != "osxkeychain" {
		t.Errorf("CredentialsStore() = %v, want osxkeychain", got)
	}
}

func TestConfig_GetAuthConfigHierarchical_dockerHubForms(t *testing.T) {
	alias := AuthConfig{Auth: "YWxpYXM6cGFzcw=="}
	tests := []struct {
		serverAddress string
		want          AuthConfig
	}{
		{"https://index.docker.io/v1/", alias},
		// only the exact key falls back to docker.io
		{"https://index.docker.io/v1", AuthConfig{}},
		{"http://index.docker.io/v1/", AuthConfig{}},
		{"index.docker.io/v1/", AuthConfig{}},
		{"https://INDEX.DOCKER.IO/v1/", AuthConfig{}},
		{"registry-1.docker.io", AuthConfig{}},
	}
	for _, tt := range tests {
		t.Run(tt.serverAddress, func(t *testing.T) {
			cfg := NewConfig()
			if err := cfg.SetAuthConfig("docker.io", alias); err != nil {
				t.Fatalf("SetAuthConfig() error = %v", err)
			}
			got, err := cfg.GetAuthConfigHierarchical(tt.serverAddress)
			if err != nil {
				t.Fatalf("GetAuthConfigHierarchical() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("GetAuthConfigHierarchical() = %v, want %v", got, tt.want)
			}
		})
	}
}

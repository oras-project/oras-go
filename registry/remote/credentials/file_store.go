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
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/oras-project/oras-go/v3/registry/remote/internal/configfile"
)

// dockerHubRegistry is the auths key that containers-auth.json uses for Docker
// Hub, where Docker uses [configfile.DockerHubServerAddress].
const dockerHubRegistry = "docker.io"

// FileStore implements a credentials store using the docker configuration file
// to keep the credentials in plain-text.
//
// Reference: https://docs.docker.com/engine/reference/commandline/cli/#docker-cli-configuration-file-configjson-properties
type FileStore struct {
	// DisablePut disables putting credentials in plaintext.
	// If DisablePut is set to true, Put() will return ErrPlaintextPutDisabled.
	DisablePut bool

	// Hierarchical enables longest-prefix namespace matching when reading
	// credentials, as used by containers-auth.json (Podman/Buildah). When
	// false (default), exact hostname matching is used, as in Docker
	// config.json. Put and Delete always use the exact server address as the
	// key, except for Docker Hub.
	//
	// The Docker Hub server address "https://index.docker.io/v1/" also stands
	// for the "docker.io" key that Podman uses: Get prefers "docker.io", Put
	// saves the credential under "docker.io" only, and Delete removes both.
	Hierarchical bool

	config ConfigFile
}

var (
	// ErrPlaintextPutDisabled is returned by Put() when DisablePut is set
	// to true.
	ErrPlaintextPutDisabled = errors.New("putting plaintext credentials is disabled")
	// ErrBadCredentialFormat is returned by Put() when the credential format
	// is bad.
	ErrBadCredentialFormat = errors.New("bad credential format")
)

// NewFileStore creates a new file credentials store.
//
// Reference: https://docs.docker.com/engine/reference/commandline/cli/#docker-cli-configuration-file-configjson-properties
func NewFileStore(configPath string) (*FileStore, error) {
	cfg, err := configfile.Load(configPath)
	if err != nil {
		return nil, err
	}
	return newFileStore(cfg), nil
}

// newFileStore creates a file credentials store based on the given config instance.
func newFileStore(cfg ConfigFile) *FileStore {
	return &FileStore{config: cfg}
}

// Get retrieves credentials from the store for the given server address.
func (fs *FileStore) Get(_ context.Context, serverAddress string) (Credential, error) {
	for _, key := range fs.authKeys(serverAddress) {
		getAuthConfig := fs.config.GetAuthConfig
		if fs.Hierarchical && key == serverAddress {
			// Any other key is an alias, which has no parent namespace.
			getAuthConfig = fs.config.GetAuthConfigHierarchical
		}
		authCfg, err := getAuthConfig(key)
		if err != nil {
			return EmptyCredential, err
		}
		cred, err := NewCredential(authCfg)
		if err != nil {
			return EmptyCredential, err
		}
		if cred != EmptyCredential {
			return cred, nil
		}
	}
	return EmptyCredential, nil
}

// authKeys returns the auths keys that may hold the credential for
// serverAddress, in order of preference. The first one is the key to write.
func (fs *FileStore) authKeys(serverAddress string) []string {
	if fs.Hierarchical && serverAddress == configfile.DockerHubServerAddress {
		return []string{dockerHubRegistry, serverAddress}
	}
	return []string{serverAddress}
}

// MatchesNamespace reports whether Get performs most-specific-first namespace
// matching for serverAddress. It does when fs.Hierarchical is set.
//
// MatchesNamespace implements [NamespaceMatcher].
func (fs *FileStore) MatchesNamespace(string) bool {
	return fs.Hierarchical
}

// Put saves credentials into the store for the given server address.
// Returns ErrPlaintextPutDisabled if fs.DisablePut is set to true.
func (fs *FileStore) Put(_ context.Context, serverAddress string, cred Credential) error {
	if fs.DisablePut {
		return ErrPlaintextPutDisabled
	}
	if err := validateCredentialFormat(cred); err != nil {
		return err
	}

	authCfg := NewAuthConfig(
		cred.Username,
		cred.Password,
		cred.RefreshToken,
		cred.AccessToken,
	)

	// Save the preferred key before removing the others. If a removal fails,
	// Get already returns the new credential.
	keys := fs.authKeys(serverAddress)
	if err := fs.config.PutAuthConfig(keys[0], authCfg); err != nil {
		return err
	}
	for _, key := range keys[1:] {
		if err := fs.config.DeleteAuthConfig(key); err != nil {
			return err
		}
	}
	return nil
}

// Delete removes credentials from the store for the given server address.
func (fs *FileStore) Delete(_ context.Context, serverAddress string) error {
	// Remove the preferred key last. If a removal fails, Get keeps returning
	// the same credential instead of switching to another one.
	for _, key := range slices.Backward(fs.authKeys(serverAddress)) {
		if err := fs.config.DeleteAuthConfig(key); err != nil {
			return err
		}
	}
	return nil
}

// validateCredentialFormat validates the format of cred.
func validateCredentialFormat(cred Credential) error {
	if strings.ContainsRune(cred.Username, ':') {
		// Username and password will be encoded in the base64(username:password)
		// format in the file. The decoded result will be wrong if username
		// contains colon(s).
		return fmt.Errorf("%w: colons(:) are not allowed in username", ErrBadCredentialFormat)
	}
	return nil
}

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
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/oras-project/oras-go/v3/registry/remote/credentials"
	"github.com/oras-project/oras-go/v3/registry/remote/internal/configpaths"
	"github.com/oras-project/oras-go/v3/registry/remote/internal/dockerhub"
	"github.com/oras-project/oras-go/v3/registry/remote/policy"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
)

// Configs holds configuration loaded from Docker config.json, containers
// auth.json, registries.conf, policy.json, registries.d, and
// containers-certs.d. Pointer fields are nil if the corresponding file was not
// found.
type Configs struct {
	// DockerConfig is the loaded Docker config.json, or nil if not found.
	DockerConfig *Config

	// ContainersAuthConfig is the first loaded containers auth.json
	// (Podman/Buildah format), or nil if none were found. It is the same
	// pointer as ContainersAuthConfigs[0] when that slice is non-empty.
	// The auth.json format is identical to Docker config.json but uses
	// hierarchical namespace matching via GetAuthConfigHierarchical().
	// CredentialStore ignores it when ContainersAuthConfigs is non-empty.
	ContainersAuthConfig *Config

	// ContainersAuthConfigs is every loaded containers auth.json, in search
	// order (primary then fallbacks). Credential lookup uses the first file
	// that has a match. Nil or empty if none were found.
	ContainersAuthConfigs []*Config

	// RegistriesConfig is the loaded registries.conf, or nil if not found.
	RegistriesConfig *RegistriesConfig

	// PolicyConfig is the loaded containers-policy.json, or nil if not found.
	PolicyConfig *policy.Policy

	// RegistriesDConfig is the loaded registries.d signature storage config,
	// or nil if no configuration was found.
	RegistriesDConfig *RegistriesDConfig

	// CertsDirPaths is the resolved list of base directories for
	// containers-certs.d certificate discovery.
	CertsDirPaths []string

	// PreferContainersAuth checks containers auth.json files before Docker
	// config.json and writes new credentials to the first auth.json, matching
	// containers/image (podman, buildah, skopeo). By default Docker config is
	// checked and written first, and auth.json files are read-only fallbacks.
	// Copied from [LoadConfigsOptions] by [LoadConfigsWithOptions]. See
	// [LoadConfigsOptions.PreferContainersAuth] for the Linux primary path.
	PreferContainersAuth bool
}

// LoadConfigsOptions configures LoadConfigs behavior.
type LoadConfigsOptions struct {
	// Strategy selects the configuration file path resolution approach.
	// Default (zero value) is [StrategyContainersImage].
	// Setting this to [StrategyUAPI] is EXPERIMENTAL and may change as
	// the upstream UAPI specification evolves.
	Strategy Strategy

	// DockerConfigPath overrides the Docker config.json path.
	// When empty, the default path is used ($DOCKER_CONFIG/config.json
	// or $HOME/.docker/config.json).
	DockerConfigPath string

	// PreferContainersAuth checks containers auth.json files before Docker
	// config.json and writes new credentials to the first auth.json, matching
	// containers/image (podman, buildah, skopeo). By default Docker config is
	// checked and written first, and auth.json files are read-only fallbacks.
	// Additional auth.json fallback paths are loaded only when this is true.
	// On Linux with [StrategyContainersImage], it also uses the containers/image
	// primary path: $XDG_RUNTIME_DIR/containers/auth.json when that variable
	// is set (even if the file is missing; the primary is skipped if the
	// runtime directory is missing), or /run/containers/<uid>/auth.json when
	// unset. Non-Linux platforms and [StrategyUAPI] keep their usual primary
	// path. Missing auth.json files are not created.
	PreferContainersAuth bool

	// ContainersAuthPath overrides the containers auth.json path.
	// When set, only that file is loaded (no fallbacks). When empty, the
	// strategy's primary path is used; fallbacks are searched only when
	// PreferContainersAuth is also set.
	ContainersAuthPath string

	// RegistriesConfigPath overrides the registries.conf path.
	// When empty, the system default locations are searched.
	RegistriesConfigPath string

	// PolicyConfigPath overrides the containers-policy.json path.
	// When empty, the default locations are searched based on the Strategy.
	PolicyConfigPath string

	// RegistriesDPath overrides the registries.d directory path.
	// When empty, the system default locations are searched.
	RegistriesDPath string

	// CertsDirPaths overrides the containers-certs.d base directories.
	// When empty, the default paths are used based on the Strategy.
	CertsDirPaths []string
}

// LoadConfigs loads Docker config.json, containers auth.json, registries.conf,
// policy.json, registries.d, and containers-certs.d from their default
// locations. Missing files are silently skipped.
// Returns an error only if a file exists but cannot be parsed.
func LoadConfigs() (*Configs, error) {
	return LoadConfigsWithOptions(LoadConfigsOptions{})
}

// LoadConfigsWithOptions loads configs from specified or default paths.
// Missing files are silently skipped.
// Returns an error only if a file exists but cannot be parsed.
func LoadConfigsWithOptions(opts LoadConfigsOptions) (*Configs, error) {
	return loadConfigsWithResolver(opts, configpaths.NewResolver(configpaths.Strategy(opts.Strategy)))
}

func loadConfigsWithResolver(opts LoadConfigsOptions, resolver configpaths.PathResolver) (*Configs, error) {
	result := &Configs{PreferContainersAuth: opts.PreferContainersAuth}

	// Load Docker config.
	dockerPath := opts.DockerConfigPath
	if dockerPath == "" {
		var err error
		dockerPath, err = resolver.DockerConfigPath()
		if err != nil {
			return nil, fmt.Errorf("failed to determine Docker config path: %w", err)
		}
	}
	if _, err := os.Stat(dockerPath); err == nil {
		cfg, err := Load(dockerPath)
		if err != nil {
			return nil, err
		}
		result.DockerConfig = cfg
	}

	// Load containers auth.json files.
	var authCandidates []string
	var authPrimary string
	if opts.ContainersAuthPath != "" {
		authCandidates = []string{opts.ContainersAuthPath}
	} else {
		if authPath, err := resolver.AuthPrimaryPath(opts.PreferContainersAuth); err == nil {
			authPrimary = authPath
			authCandidates = append(authCandidates, authPath)
		}
		if opts.PreferContainersAuth {
			authCandidates = append(authCandidates, resolver.AuthFallbackPaths()...)
		}
	}
	var skipDocker []string
	if opts.ContainersAuthPath == "" {
		primary := ""
		if authPrimary != "" {
			primary = filepath.Clean(authPrimary)
		}
		if dockerPath != "" && (primary == "" || filepath.Clean(dockerPath) != primary) {
			skipDocker = append(skipDocker, dockerPath)
		}
		if p, err := resolver.DockerConfigPath(); err == nil && p != "" && (primary == "" || filepath.Clean(p) != primary) {
			skipDocker = append(skipDocker, p)
		}
	}
	authCfgs, err := loadExistingAuthConfigs(authCandidates, skipDocker)
	if err != nil {
		return nil, err
	}
	if len(authCfgs) > 0 {
		result.ContainersAuthConfigs = authCfgs
		result.ContainersAuthConfig = authCfgs[0]
	}

	// Load registries.conf.
	if opts.RegistriesConfigPath != "" {
		if _, err := os.Stat(opts.RegistriesConfigPath); err == nil {
			cfg, err := LoadRegistriesConfig(opts.RegistriesConfigPath)
			if err != nil {
				return nil, err
			}
			result.RegistriesConfig = cfg
		}
	} else {
		var cfg *RegistriesConfig
		var err error
		if opts.Strategy == StrategyContainersImage {
			cfg, err = LoadSystemRegistriesConfig()
		} else {
			cfg, err = LoadSystemRegistriesConfigWithStrategy(opts.Strategy)
		}
		if err != nil {
			if !errors.Is(err, ErrRegistriesConfigNotFound) {
				return nil, err
			}
		} else {
			result.RegistriesConfig = cfg
		}
	}

	// Load policy config.
	policyPath := opts.PolicyConfigPath
	if policyPath == "" {
		policyPaths := resolver.PolicyPaths()
		for _, p := range policyPaths {
			if _, err := os.Stat(p); err == nil {
				policyPath = p
				break
			}
		}
	}
	if policyPath != "" {
		if _, err := os.Stat(policyPath); err == nil {
			pol, err := policy.LoadPolicy(policyPath)
			if err != nil {
				return nil, err
			}
			result.PolicyConfig = pol
		}
	}

	// Load registries.d signature storage config.
	if opts.RegistriesDPath != "" {
		if _, err := os.Stat(opts.RegistriesDPath); err == nil {
			cfg, err := loadRegistriesDDir(nil, opts.RegistriesDPath)
			if err != nil {
				return nil, err
			}
			result.RegistriesDConfig = cfg
		}
	} else {
		var cfg *RegistriesDConfig
		var err error
		if opts.Strategy == StrategyContainersImage {
			cfg, err = LoadSystemRegistriesDConfig()
		} else {
			cfg, err = LoadSystemRegistriesDConfigWithStrategy(opts.Strategy)
		}
		if err != nil {
			return nil, err
		}
		if cfg.DefaultDocker != nil || len(cfg.Docker) > 0 {
			result.RegistriesDConfig = cfg
		}
	}

	// Populate certs.d paths.
	if len(opts.CertsDirPaths) > 0 {
		result.CertsDirPaths = opts.CertsDirPaths
	} else {
		result.CertsDirPaths = defaultCertsDirPathsWithStrategy(opts.Strategy)
	}

	return result, nil
}

// RegistryProperties creates a [properties.Registry] for the given reference
// string by combining settings from RegistriesConfig and CertsDir.
//
// It performs the following steps:
//  1. Creates base properties from RegistriesConfig (or plain reference parsing
//     if RegistriesConfig is nil).
//  2. Loads and applies TLS certificates from CertsDirPaths for the resolved
//     registry host and any configured mirrors.
func (c *Configs) RegistryProperties(ref string) (*properties.Registry, error) {
	props, err := NewRegistryProperties(ref, c.RegistriesConfig)
	if err != nil {
		return nil, err
	}

	if len(c.CertsDirPaths) > 0 {
		if err := applyCertsDir(props.Reference.Host(), c.CertsDirPaths, &props.Transport); err != nil {
			return nil, err
		}
		for i := range props.Mirrors {
			mirrorHost := (properties.Reference{Registry: props.Mirrors[i].Location}).Host()
			if err := applyCertsDir(mirrorHost, c.CertsDirPaths, &props.Mirrors[i].Transport); err != nil {
				return nil, err
			}
		}
	}

	return props, nil
}

func applyCertsDir(host string, certsDirPaths []string, transport *properties.Transport) error {
	if host == "" {
		return nil
	}
	certs, err := LoadCertsDirFromPaths(host, certsDirPaths)
	if err != nil {
		return fmt.Errorf("failed to load certs for %s: %w", host, err)
	}
	if certs != nil {
		certs.ApplyToTransport(transport)
	}
	return nil
}

// PolicyEvaluator creates a [policy.Evaluator] from the loaded policy config.
// Returns (nil, nil) if no policy configuration was loaded.
func (c *Configs) PolicyEvaluator(opts ...policy.EvaluatorOption) (*policy.Evaluator, error) {
	if c.PolicyConfig == nil {
		return nil, nil
	}
	return policy.NewEvaluator(c.PolicyConfig, opts...)
}

// CredentialStore creates a [credentials.Store] from loaded Docker config and
// containers auth.json files. Missing auth.json files are not created.
//
// By default Docker config is the primary store and each containers auth.json
// is a hierarchical fallback. Get searches in that order: for a namespaced key
// it walks every namespace of one store before moving to the next, returning
// the first non-empty credential, so a registry-level and a repository-level
// lookup prefer the same file. Put and Delete change the primary store only.
// Delete then returns an error wrapping [credentials.ErrCredentialsRemain] if a
// fallback auth.json still provides a credential for the same key. A credential
// for a parent or child namespace is not reported. The returned value is the
// single store when only one is loaded, or else wraps
// [credentials.NewStoreWithFallbacks].
//
// When [Configs.PreferContainersAuth] is set, containers auth.json files are
// checked first, in search order, then Docker config. Get uses the first store
// with a match. Put writes the first store. Delete removes from all stores. An
// auth.json with no credentials configured uses the platform's default native
// store, as [credentials.NewStoreFromConfig] does. A helper that fails erase,
// or reports not-found in a non-standard way, makes Delete return that error
// after the other stores are still cleared.
//
// Returns an error if neither a containers auth.json nor DockerConfig is loaded.
func (c *Configs) CredentialStore(opts credentials.StoreOptions) (credentials.Store, error) {
	authCfgs := c.ContainersAuthConfigs
	if len(authCfgs) == 0 && c.ContainersAuthConfig != nil {
		authCfgs = []*Config{c.ContainersAuthConfig}
	}
	authOpts := opts
	authOpts.Hierarchical = true
	exactOpts := opts
	exactOpts.Hierarchical = false
	var authStores []credentials.Store
	var fallbacks []authFallback
	for _, cfg := range authCfgs {
		store := credentials.NewStoreFromConfig(cfg, authOpts)
		authStores = append(authStores, store)
		fallbacks = append(fallbacks, authFallback{
			path:  cfg.Path(),
			store: store,
			exact: credentials.NewStoreFromConfig(cfg, exactOpts),
		})
	}

	var stores []credentials.Store
	if c.PreferContainersAuth {
		stores = append(stores, authStores...)
		if c.DockerConfig != nil {
			stores = append(stores, credentials.NewStoreFromConfig(c.DockerConfig, opts))
		}
	} else {
		if c.DockerConfig != nil {
			stores = append(stores, credentials.NewStoreFromConfig(c.DockerConfig, opts))
		}
		stores = append(stores, authStores...)
	}

	if len(stores) == 0 {
		return nil, fmt.Errorf("no credential configurations found")
	}
	if len(stores) == 1 {
		return stores[0], nil
	}
	inner := credentials.NewStoreWithFallbacks(stores[0], stores[1:]...)
	if !c.PreferContainersAuth {
		if c.DockerConfig == nil {
			// The first auth.json is the primary store.
			fallbacks = fallbacks[1:]
		}
		return &sourceOrderStore{Store: inner, stores: stores, fallbacks: fallbacks}, nil
	}
	return &credentialStore{inner: inner, stores: stores}, nil
}

// sourceOrderStore wraps the default fallback store so that a namespaced Get
// walks every namespace of one store before moving to the next. Put is forwarded
// to the embedded fallback store (primary only). Delete also changes only the
// primary store, but reports a credential that remains in a fallback.
type sourceOrderStore struct {
	credentials.Store
	stores    []credentials.Store
	fallbacks []authFallback
}

// authFallback is a containers auth.json that is read but never written.
type authFallback struct {
	path string
	// store is the hierarchical store that Get uses. It also reads both Docker
	// Hub keys, but a namespaced key can match a parent namespace.
	store credentials.Store
	// exact never matches a parent namespace. It also accepts legacy keys with
	// a scheme, such as "https://registry.example.com", which store ignores.
	exact credentials.Store
}

// hasCredential reports whether the auth.json provides a credential for
// serverAddress itself, not for a parent namespace.
func (f authFallback) hasCredential(ctx context.Context, serverAddress string) (bool, error) {
	store := f.store
	if strings.Contains(serverAddress, "/") && !dockerhub.IsServerAddress(serverAddress) {
		// Only a namespaced key can match a parent.
		store = f.exact
	}
	cred, err := store.Get(ctx, serverAddress)
	if err != nil {
		return false, err
	}
	return cred != credentials.EmptyCredential, nil
}

var _ credentials.NamespaceMatcher = (*sourceOrderStore)(nil)

func (s *sourceOrderStore) Get(ctx context.Context, serverAddress string) (credentials.Credential, error) {
	res, ok := namespacedResource(serverAddress)
	if !ok {
		return s.Store.Get(ctx, serverAddress)
	}
	for _, store := range s.stores {
		cred, err := remote.NewCredentialFunc(store)(ctx, res)
		if err != nil {
			return credentials.EmptyCredential, err
		}
		if cred != credentials.EmptyCredential {
			return cred, nil
		}
	}
	return credentials.EmptyCredential, nil
}

// Delete removes the credential from the primary store, then checks the
// fallbacks. The check comes second because a fallback may use the same
// credential helper as the primary store.
func (s *sourceOrderStore) Delete(ctx context.Context, serverAddress string) error {
	if err := s.Store.Delete(ctx, serverAddress); err != nil {
		return err
	}
	var errs []error
	for _, fallback := range s.fallbacks {
		found, err := fallback.hasCredential(ctx, serverAddress)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to check %s for remaining credentials: %w", fallback.path, err))
		} else if found {
			errs = append(errs, fmt.Errorf("%w: %s is still available from %s", credentials.ErrCredentialsRemain, serverAddress, fallback.path))
		}
	}
	return errors.Join(errs...)
}

func (s *sourceOrderStore) MatchesNamespace(serverAddress string) bool {
	_, ok := namespacedResource(serverAddress)
	return ok
}

// namespacedResource splits a "host/path" key back into a resource. It reports
// false for a bare host, Docker Hub sentinel and alias keys, and invalid paths.
func namespacedResource(serverAddress string) (properties.Resource, bool) {
	host, path, ok := strings.Cut(serverAddress, "/")
	if !ok || host == "" {
		return properties.Resource{}, false
	}
	lowerHost := strings.ToLower(host)
	if dockerhub.IsServerAddress("https://"+lowerHost+"/"+path+"/") || dockerhub.ServerAddressFromRegistry(lowerHost) != lowerHost {
		return properties.Resource{}, false
	}
	if err := (properties.Reference{Repository: path}).ValidateRepository(); err != nil {
		return properties.Resource{}, false
	}
	return properties.Resource{Registry: host, Path: path}, true
}

// credentialStore wraps a fallback store so Get and Put keep first-store
// semantics while Delete removes the credential from every store.
type credentialStore struct {
	inner  credentials.Store
	stores []credentials.Store
}

var (
	_ credentials.Store            = (*credentialStore)(nil)
	_ credentials.NamespaceMatcher = (*credentialStore)(nil)
)

func (s *credentialStore) Get(ctx context.Context, serverAddress string) (credentials.Credential, error) {
	return s.inner.Get(ctx, serverAddress)
}

func (s *credentialStore) Put(ctx context.Context, serverAddress string, cred credentials.Credential) error {
	return s.inner.Put(ctx, serverAddress, cred)
}

func (s *credentialStore) Delete(ctx context.Context, serverAddress string) error {
	var errs []error
	for _, store := range s.stores {
		if err := store.Delete(ctx, serverAddress); err != nil && !errors.Is(err, credentials.ErrCredentialsNotFound) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// MatchesNamespace reports whether Get performs most-specific-first namespace
// matching for serverAddress. It delegates to the inner fallback store so
// [NewCredentialFunc] keeps the same type-assertion behavior.
func (s *credentialStore) MatchesNamespace(serverAddress string) bool {
	matcher, ok := s.inner.(credentials.NamespaceMatcher)
	return ok && matcher.MatchesNamespace(serverAddress)
}

// loadExistingAuthConfigs Stat+Loads each candidate that exists. Paths are
// deduped with filepath.Clean. skipDocker paths (the effective Docker config
// and the resolver default) are compared with filepath.Clean and omitted so
// Docker credentials stay on DockerConfig. Missing files are skipped; a file
// that exists but cannot be parsed is an error. Missing paths are never
// passed to Load.
func loadExistingAuthConfigs(candidates []string, skipDocker []string) ([]*Config, error) {
	skip := make(map[string]struct{}, len(skipDocker))
	for _, p := range skipDocker {
		if p != "" {
			skip[filepath.Clean(p)] = struct{}{}
		}
	}
	seen := make(map[string]struct{}, len(candidates))
	var cfgs []*Config
	for _, p := range candidates {
		if p == "" {
			continue
		}
		cleaned := filepath.Clean(p)
		if _, dup := seen[cleaned]; dup {
			continue
		}
		seen[cleaned] = struct{}{}
		if _, skipDockerPath := skip[cleaned]; skipDockerPath {
			continue
		}
		if _, err := os.Stat(p); err != nil {
			continue
		}
		cfg, err := Load(p)
		if err != nil {
			return nil, err
		}
		cfgs = append(cfgs, cfg)
	}
	return cfgs, nil
}

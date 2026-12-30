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

// Package dockerhub holds the names of Docker Hub and the conversions between
// them.
//
// All comparisons are exact. Callers that accept other spellings, such as
// upper case or a missing scheme, normalize them first.
package dockerhub

const (
	// Registry is the name of Docker Hub in references. It is also the auths
	// key that containers-auth.json uses.
	Registry = "docker.io"
	// Host is the host that serves the registry API of Docker Hub.
	Host = "registry-1.docker.io"
	// ServerAddress is the auths key that Docker uses for Docker Hub.
	// See: https://github.com/moby/moby/blob/v24.0.2/registry/config.go#L25-L48
	ServerAddress = "https://index.docker.io/v1/"
)

// HostFromRegistry returns the host to dial for registry: [Host] for
// [Registry], and registry itself otherwise.
func HostFromRegistry(registry string) string {
	if registry == Registry {
		return Host
	}
	return registry
}

// RegistryFromHost returns the registry name for host: [Registry] for [Host],
// and host itself otherwise.
func RegistryFromHost(host string) string {
	if host == Host {
		return Registry
	}
	return host
}

// ServerAddressFromHost returns the credential store key for host:
// [ServerAddress] for [Host], and host itself otherwise. Unlike
// [ServerAddressFromRegistry], it does not map [Registry].
func ServerAddressFromHost(host string) string {
	if host == Host {
		return ServerAddress
	}
	return host
}

// ServerAddressFromRegistry returns the credential store key for registry:
// [ServerAddress] for [Registry] and [Host], and registry itself otherwise.
func ServerAddressFromRegistry(registry string) string {
	return ServerAddressFromHost(HostFromRegistry(registry))
}

// IsServerAddress reports whether serverAddress is [ServerAddress].
func IsServerAddress(serverAddress string) bool {
	return serverAddress == ServerAddress
}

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

package dockerhub

import "testing"

func TestConversions(t *testing.T) {
	tests := []struct {
		name                      string
		hostFromRegistry          string
		registryFromHost          string
		serverAddressFromHost     string
		serverAddressFromRegistry string
		isServerAddress           bool
	}{
		{"docker.io", "registry-1.docker.io", "docker.io", "docker.io", "https://index.docker.io/v1/", false},
		{"registry-1.docker.io", "registry-1.docker.io", "docker.io", "https://index.docker.io/v1/", "https://index.docker.io/v1/", false},
		{"https://index.docker.io/v1/", "https://index.docker.io/v1/", "https://index.docker.io/v1/", "https://index.docker.io/v1/", "https://index.docker.io/v1/", true},
		// other names and spellings are returned as they are
		{"DOCKER.IO", "DOCKER.IO", "DOCKER.IO", "DOCKER.IO", "DOCKER.IO", false},
		{"docker.io:443", "docker.io:443", "docker.io:443", "docker.io:443", "docker.io:443", false},
		{"https://index.docker.io/v1", "https://index.docker.io/v1", "https://index.docker.io/v1", "https://index.docker.io/v1", "https://index.docker.io/v1", false},
		{"example.com", "example.com", "example.com", "example.com", "example.com", false},
		{"", "", "", "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := HostFromRegistry(tt.name); got != tt.hostFromRegistry {
				t.Errorf("HostFromRegistry() = %q, want %q", got, tt.hostFromRegistry)
			}
			if got := RegistryFromHost(tt.name); got != tt.registryFromHost {
				t.Errorf("RegistryFromHost() = %q, want %q", got, tt.registryFromHost)
			}
			if got := ServerAddressFromHost(tt.name); got != tt.serverAddressFromHost {
				t.Errorf("ServerAddressFromHost() = %q, want %q", got, tt.serverAddressFromHost)
			}
			if got := ServerAddressFromRegistry(tt.name); got != tt.serverAddressFromRegistry {
				t.Errorf("ServerAddressFromRegistry() = %q, want %q", got, tt.serverAddressFromRegistry)
			}
			if got := IsServerAddress(tt.name); got != tt.isServerAddress {
				t.Errorf("IsServerAddress() = %v, want %v", got, tt.isServerAddress)
			}
		})
	}
}

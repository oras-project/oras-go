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

package policy

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/oras-project/oras-go/v3/registry/remote/internal/configpaths"
)

func TestPolicy_GetRequirementsForImage(t *testing.T) {
	tests := []struct {
		name      string
		policy    *Policy
		transport TransportName
		scope     string
		wantType  string
	}{
		{
			name: "global default",
			policy: &Policy{
				Default: PolicyRequirements{&Reject{}},
			},
			transport: TransportNameDocker,
			scope:     "docker.io/library/nginx",
			wantType:  TypeReject,
		},
		{
			name: "transport default",
			policy: &Policy{
				Default: PolicyRequirements{&Reject{}},
				Transports: map[TransportName]TransportScopes{
					TransportNameDocker: {
						"": PolicyRequirements{&InsecureAcceptAnything{}},
					},
				},
			},
			transport: TransportNameDocker,
			scope:     "docker.io/library/nginx",
			wantType:  TypeInsecureAcceptAnything,
		},
		{
			name: "specific scope",
			policy: &Policy{
				Default: PolicyRequirements{&Reject{}},
				Transports: map[TransportName]TransportScopes{
					TransportNameDocker: {
						"":                        PolicyRequirements{&InsecureAcceptAnything{}},
						"docker.io/library/nginx": PolicyRequirements{&Reject{}},
					},
				},
			},
			transport: TransportNameDocker,
			scope:     "docker.io/library/nginx",
			wantType:  TypeReject,
		},
		{
			name: "longest prefix match",
			policy: &Policy{
				Default: PolicyRequirements{&Reject{}},
				Transports: map[TransportName]TransportScopes{
					TransportNameDocker: {
						"docker.io":         PolicyRequirements{&Reject{}},
						"docker.io/library": PolicyRequirements{&InsecureAcceptAnything{}},
					},
				},
			},
			transport: TransportNameDocker,
			scope:     "docker.io/library/nginx",
			wantType:  TypeInsecureAcceptAnything,
		},
		{
			name: "prefix must match at slash boundary",
			policy: &Policy{
				Default: PolicyRequirements{&InsecureAcceptAnything{}},
				Transports: map[TransportName]TransportScopes{
					TransportNameDocker: {
						"docker.io/lib": PolicyRequirements{&Reject{}},
					},
				},
			},
			transport: TransportNameDocker,
			scope:     "docker.io/library/nginx",
			wantType:  TypeInsecureAcceptAnything,
		},
		{
			name: "wildcard subdomain match",
			policy: &Policy{
				Default: PolicyRequirements{&Reject{}},
				Transports: map[TransportName]TransportScopes{
					TransportNameDocker: {
						"*.example.com": PolicyRequirements{&InsecureAcceptAnything{}},
					},
				},
			},
			transport: TransportNameDocker,
			scope:     "sub.example.com/repo",
			wantType:  TypeInsecureAcceptAnything,
		},
		{
			name: "wildcard subdomain match with port",
			policy: &Policy{
				Default: PolicyRequirements{&Reject{}},
				Transports: map[TransportName]TransportScopes{
					TransportNameDocker: {
						"*.example.com": PolicyRequirements{&InsecureAcceptAnything{}},
					},
				},
			},
			transport: TransportNameDocker,
			scope:     "sub.example.com:5000/repo",
			wantType:  TypeInsecureAcceptAnything,
		},
		{
			name: "wildcard does not match non-subdomain",
			policy: &Policy{
				Default: PolicyRequirements{&InsecureAcceptAnything{}},
				Transports: map[TransportName]TransportScopes{
					TransportNameDocker: {
						"*.example.com": PolicyRequirements{&Reject{}},
					},
				},
			},
			transport: TransportNameDocker,
			scope:     "notexample.com/repo",
			wantType:  TypeInsecureAcceptAnything,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reqs := tt.policy.GetRequirementsForImage(tt.transport, tt.scope)
			if len(reqs) == 0 {
				t.Fatal("expected requirements, got none")
			}
			if reqs[0].Type() != tt.wantType {
				t.Errorf("got type %s, want %s", reqs[0].Type(), tt.wantType)
			}
		})
	}
}

func TestPolicy_JSONMarshalUnmarshal(t *testing.T) {
	policy := &Policy{
		Default: PolicyRequirements{&Reject{}},
		Transports: map[TransportName]TransportScopes{
			TransportNameDocker: {
				"": PolicyRequirements{&InsecureAcceptAnything{}},
				"docker.io/library/nginx": PolicyRequirements{
					&PRSignedBy{
						KeyType: "GPGKeys",
						KeyPath: "/path/to/key.gpg",
						SignedIdentity: &SignedIdentity{
							Type: IdentityMatchExact,
						},
					},
				},
			},
		},
	}

	// Marshal
	data, err := json.MarshalIndent(policy, "", "  ")
	if err != nil {
		t.Fatalf("failed to marshal policy: %v", err)
	}

	// Unmarshal
	var unmarshaled Policy
	if err := json.Unmarshal(data, &unmarshaled); err != nil {
		t.Fatalf("failed to unmarshal policy: %v", err)
	}

	// Verify
	if len(unmarshaled.Default) != 1 || unmarshaled.Default[0].Type() != TypeReject {
		t.Error("default requirement not preserved")
	}

	dockerScopes := unmarshaled.Transports[TransportNameDocker]
	if len(dockerScopes[""]) != 1 || dockerScopes[""][0].Type() != TypeInsecureAcceptAnything {
		t.Error("docker default requirement not preserved")
	}

	nginxReqs := dockerScopes["docker.io/library/nginx"]
	if len(nginxReqs) != 1 || nginxReqs[0].Type() != TypeSignedBy {
		t.Error("nginx-specific requirement not preserved")
	}
}

func TestPolicy_SaveAndLoadPolicy(t *testing.T) {
	tmpDir := t.TempDir()
	policyPath := filepath.Join(tmpDir, "policy.json")

	original := &Policy{
		Default: PolicyRequirements{&Reject{}},
		Transports: map[TransportName]TransportScopes{
			TransportNameDocker: {
				"": PolicyRequirements{&InsecureAcceptAnything{}},
			},
		},
	}

	// Save
	if err := original.Save(policyPath); err != nil {
		t.Fatalf("failed to save policy: %v", err)
	}

	// Load
	loaded, err := LoadPolicy(policyPath)
	if err != nil {
		t.Fatalf("failed to load policy: %v", err)
	}

	// Verify
	if len(loaded.Default) != 1 || loaded.Default[0].Type() != TypeReject {
		t.Error("loaded policy default not correct")
	}

	if len(loaded.Transports[TransportNameDocker][""]) != 1 {
		t.Error("loaded policy docker transport not correct")
	}
}

func TestPolicy_Validate(t *testing.T) {
	tests := []struct {
		name    string
		policy  *Policy
		wantErr bool
	}{
		{
			name: "valid policy",
			policy: &Policy{
				Default: PolicyRequirements{&Reject{}},
			},
			wantErr: false,
		},
		{
			name: "empty default requirements",
			policy: &Policy{
				Default: PolicyRequirements{},
			},
			wantErr: true,
		},
		{
			name: "invalid signedBy requirement",
			policy: &Policy{
				Default: PolicyRequirements{
					&PRSignedBy{
						// Missing KeyType
						KeyPath: "/path/to/key.gpg",
					},
				},
			},
			wantErr: true,
		},
		{
			name: "invalid signed identity",
			policy: &Policy{
				Default: PolicyRequirements{
					&PRSignedBy{
						KeyType: "GPGKeys",
						KeyPath: "/path/to/key.gpg",
						SignedIdentity: &SignedIdentity{
							Type: IdentityMatchExactReference,
							// Missing DockerReference
						},
					},
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.policy.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestEvaluator_IsImageAllowed(t *testing.T) {
	tests := []struct {
		name       string
		policy     *Policy
		image      ImageReference
		wantResult bool
		wantErr    bool
	}{
		{
			name: "insecure accept anything",
			policy: &Policy{
				Default: PolicyRequirements{&InsecureAcceptAnything{}},
			},
			image: ImageReference{
				Transport: TransportNameDocker,
				Scope:     "docker.io/library/nginx",
				Reference: "docker.io/library/nginx:latest",
			},
			wantResult: true,
			wantErr:    false,
		},
		{
			name: "reject",
			policy: &Policy{
				Default: PolicyRequirements{&Reject{}},
			},
			image: ImageReference{
				Transport: TransportNameDocker,
				Scope:     "docker.io/library/nginx",
				Reference: "docker.io/library/nginx:latest",
			},
			wantResult: false,
			wantErr:    false,
		},
		{
			name: "signedBy not implemented",
			policy: &Policy{
				Default: PolicyRequirements{
					&PRSignedBy{
						KeyType: "GPGKeys",
						KeyPath: "/path/to/key.gpg",
					},
				},
			},
			image: ImageReference{
				Transport: TransportNameDocker,
				Scope:     "docker.io/library/nginx",
				Reference: "docker.io/library/nginx:latest",
			},
			wantResult: false,
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			evaluator, err := NewEvaluator(tt.policy)
			if err != nil {
				t.Fatalf("failed to create evaluator: %v", err)
			}

			result, err := evaluator.IsImageAllowed(context.Background(), tt.image)
			if (err != nil) != tt.wantErr {
				t.Errorf("IsImageAllowed() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if result != tt.wantResult {
				t.Errorf("IsImageAllowed() = %v, want %v", result, tt.wantResult)
			}
		})
	}
}

func TestRequirement_Validation(t *testing.T) {
	tests := []struct {
		name    string
		req     PolicyRequirement
		wantErr bool
	}{
		{
			name:    "insecure accept anything valid",
			req:     &InsecureAcceptAnything{},
			wantErr: false,
		},
		{
			name:    "reject valid",
			req:     &Reject{},
			wantErr: false,
		},
		{
			name: "signedBy valid",
			req: &PRSignedBy{
				KeyType: "GPGKeys",
				KeyPath: "/path/to/key.gpg",
			},
			wantErr: false,
		},
		{
			name: "signedBy missing keyType",
			req: &PRSignedBy{
				KeyPath: "/path/to/key.gpg",
			},
			wantErr: true,
		},
		{
			name: "signedBy missing key source",
			req: &PRSignedBy{
				KeyType: "GPGKeys",
			},
			wantErr: true,
		},
		{
			name: "sigstoreSigned valid",
			req: &PRSigstoreSigned{
				KeyPath: "/path/to/key.pub",
			},
			wantErr: false,
		},
		{
			name:    "sigstoreSigned missing verification method",
			req:     &PRSigstoreSigned{},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.req.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestGetDefaultPolicyPath(t *testing.T) {
	path, err := GetDefaultPolicyPath()
	if err != nil {
		// On non-Linux without a user policy file, this is expected
		if systemPolicyPath == "" {
			return
		}
		t.Fatalf("GetDefaultPolicyPath() error = %v", err)
	}

	// Should return either user path or system path
	homeDir, _ := os.UserHomeDir()
	userPath := filepath.Join(homeDir, policyConfUserDir, policyConfFileName)
	systemPath := systemPolicyPath

	if path != userPath && path != systemPath {
		t.Errorf("GetDefaultPolicyPath() = %v, want %v or %v", path, userPath, systemPath)
	}
}

func TestGetDefaultPolicyPath_NoHOME(t *testing.T) {
	t.Setenv("HOME", "")
	if _, err := os.UserHomeDir(); err == nil {
		t.Skip("os.UserHomeDir does not read $HOME on this platform")
	}
	if _, err := configpaths.UserHomeDir(); err != nil {
		t.Skip("no account home for the current uid")
	}
	if _, err := GetDefaultPolicyPath(); err != nil && !errors.Is(err, ErrNoPolicyFound) {
		t.Errorf("GetDefaultPolicyPath() error = %v, want nil or %v", err, ErrNoPolicyFound)
	}
}

// Test LoadDefault
func TestLoadDefault(t *testing.T) {
	// Create a temporary policy file in the home directory
	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Skip("Cannot get home directory")
	}

	userPolicyDir := filepath.Join(homeDir, policyConfUserDir)
	userPolicyPath := filepath.Join(userPolicyDir, policyConfFileName)

	// Clean up any existing test policy
	defer os.Remove(userPolicyPath)

	// Create policy directory
	if err := os.MkdirAll(userPolicyDir, 0755); err != nil {
		t.Fatalf("failed to create policy directory: %v", err)
	}

	// Create a test policy
	testPolicy := &Policy{
		Default: PolicyRequirements{&InsecureAcceptAnything{}},
	}
	if err := testPolicy.Save(userPolicyPath); err != nil {
		t.Fatalf("failed to save test policy: %v", err)
	}

	// Test LoadDefault
	loaded, err := LoadDefault()
	if err != nil {
		t.Errorf("LoadDefault() error = %v", err)
	}
	if loaded == nil {
		t.Error("LoadDefault() returned nil policy")
	}
}

// Test ShouldAcceptImage convenience function
func TestShouldAcceptImage(t *testing.T) {
	tests := []struct {
		name       string
		policy     *Policy
		image      ImageReference
		wantResult bool
		wantErr    bool
	}{
		{
			name: "accept image",
			policy: &Policy{
				Default: PolicyRequirements{&InsecureAcceptAnything{}},
			},
			image: ImageReference{
				Transport: TransportNameDocker,
				Scope:     "docker.io/library/nginx",
				Reference: "docker.io/library/nginx:latest",
			},
			wantResult: true,
			wantErr:    false,
		},
		{
			name: "reject image",
			policy: &Policy{
				Default: PolicyRequirements{&Reject{}},
			},
			image: ImageReference{
				Transport: TransportNameDocker,
				Scope:     "docker.io/library/nginx",
				Reference: "docker.io/library/nginx:latest",
			},
			wantResult: false,
			wantErr:    false,
		},
		{
			name:   "nil policy",
			policy: nil,
			image: ImageReference{
				Transport: TransportNameDocker,
				Scope:     "docker.io/library/nginx",
				Reference: "docker.io/library/nginx:latest",
			},
			wantResult: false,
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := ShouldAcceptImage(context.Background(), tt.policy, tt.image)
			if (err != nil) != tt.wantErr {
				t.Errorf("ShouldAcceptImage() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if result != tt.wantResult {
				t.Errorf("ShouldAcceptImage() = %v, want %v", result, tt.wantResult)
			}
		})
	}
}

// Test NewEvaluator with invalid policy
func TestNewEvaluator_Invalid(t *testing.T) {
	tests := []struct {
		name    string
		policy  *Policy
		wantErr bool
	}{
		{
			name:    "nil policy",
			policy:  nil,
			wantErr: true,
		},
		{
			name: "invalid policy - missing keyType",
			policy: &Policy{
				Default: PolicyRequirements{
					&PRSignedBy{
						KeyPath: "/path/to/key",
					},
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewEvaluator(tt.policy)
			if (err != nil) != tt.wantErr {
				t.Errorf("NewEvaluator() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// Test evaluateSigstoreSigned
func TestEvaluator_SigstoreSigned(t *testing.T) {
	policy := &Policy{
		Default: PolicyRequirements{
			&PRSigstoreSigned{
				KeyPath: "/path/to/key.pub",
			},
		},
	}

	evaluator, err := NewEvaluator(policy)
	if err != nil {
		t.Fatalf("failed to create evaluator: %v", err)
	}

	image := ImageReference{
		Transport: TransportNameDocker,
		Scope:     "docker.io/library/nginx",
		Reference: "docker.io/library/nginx:latest",
	}

	// Should return error as sigstore verification is not implemented
	allowed, err := evaluator.IsImageAllowed(context.Background(), image)
	if err == nil {
		t.Error("expected error for unimplemented sigstore verification")
	}
	if allowed {
		t.Error("should not allow image when verification fails")
	}
}

// Test Policy validation with transport-specific requirements
func TestPolicy_ValidateTransportScopes(t *testing.T) {
	tests := []struct {
		name    string
		policy  *Policy
		wantErr bool
	}{
		{
			name: "valid transport scopes",
			policy: &Policy{
				Default: PolicyRequirements{&Reject{}},
				Transports: map[TransportName]TransportScopes{
					TransportNameDocker: {
						"docker.io": PolicyRequirements{&InsecureAcceptAnything{}},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "invalid transport requirement",
			policy: &Policy{
				Default: PolicyRequirements{&Reject{}},
				Transports: map[TransportName]TransportScopes{
					TransportNameDocker: {
						"docker.io": PolicyRequirements{
							&PRSignedBy{
								// Missing KeyType
								KeyPath: "/path/to/key",
							},
						},
					},
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.policy.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// Test Load with non-existent file
func TestLoad_NonExistent(t *testing.T) {
	_, err := LoadPolicy("/nonexistent/path/policy.json")
	if err == nil {
		t.Error("LoadPolicy() should fail for non-existent file")
	}
}

// Test Load with invalid JSON
func TestLoad_InvalidJSON(t *testing.T) {
	tmpDir := t.TempDir()
	policyPath := filepath.Join(tmpDir, "policy.json")

	// Write invalid JSON
	if err := os.WriteFile(policyPath, []byte("invalid json {"), 0644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}

	_, err := LoadPolicy(policyPath)
	if err == nil {
		t.Error("LoadPolicy() should fail for invalid JSON")
	}
}

// Test Policy.Save with invalid path
func TestPolicy_Save_ErrorCases(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not enforce Unix directory permission bits")
	}
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}
	tmpDir := t.TempDir()

	// Test with read-only directory
	readOnlyDir := filepath.Join(tmpDir, "readonly")
	if err := os.MkdirAll(readOnlyDir, 0555); err != nil {
		t.Fatalf("failed to create read-only directory: %v", err)
	}
	defer os.Chmod(readOnlyDir, 0755) // Restore permissions for cleanup

	policy := &Policy{
		Default: PolicyRequirements{&Reject{}},
	}

	policyPath := filepath.Join(readOnlyDir, "policy.json")
	err := policy.Save(policyPath)
	if err == nil {
		t.Error("Save() should fail for read-only directory")
	}
}

// Test GetDefaultPolicyPath when home directory doesn't exist
func TestGetDefaultPolicyPath_NoUserPolicy(t *testing.T) {
	// This test ensures the function returns a path even if user policy doesn't exist
	path, err := GetDefaultPolicyPath()
	if err != nil {
		// On non-Linux without a user policy file, this is expected
		if systemPolicyPath == "" {
			return
		}
		t.Errorf("GetDefaultPolicyPath() error = %v", err)
		return
	}
	if path == "" {
		t.Error("GetDefaultPolicyPath() returned empty path")
	}
	// Should return either user path or system path
	if path != systemPolicyPath {
		// If not system path, check it's a valid user path
		if !filepath.IsAbs(path) {
			t.Errorf("GetDefaultPolicyPath() returned non-absolute path: %s", path)
		}
	}
}

// Test multiple requirements in a single policy
func TestPolicy_MultipleRequirements(t *testing.T) {
	policy := &Policy{
		Default: PolicyRequirements{
			&InsecureAcceptAnything{},
			&InsecureAcceptAnything{}, // Multiple requirements - all must pass
		},
	}

	evaluator, err := NewEvaluator(policy)
	if err != nil {
		t.Fatalf("failed to create evaluator: %v", err)
	}

	image := ImageReference{
		Transport: TransportNameDocker,
		Scope:     "docker.io/library/nginx",
		Reference: "docker.io/library/nginx:latest",
	}

	allowed, err := evaluator.IsImageAllowed(context.Background(), image)
	if err != nil {
		t.Errorf("IsImageAllowed() error = %v", err)
	}
	if !allowed {
		t.Error("IsImageAllowed() should allow image when all requirements pass")
	}
}

// Test no requirements in policy - empty default should fail validation
func TestEvaluator_NoRequirements(t *testing.T) {
	policy := &Policy{
		Default: PolicyRequirements{},
	}

	_, err := NewEvaluator(policy)
	if err == nil {
		t.Error("NewEvaluator() should fail when default requirements are empty")
	}
}

// Test all transport types
func TestPolicy_AllTransports(t *testing.T) {
	transports := []TransportName{
		TransportNameDocker,
		TransportNameAtomic,
		TransportNameContainersStorage,
		TransportNameDir,
		TransportNameDockerArchive,
		TransportNameDockerDaemon,
		TransportNameOCI,
		TransportNameOCIArchive,
		TransportNameSIF,
		TransportNameTarball,
	}

	for _, transport := range transports {
		t.Run(string(transport), func(t *testing.T) {
			policy := &Policy{
				Default: PolicyRequirements{&Reject{}},
				Transports: map[TransportName]TransportScopes{
					transport: {
						"": PolicyRequirements{&InsecureAcceptAnything{}},
					},
				},
			}

			if err := policy.Validate(); err != nil {
				t.Errorf("policy validation failed for transport %s: %v", transport, err)
			}

			reqs := policy.GetRequirementsForImage(transport, "test/scope")
			if len(reqs) == 0 {
				t.Errorf("no requirements found for transport %s", transport)
			}
			if reqs[0].Type() != TypeInsecureAcceptAnything {
				t.Errorf("wrong requirement type for transport %s", transport)
			}
		})
	}
}

// Test JSON round-trip with all requirement types
func TestPolicyRequirements_JSONRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		reqs PolicyRequirements
	}{
		{
			name: "insecure accept anything",
			reqs: PolicyRequirements{&InsecureAcceptAnything{}},
		},
		{
			name: "reject",
			reqs: PolicyRequirements{&Reject{}},
		},
		{
			name: "signedBy with keyPath",
			reqs: PolicyRequirements{
				&PRSignedBy{
					KeyType: "GPGKeys",
					KeyPath: "/path/to/key.gpg",
					SignedIdentity: &SignedIdentity{
						Type: IdentityMatchExact,
					},
				},
			},
		},
		{
			name: "sigstoreSigned with fulcio",
			reqs: PolicyRequirements{
				&PRSigstoreSigned{
					KeyPath:  "/path/to/key.pub",
					KeyData:  []byte("key data"),
					KeyDatas: []string{"base64key1", "base64key2"},
					Fulcio: &FulcioConfig{
						CAPath:       "/path/ca.pem",
						CAData:       []byte("ca data"),
						OIDCIssuer:   "https://oauth.example.com",
						SubjectEmail: "user@example.com",
					},
					RekorPublicKeyPath: "/path/rekor.pub",
					RekorPublicKeyData: []byte("rekor key"),
					SignedIdentity: &SignedIdentity{
						Type: IdentityMatchRepository,
					},
				},
			},
		},
		{
			name: "mixed requirements",
			reqs: PolicyRequirements{
				&InsecureAcceptAnything{},
				&Reject{},
				&PRSignedBy{
					KeyType: "GPGKeys",
					KeyPath: "/key.gpg",
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Marshal
			data, err := json.Marshal(tt.reqs)
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}

			// Unmarshal
			var unmarshaled PolicyRequirements
			if err := json.Unmarshal(data, &unmarshaled); err != nil {
				t.Fatalf("Unmarshal() error = %v", err)
			}

			// Verify count
			if len(unmarshaled) != len(tt.reqs) {
				t.Errorf("requirement count mismatch: got %d, want %d", len(unmarshaled), len(tt.reqs))
			}

			// Verify types
			for i := range tt.reqs {
				if unmarshaled[i].Type() != tt.reqs[i].Type() {
					t.Errorf("requirement[%d] type mismatch: got %s, want %s",
						i, unmarshaled[i].Type(), tt.reqs[i].Type())
				}
			}
		})
	}
}

// A sigstoreSigned requirement may list its public keys in keyPaths.
func TestLoadPolicy_SigstoreSignedKeyPaths(t *testing.T) {
	const requirement = `{"keyPaths":["/keys/one.pub","/keys/two.pub"],"type":"sigstoreSigned"}`
	path := filepath.Join(t.TempDir(), "policy.json")
	data := `{"default":[{"type":"reject"}],"transports":{"docker":{"example.com":[` + requirement + `]}}}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatalf("failed to write policy file: %v", err)
	}

	policy, err := LoadPolicy(path)
	if err != nil {
		t.Fatalf("LoadPolicy() error = %v", err)
	}
	if _, err := NewEvaluator(policy); err != nil {
		t.Errorf("NewEvaluator() error = %v", err)
	}

	got, err := json.Marshal(policy.GetRequirementsForImage(TransportNameDocker, "example.com/repo"))
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if want := "[" + requirement + "]"; string(got) != want {
		t.Errorf("requirements = %s, want %s", got, want)
	}
}

// Test UnmarshalJSON with invalid data
func TestPolicyRequirements_UnmarshalJSON_Errors(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		wantErr bool
	}{
		{
			name:    "not an array",
			data:    `{"type": "reject"}`,
			wantErr: true,
		},
		{
			name:    "missing type field",
			data:    `[{"keyType": "GPGKeys"}]`,
			wantErr: true,
		},
		{
			name:    "unknown type",
			data:    `[{"type": "unknownType"}]`,
			wantErr: true,
		},
		{
			name:    "invalid signedBy",
			data:    `[{"type": "signedBy", "keyType": 123}]`,
			wantErr: true,
		},
		{
			name:    "invalid sigstoreSigned",
			data:    `[{"type": "sigstoreSigned", "keyPath": 123}]`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var reqs PolicyRequirements
			err := json.Unmarshal([]byte(tt.data), &reqs)
			if (err != nil) != tt.wantErr {
				t.Errorf("UnmarshalJSON() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// Test NewPolicy: it should return a policy with non-nil, empty Default and
// Transports, and that policy should fail Validate() until a default is set.
func TestNewPolicy(t *testing.T) {
	p := NewPolicy()

	if p.Default == nil {
		t.Error("NewPolicy() Default should not be nil")
	}
	if len(p.Default) != 0 {
		t.Errorf("NewPolicy() Default should be empty, got %d entries", len(p.Default))
	}

	if p.Transports == nil {
		t.Error("NewPolicy() Transports should not be nil")
	}
	if len(p.Transports) != 0 {
		t.Errorf("NewPolicy() Transports should be empty, got %d entries", len(p.Transports))
	}

	if err := p.Validate(); err == nil {
		t.Error("NewPolicy() alone should fail Validate() since Default is empty")
	}

	if err := p.SetDefault(&Reject{}).Validate(); err != nil {
		t.Errorf("NewPolicy().SetDefault(...) should pass Validate(), got error: %v", err)
	}
}

// Test NewInsecureAcceptAnythingPolicy: Default should hold exactly one
// *InsecureAcceptAnything, Validate() should pass, and
// GetRequirementsForImage should return it for an arbitrary scope.
func TestNewInsecureAcceptAnythingPolicy(t *testing.T) {
	p := NewInsecureAcceptAnythingPolicy()

	if len(p.Default) != 1 {
		t.Fatalf("NewInsecureAcceptAnythingPolicy() Default should have 1 entry, got %d", len(p.Default))
	}
	if _, ok := p.Default[0].(*InsecureAcceptAnything); !ok {
		t.Errorf("NewInsecureAcceptAnythingPolicy() Default[0] should be *InsecureAcceptAnything, got %T", p.Default[0])
	}

	if err := p.Validate(); err != nil {
		t.Errorf("NewInsecureAcceptAnythingPolicy() should pass Validate(), got error: %v", err)
	}

	reqs := p.GetRequirementsForImage(TransportNameDocker, "docker.io/library/nginx")
	if len(reqs) != 1 || reqs[0].Type() != TypeInsecureAcceptAnything {
		t.Error("GetRequirementsForImage() should return the InsecureAcceptAnything default")
	}
}

// Test NewRejectAllPolicy: Default should hold exactly one *Reject,
// Validate() should pass, and GetRequirementsForImage should return it for
// an arbitrary scope.
func TestNewRejectAllPolicy(t *testing.T) {
	p := NewRejectAllPolicy()

	if len(p.Default) != 1 {
		t.Fatalf("NewRejectAllPolicy() Default should have 1 entry, got %d", len(p.Default))
	}
	if _, ok := p.Default[0].(*Reject); !ok {
		t.Errorf("NewRejectAllPolicy() Default[0] should be *Reject, got %T", p.Default[0])
	}

	if err := p.Validate(); err != nil {
		t.Errorf("NewRejectAllPolicy() should pass Validate(), got error: %v", err)
	}

	reqs := p.GetRequirementsForImage(TransportNameDocker, "docker.io/library/nginx")
	if len(reqs) != 1 || reqs[0].Type() != TypeReject {
		t.Error("GetRequirementsForImage() should return the Reject default")
	}
}

// Test Policy.SetDefault: it should replace rather than append to any
// existing Default, return the receiver for chaining, and a zero-arg call
// should leave the policy invalid (nil Default).
func TestPolicy_SetDefault(t *testing.T) {
	p := NewRejectAllPolicy()

	// SetDefault replaces the existing requirements rather than appending.
	returned := p.SetDefault(&InsecureAcceptAnything{})
	if len(p.Default) != 1 || p.Default[0].Type() != TypeInsecureAcceptAnything {
		t.Errorf("SetDefault() should replace Default, got %d entries", len(p.Default))
	}

	// SetDefault returns the receiver so calls can be chained.
	if returned != p {
		t.Error("SetDefault() should return the receiver")
	}

	// A zero-arg call sets Default to nil (variadic with no args), which
	// leaves the policy invalid. This is worth pinning so it isn't
	// "fixed" into a no-op.
	p.SetDefault()
	if p.Default != nil {
		t.Errorf("SetDefault() with no arguments should leave Default nil, got %#v", p.Default)
	}
	if err := p.Validate(); err == nil {
		t.Error("SetDefault() with no arguments should leave the policy invalid")
	}
}

// Test Policy.SetTransportScope: it should lazily create the Transports map
// and the inner TransportScopes map, overwrite an existing scope, and
// return the receiver for chaining.
func TestPolicy_SetTransportScope(t *testing.T) {
	// NewRejectAllPolicy leaves Transports nil, exercising the nil-map guard.
	p := NewRejectAllPolicy()
	if p.Transports != nil {
		t.Fatal("test setup: NewRejectAllPolicy() should leave Transports nil")
	}

	returned := p.SetTransportScope(TransportNameDocker, "docker.io/library/nginx", &InsecureAcceptAnything{})

	if p.Transports == nil {
		t.Fatal("SetTransportScope() should create the Transports map when nil")
	}
	scopes, ok := p.Transports[TransportNameDocker]
	if !ok {
		t.Fatal("SetTransportScope() should create the inner TransportScopes when absent")
	}
	if len(scopes["docker.io/library/nginx"]) != 1 || scopes["docker.io/library/nginx"][0].Type() != TypeInsecureAcceptAnything {
		t.Error("SetTransportScope() did not set the expected requirements")
	}

	// SetTransportScope returns the receiver so calls can be chained.
	if returned != p {
		t.Error("SetTransportScope() should return the receiver")
	}

	// A second call to the same transport/scope overwrites it.
	p.SetTransportScope(TransportNameDocker, "docker.io/library/nginx", &Reject{})
	scopes = p.Transports[TransportNameDocker]
	if len(scopes["docker.io/library/nginx"]) != 1 || scopes["docker.io/library/nginx"][0].Type() != TypeReject {
		t.Error("SetTransportScope() should overwrite an existing scope rather than append")
	}

	// Setting another scope, and another transport, must not clobber what is
	// already there. This is what actually exercises the two nil-map guards.
	p.SetTransportScope(TransportNameDocker, "docker.io/library/alpine", &Reject{})
	p.SetTransportScope(TransportNameDir, "/tmp", &Reject{})
	if got := len(p.Transports[TransportNameDocker]); got != 2 {
		t.Errorf("SetTransportScope() should retain 2 docker scopes, got %d", got)
	}
	if got := len(p.Transports); got != 2 {
		t.Errorf("SetTransportScope() should retain 2 transports, got %d", got)
	}
}

// Test that a policy built with the fluent API round-trips through
// Save/LoadPolicy the same way a struct-literal policy does in
// TestPolicy_SaveAndLoadPolicy.
func TestPolicy_FluentAPI_SaveAndLoad(t *testing.T) {
	tmpDir := t.TempDir()
	policyPath := filepath.Join(tmpDir, "policy.json")

	original := NewRejectAllPolicy().
		SetTransportScope(TransportNameDocker, "", &InsecureAcceptAnything{})

	if err := original.Save(policyPath); err != nil {
		t.Fatalf("failed to save policy: %v", err)
	}

	loaded, err := LoadPolicy(policyPath)
	if err != nil {
		t.Fatalf("failed to load policy: %v", err)
	}

	if len(loaded.Default) != 1 || loaded.Default[0].Type() != TypeReject {
		t.Error("loaded policy default not correct")
	}
	if len(loaded.Transports[TransportNameDocker][""]) != 1 || loaded.Transports[TransportNameDocker][""][0].Type() != TypeInsecureAcceptAnything {
		t.Error("loaded policy docker transport not correct")
	}
}

func TestPolicy_GetRequirementsForImage_TaggedAndDigestedScopes(t *testing.T) {
	const dgst = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	tests := []struct {
		name      string
		policy    *Policy
		transport TransportName
		scope     string
		wantType  string
	}{
		{
			name: "tagged scope matches the same tag",
			policy: &Policy{
				Default: PolicyRequirements{&InsecureAcceptAnything{}},
				Transports: map[TransportName]TransportScopes{
					TransportNameDocker: {
						"docker.io/library/busybox:v1": PolicyRequirements{&Reject{}},
					},
				},
			},
			transport: TransportNameDocker,
			scope:     "docker.io/library/busybox:v1",
			wantType:  TypeReject,
		},
		{
			name: "tagged scope does not match another tag",
			policy: &Policy{
				Default: PolicyRequirements{&InsecureAcceptAnything{}},
				Transports: map[TransportName]TransportScopes{
					TransportNameDocker: {
						"docker.io/library/busybox:v1": PolicyRequirements{&Reject{}},
					},
				},
			},
			transport: TransportNameDocker,
			scope:     "docker.io/library/busybox:v2",
			wantType:  TypeInsecureAcceptAnything,
		},
		{
			name: "digested scope matches the same digest",
			policy: &Policy{
				Default: PolicyRequirements{&InsecureAcceptAnything{}},
				Transports: map[TransportName]TransportScopes{
					TransportNameDocker: {
						"docker.io/library/busybox@" + dgst: PolicyRequirements{&Reject{}},
					},
				},
			},
			transport: TransportNameDocker,
			scope:     "docker.io/library/busybox@" + dgst,
			wantType:  TypeReject,
		},
		{
			name: "repository entry still applies to a tagged image",
			policy: &Policy{
				Default: PolicyRequirements{&InsecureAcceptAnything{}},
				Transports: map[TransportName]TransportScopes{
					TransportNameDocker: {
						"docker.io/library/busybox": PolicyRequirements{&Reject{}},
					},
				},
			},
			transport: TransportNameDocker,
			scope:     "docker.io/library/busybox:v1",
			wantType:  TypeReject,
		},
		{
			name: "namespace entry still applies to a tagged image",
			policy: &Policy{
				Default: PolicyRequirements{&InsecureAcceptAnything{}},
				Transports: map[TransportName]TransportScopes{
					TransportNameDocker: {
						"docker.io/library": PolicyRequirements{&Reject{}},
					},
				},
			},
			transport: TransportNameDocker,
			scope:     "docker.io/library/busybox:v1",
			wantType:  TypeReject,
		},
		{
			name: "tagged entry wins over the repository entry",
			policy: &Policy{
				Default: PolicyRequirements{&InsecureAcceptAnything{}},
				Transports: map[TransportName]TransportScopes{
					TransportNameDocker: {
						"docker.io/library/busybox":    PolicyRequirements{&InsecureAcceptAnything{}},
						"docker.io/library/busybox:v1": PolicyRequirements{&Reject{}},
					},
				},
			},
			transport: TransportNameDocker,
			scope:     "docker.io/library/busybox:v1",
			wantType:  TypeReject,
		},
		{
			name: "registry port is not mistaken for a tag",
			policy: &Policy{
				Default: PolicyRequirements{&InsecureAcceptAnything{}},
				Transports: map[TransportName]TransportScopes{
					TransportNameDocker: {
						"localhost:5000/busybox": PolicyRequirements{&Reject{}},
					},
				},
			},
			transport: TransportNameDocker,
			scope:     "localhost:5000/busybox",
			wantType:  TypeReject,
		},
		{
			name: "registry port with a tag falls back to the repository entry",
			policy: &Policy{
				Default: PolicyRequirements{&InsecureAcceptAnything{}},
				Transports: map[TransportName]TransportScopes{
					TransportNameDocker: {
						"localhost:5000/busybox": PolicyRequirements{&Reject{}},
					},
				},
			},
			transport: TransportNameDocker,
			scope:     "localhost:5000/busybox:v1",
			wantType:  TypeReject,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reqs := tt.policy.GetRequirementsForImage(tt.transport, tt.scope)
			if len(reqs) != 1 {
				t.Fatalf("GetRequirementsForImage() returned %d requirements, want 1", len(reqs))
			}
			if got := reqs[0].Type(); got != tt.wantType {
				t.Errorf("GetRequirementsForImage() = %v, want %v", got, tt.wantType)
			}
		})
	}
}

// Regressions found in review of the tag/digest scope change.
func TestGetRequirementsForImageScopeEdgeCases(t *testing.T) {
	reject := PolicyRequirements{&Reject{}}
	accept := PolicyRequirements{&InsecureAcceptAnything{}}

	t.Run("registry port is not mistaken for a tag", func(t *testing.T) {
		p := &Policy{
			Default:    reject,
			Transports: map[TransportName]TransportScopes{TransportNameDocker: {"example.com": accept}},
		}
		// "example.com:5000" is a different registry from "example.com".
		got := p.GetRequirementsForImage(TransportNameDocker, "example.com:5000")
		if len(got) != 1 {
			t.Fatalf("got %d requirements, want 1", len(got))
		}
		if got[0].Type() != TypeReject {
			t.Errorf("host:port scope matched the bare host, got %s, want %s", got[0].Type(), TypeReject)
		}
	})

	t.Run("tag and digest together fall back to the repository", func(t *testing.T) {
		p := &Policy{
			Default:    reject,
			Transports: map[TransportName]TransportScopes{TransportNameDocker: {"example.com/repo": accept}},
		}
		got := p.GetRequirementsForImage(TransportNameDocker, "example.com/repo:tag@sha256:0000000000000000000000000000000000000000000000000000000000000000")
		if len(got) != 1 {
			t.Fatalf("got %d requirements, want 1", len(got))
		}
		if got[0].Type() != TypeInsecureAcceptAnything {
			t.Errorf("repo:tag@digest did not fall back to the repository entry, got %s", got[0].Type())
		}
	})

	t.Run("oci path with an @ is not trimmed", func(t *testing.T) {
		p := &Policy{
			Default:    reject,
			Transports: map[TransportName]TransportScopes{"oci": {"/mnt/data": accept}},
		}
		// The "@" is not in the last path component, so it is not a digest.
		got := p.GetRequirementsForImage("oci", "/mnt/data@2024/img")
		if len(got) != 1 {
			t.Fatalf("got %d requirements, want 1", len(got))
		}
		if got[0].Type() != TypeReject {
			t.Errorf("oci path @ matched an unrelated entry, got %s, want %s", got[0].Type(), TypeReject)
		}
	})

	t.Run("non-docker transport still falls back from a tag", func(t *testing.T) {
		p := &Policy{
			Default:    accept,
			Transports: map[TransportName]TransportScopes{"oci": {"/tmp/img": reject}},
		}
		got := p.GetRequirementsForImage("oci", "/tmp/img:latest")
		if len(got) != 1 {
			t.Fatalf("got %d requirements, want 1", len(got))
		}
		if got[0].Type() != TypeReject {
			t.Errorf("oci tagged scope bypassed its reject entry, got %s, want %s", got[0].Type(), TypeReject)
		}
	})
}

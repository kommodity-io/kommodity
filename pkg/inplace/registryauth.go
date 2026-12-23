package inplace

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
)

// fileKeychain reads credentials from a Docker config.json, the format of a kubernetes.io/dockerconfigjson Secret.
// Only the "auths" entries are used: credential helpers named in the file are never executed.
// The file is read on every lookup, so a rotated Secret takes effect without a restart.
type fileKeychain struct {
	path string
}

// Resolve implements authn.Keychain.
func (k fileKeychain) Resolve(target authn.Resource) (authn.Authenticator, error) {
	if k.path == "" {
		return authn.Anonymous, nil
	}

	content, err := os.ReadFile(k.path)
	if err != nil {
		return nil, fmt.Errorf("failed to read registry auth file: %w", err)
	}

	var file struct {
		Auths map[string]authn.AuthConfig `json:"auths"`
	}

	// The decoder's error is dropped because it can quote parts of the file.
	if json.Unmarshal(content, &file) != nil {
		return nil, errRegistryAuthFormat
	}

	keys := []string{target.String(), target.RegistryStr(), "https://" + target.RegistryStr()}
	if target.RegistryStr() == name.DefaultRegistry {
		keys = append(keys, authn.DefaultAuthKey, "docker.io")
	}

	for _, key := range keys {
		if auth, found := file.Auths[key]; found {
			return authn.FromConfig(auth), nil
		}
	}

	return authn.Anonymous, nil
}

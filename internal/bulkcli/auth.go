/*
Copyright 2026.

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

package bulkcli

import (
	"fmt"
	"os"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
)

// loadAuth resolves the CLI's source credentials into an authn.Authenticator.
//
// Precedence: AuthFile > AuthEnv > anonymous. The expected payload format in
// either source is one of:
//
//	user:password
//	bearer:<token>
//
// We require the explicit "user:" / "bearer:" prefix instead of inferring from
// presence of a colon — registry passwords frequently contain colons, and
// silently splitting on the first one corrupts them.
func loadAuth(src SourceConfig) (authn.Authenticator, error) {
	raw, err := readAuthSource(src)
	if err != nil {
		return nil, err
	}
	if raw == "" {
		return authn.Anonymous, nil
	}

	switch {
	case strings.HasPrefix(raw, "user:"):
		userPass := strings.TrimPrefix(raw, "user:")
		i := strings.Index(userPass, ":")
		if i < 0 {
			return nil, fmt.Errorf("source auth: expected 'user:<user>:<password>'")
		}
		return &authn.Basic{Username: userPass[:i], Password: userPass[i+1:]}, nil
	case strings.HasPrefix(raw, "bearer:"):
		return &authn.Bearer{Token: strings.TrimPrefix(raw, "bearer:")}, nil
	default:
		return nil, fmt.Errorf("source auth: missing 'user:' or 'bearer:' prefix")
	}
}

func readAuthSource(src SourceConfig) (string, error) {
	if src.AuthFile != "" {
		b, err := os.ReadFile(src.AuthFile)
		if err != nil {
			return "", fmt.Errorf("read auth_file %q: %w", src.AuthFile, err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	if src.AuthEnv != "" {
		return strings.TrimSpace(os.Getenv(src.AuthEnv)), nil
	}
	return "", nil
}

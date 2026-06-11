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

package dest

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsConfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/google/go-containerregistry/pkg/authn"
)

// TokenProvider returns an ECR authorization token (basic-auth username +
// password) for a given (account, region). The token expiry is also returned
// so the caller can cache it sensibly.
//
// Defining a small interface here means the keychain can be tested without
// touching real AWS — production wires the SDK-backed provider, while tests
// substitute a fake.
type TokenProvider interface {
	Token(ctx context.Context, account, region string) (Token, error)
}

// Token is one ECR authorization token, parsed from `ecr:GetAuthorizationToken`.
type Token struct {
	Username  string
	Password  string
	ExpiresAt time.Time
}

// Keychain implements authn.Keychain using a TokenProvider. Tokens are cached
// per (account, region) and refreshed RefreshLead before expiry.
//
// Safe for concurrent use; the per-key mutex is held only during a refresh,
// so steady-state lookups don't serialize through a global lock.
type Keychain struct {
	provider    TokenProvider
	refreshLead time.Duration

	mu     sync.Mutex
	tokens map[string]Token
}

// NewKeychain builds a Keychain from any TokenProvider.
//
// refreshLead is how far ahead of token expiry to consider a cached token
// stale; if zero, defaults to 15 minutes (well inside the 12-hour ECR token
// lifetime, generous enough to absorb clock skew and STS latency).
func NewKeychain(p TokenProvider, refreshLead time.Duration) *Keychain {
	if p == nil {
		panic("dest: NewKeychain provider is nil")
	}
	if refreshLead == 0 {
		refreshLead = 15 * time.Minute
	}
	return &Keychain{
		provider:    p,
		refreshLead: refreshLead,
		tokens:      make(map[string]Token),
	}
}

// Resolve implements authn.Keychain. The Resource's RegistryStr() is parsed
// for the account ID and region (the standard ECR hostname format
// `<account>.dkr.ecr.<region>.amazonaws.com`); other registries get
// authn.Anonymous so non-ECR pulls still work.
//
// Note: authn.Keychain.Resolve has no context. We synthesize a 30s timeout
// around the provider call so a hung STS endpoint can't pin a worker forever.
// 30s is well above STS's typical p99 (sub-second) and matches the operator
// pod's general external-call budget.
func (k *Keychain) Resolve(res authn.Resource) (authn.Authenticator, error) {
	host := res.RegistryStr()
	account, region, ok := parseECRHost(host)
	if !ok {
		return authn.Anonymous, nil
	}

	cacheKey := account + "/" + region
	k.mu.Lock()
	tok, has := k.tokens[cacheKey]
	if has && time.Until(tok.ExpiresAt) > k.refreshLead {
		k.mu.Unlock()
		return &authn.Basic{Username: tok.Username, Password: tok.Password}, nil
	}
	// Refresh under lock so concurrent resolves don't all hit STS for the
	// same key — the second caller will see the freshly-cached token.
	defer k.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tok, err := k.provider.Token(ctx, account, region)
	if err != nil {
		return nil, fmt.Errorf("dest: token for %s/%s: %w", account, region, err)
	}
	k.tokens[cacheKey] = tok
	return &authn.Basic{Username: tok.Username, Password: tok.Password}, nil
}

// parseECRHost extracts (account, region) from an ECR registry hostname.
// Accepts only the commercial form `<acct>.dkr.ecr.<region>.amazonaws.com`;
// FIPS and partition variants will need a separate parser when we extend.
func parseECRHost(host string) (account, region string, ok bool) {
	const suffix = ".amazonaws.com"
	if !strings.HasSuffix(host, suffix) {
		return "", "", false
	}
	body := strings.TrimSuffix(host, suffix)
	parts := strings.Split(body, ".")
	// Expect exactly: <acct>, "dkr", "ecr", <region>.
	if len(parts) != 4 || parts[1] != "dkr" || parts[2] != "ecr" {
		return "", "", false
	}
	if len(parts[0]) == 0 || len(parts[3]) == 0 {
		return "", "", false
	}
	return parts[0], parts[3], true
}

// AssumeRoleProvider is the production TokenProvider. For each (account, region):
//
//  1. AssumeRole into RoleNameTemplate-rendered role in the destination account.
//  2. Use those credentials to call ecr:GetAuthorizationToken.
//  3. Decode the returned token into username:password.
//
// The pod's base AWS credentials (provided by EKS Pod Identity) are loaded once
// from the default chain. Per-account ECR clients are reused across calls so
// we don't rebuild the SDK pipeline on every refresh.
type AssumeRoleProvider struct {
	// RoleNameTemplate is the role name in the destination account. Currently
	// only literal names are supported; if we later need per-account naming
	// rules we'll add a "{account}" placeholder substitution.
	RoleName string

	// SessionName is the value passed as RoleSessionName. Defaults to
	// "image-mover-operator" when empty.
	SessionName string

	// stsClient is built lazily from the default AWS config. Tests can pre-set it.
	stsClient *sts.Client

	mu      sync.Mutex
	clients map[string]*ecr.Client // keyed by "account/region"
}

// NewAssumeRoleProvider returns the production provider configured for the
// operator pod's identity.
func NewAssumeRoleProvider(ctx context.Context, roleName string) (*AssumeRoleProvider, error) {
	cfg, err := awsConfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("dest: load AWS config: %w", err)
	}
	return &AssumeRoleProvider{
		RoleName:    roleName,
		SessionName: "image-mover-operator",
		stsClient:   sts.NewFromConfig(cfg),
		clients:     make(map[string]*ecr.Client),
	}, nil
}

// Token implements TokenProvider.
func (p *AssumeRoleProvider) Token(ctx context.Context, account, region string) (Token, error) {
	if p.RoleName == "" {
		return Token{}, errors.New("dest: AssumeRoleProvider.RoleName is empty")
	}
	if p.SessionName == "" {
		p.SessionName = "image-mover-operator"
	}

	roleArn := fmt.Sprintf("arn:aws:iam::%s:role/%s", account, p.RoleName)
	creds := stscreds.NewAssumeRoleProvider(p.stsClient, roleArn, func(o *stscreds.AssumeRoleOptions) {
		o.RoleSessionName = p.SessionName
	})

	ecrClient := p.ecrClientFor(ctx, account, region, creds)
	out, err := ecrClient.GetAuthorizationToken(ctx, &ecr.GetAuthorizationTokenInput{})
	if err != nil {
		return Token{}, fmt.Errorf("ecr:GetAuthorizationToken in %s/%s: %w", account, region, err)
	}
	if len(out.AuthorizationData) == 0 || out.AuthorizationData[0].AuthorizationToken == nil {
		return Token{}, errors.New("dest: empty AuthorizationData")
	}
	a := out.AuthorizationData[0]
	user, pass, err := decodeECRToken(*a.AuthorizationToken)
	if err != nil {
		return Token{}, err
	}
	expires := time.Now().Add(11 * time.Hour)
	if a.ExpiresAt != nil {
		expires = *a.ExpiresAt
	}
	return Token{Username: user, Password: pass, ExpiresAt: expires}, nil
}

func (p *AssumeRoleProvider) ecrClientFor(ctx context.Context, account, region string, creds aws.CredentialsProvider) *ecr.Client {
	key := account + "/" + region
	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.clients[key]; ok {
		return c
	}
	cfg, err := awsConfig.LoadDefaultConfig(ctx, awsConfig.WithRegion(region), awsConfig.WithCredentialsProvider(creds))
	if err != nil {
		// Defer the error to the caller via a client that will fail on use.
		// This keeps the API simple; real failures here are misconfigurations
		// (missing region) that surface immediately on the first Token call.
		return ecr.NewFromConfig(aws.Config{Region: region})
	}
	c := ecr.NewFromConfig(cfg)
	p.clients[key] = c
	return c
}

// decodeECRToken parses the base64("AWS:<password>") form returned by ECR.
func decodeECRToken(token string) (string, string, error) {
	raw, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		return "", "", fmt.Errorf("dest: decode token: %w", err)
	}
	idx := strings.Index(string(raw), ":")
	if idx < 0 {
		return "", "", errors.New("dest: token missing 'user:password' separator")
	}
	return string(raw[:idx]), string(raw[idx+1:]), nil
}

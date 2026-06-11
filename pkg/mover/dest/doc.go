// Package dest builds go-containerregistry keychains backed by AWS-derived
// ECR credentials. The engine never calls CreateRepository; it relies on
// ECR create-on-push + repository creation templates configured out-of-band.
//
// Two construction paths are supported:
//   - Operator (bulk): Pod-Identity base credentials → sts:AssumeRole into the
//     per-account image-mover role → ecr:GetAuthorizationToken.
//   - Self-service: per-request sts:AssumeRoleWithWebIdentity using the user's
//     OIDC token → ecr:GetAuthorizationToken with user-bound credentials.
//
// In both modes the resulting registry token is wrapped in an authn.Keychain
// and refreshed before expiry. The amazon-ecr-credential-helper is not used.
package dest
